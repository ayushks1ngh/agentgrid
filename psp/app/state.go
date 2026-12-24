package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/psp/authn"
)

// What the PSP must still know after a crash (ADR-109). Memory is a copy; the store is the
// record. Two rules decide the order of things:
//
//   - whatever stops money moving twice (a payment, an agent's idempotency key, a spent token, a
//     claimed scheduled payment) is stored before the payment is sent, and if it cannot be
//     stored nothing is sent;
//   - what only describes a payment (its latest state) is stored afterwards, and a failure there
//     is logged, because the switch is asked again for anything not final.
//
// Not kept, because losing them only means starting that step again: sign-in and device
// challenges, an app's ten-minute authorisation code, rate limits, and request logs.

// StateStore is a DocStore that can also forget, page and look up single records.
type StateStore interface {
	DocStore
	// SaveDocUntil is SaveDoc for a record that may be deleted after a time.
	SaveDocUntil(ctx context.Context, kind, id string, doc []byte, until time.Time) error
	// NewestDocs returns the n records of a kind saved last.
	NewestDocs(ctx context.Context, kind string, n int) (map[string][]byte, error)
	// GetDoc returns nil when there is no such record.
	GetDoc(ctx context.Context, kind, id string) ([]byte, error)
	// Ping reports whether the store answers.
	Ping(ctx context.Context) error
}

const (
	docPayment  = "payment"
	docCollect  = "collect"
	docMandate  = "mandate"
	docSched    = "scheduled"
	docSvcRec   = "service_record"
	docReward   = "reward"
	docNonce    = "agent_nonce"
	docAgentKey = "agent_idem"
	docApproval = "agent_approval"
	docToken    = "agent_token"
	docConsent  = "agent_consent"
	docRequest  = "agent_request"
	docX402     = "x402_answer"
	docACP      = "acp_session"
	docDevice   = "device"
	docNotice   = "notice"

	// An agent's reserve lasts at most agentMaxDays, so its idempotency keys need not outlive it by much.
	idemKeptFor     = (agentMaxDays + 10) * 24 * time.Hour
	requestsKept    = 500 // per agent, in memory
	requestsRead    = 5000
	recordsKeptFor  = 400 * 24 * time.Hour // payments, evidence and settlements: a year and a little
	storeTimeout    = 5 * time.Second
	restoredPerTick = 16
)

// errNotStored is what a caller sees when the PSP will not act because it could not write down that it would.
var errNotStored = errors.New("this could not be saved, so nothing was sent; try again")

// stateSaver keeps writes of one record in order: the copy is taken inside the lock, so the last write is the newest.
type stateSaver struct {
	keys [64]sync.Mutex
	down atomic.Bool
	seen atomic.Int64 // when the store was last pinged, for the status page
}

func (a *App) state() StateStore {
	s, _ := a.cfg.Gateway.Store.(StateStore)
	return s
}

// persist stores what snap returns, or nothing when it returns nil. snap may take locks; persist holds none of the app's.
func (a *App) persist(kind, id string, until time.Time, snap func() any) error {
	st := a.state()
	if st == nil {
		return nil
	}
	h := fnv.New32a()
	h.Write([]byte(kind + "/" + id))
	m := &a.saver.keys[h.Sum32()%uint32(len(a.saver.keys))]
	m.Lock()
	defer m.Unlock()
	v := snap()
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	if until.IsZero() {
		err = st.SaveDoc(ctx, kind, id, b)
	} else {
		err = st.SaveDocUntil(ctx, kind, id, b, until)
	}
	if err != nil {
		slog.Error("psp: could not save state", "kind", kind, "err", err.Error())
		return fmt.Errorf("%w (%s)", errNotStored, kind)
	}
	return nil
}

// docID makes a store id from parts that may hold any byte.
func docID(parts ...string) string {
	s := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(s[:])
}

// storeUp asks the store, at most every ten seconds, whether it answers. It is asked when somebody
// looks at the status page, not on a timer: a database billed by the hour must be able to sleep.
func (a *App) storeUp() bool {
	st := a.state()
	if st == nil {
		return true
	}
	now, last := time.Now().UnixNano(), a.saver.seen.Load()
	if last != 0 && now-last < int64(10*time.Second) || !a.saver.seen.CompareAndSwap(last, now) {
		return !a.saver.down.Load()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a.saver.down.Store(st.Ping(ctx) != nil)
	return !a.saver.down.Load()
}

// ---- payments ----

// storedPayment is a payment without its PIN, which is never stored.
type storedPayment struct {
	Payment
	Answered bool      `json:"answered,omitempty"`
	Reserve  string    `json:"reserve,omitempty"`
	Sends    int       `json:"sends,omitempty"`
	SentAt   time.Time `json:"sentAt"`
	Closed   bool      `json:"closed,omitempty"`
}

// keepPayment stores a payment as it is now. Test payments are not kept: the simulated switch forgets them too.
func (a *App) keepPayment(txn string) error {
	return a.persist(docPayment, txn, a.now().Add(recordsKeptFor), func() any {
		a.mu.Lock()
		defer a.mu.Unlock()
		p := a.payments[txn]
		if p == nil || p.Sandbox {
			return nil
		}
		return storedPayment{Payment: *p, Answered: p.answered, Reserve: p.reserve, Sends: p.sends, SentAt: p.sentAt, Closed: p.closed}
	})
}

func paymentFrom(raw []byte) (*Payment, error) {
	var s storedPayment
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("a stored payment cannot be read: %w", err)
	}
	p := s.Payment
	p.answered, p.reserve, p.sentAt, p.closed, p.restored = s.Answered, s.Reserve, s.SentAt, s.Closed, true
	p.sends = s.Sends + 1 // it may have been sent once more than was written down, so "busy" can never close it
	return &p, nil
}

// recall makes sure a payment is in memory if the store has it, and reports whether it is known.
func (a *App) recall(txn string) (bool, error) {
	a.mu.Lock()
	_, ok := a.payments[txn]
	a.mu.Unlock()
	st := a.state()
	if ok || st == nil || txn == "" {
		return ok, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	raw, err := st.GetDoc(ctx, docPayment, txn)
	if err != nil || raw == nil {
		return false, err
	}
	p, err := paymentFrom(raw)
	if err != nil {
		return false, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, raced := a.payments[txn]; !raced {
		a.payments[txn] = p
	}
	return true, nil
}

// settleRestored asks the switch about payments that were not final when the last process stopped.
func (a *App) settleRestored(ctx context.Context) {
	a.mu.Lock()
	var ids []string
	for id, p := range a.payments {
		if p.restored && !isFinal(p.State) && len(ids) < restoredPerTick {
			ids = append(ids, id)
		}
	}
	a.mu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		a.Refresh(ctx, id)
	}
}

func (a *App) keepCollect(key string) error {
	return a.persist(docCollect, key, time.Time{}, func() any {
		a.mu.Lock()
		defer a.mu.Unlock()
		if it := a.collects[key]; it != nil {
			return *it
		}
		return nil
	})
}

func (a *App) keepMandate(key string) error {
	return a.persist(docMandate, key, time.Time{}, func() any {
		a.mu.Lock()
		defer a.mu.Unlock()
		if it := a.mandates[key]; it != nil {
			return *it
		}
		return nil
	})
}

// ---- scheduled payments and points ----

type storedSched struct {
	Scheduled
	Stored string `json:"stored"`
	OutKey string `json:"outKey"`
	InKey  string `json:"inKey"`
	Failed string `json:"failed,omitempty"`
	Remark string `json:"remark,omitempty"`
	Ended  bool   `json:"ended,omitempty"`
}

func (a *App) keepSched(s *Scheduled) error {
	return a.persist(docSched, s.ID, time.Time{}, func() any {
		a.svc.mu.Lock()
		defer a.svc.mu.Unlock()
		return storedSched{Scheduled: *s, Stored: s.stored, OutKey: s.outKey, InKey: s.inKey, Failed: s.failed, Remark: s.note, Ended: s.ended}
	})
}

type storedSvcRecord struct {
	Txn string `json:"txn"`
	svcRecord
}

// ---- agents ----

type storedNonce struct {
	Key   []byte    `json:"key"`
	Until time.Time `json:"until"`
}

type storedIdem struct {
	Key []byte `json:"key"`
	Txn string `json:"txn"`
}

type storedApproval struct {
	AgentApproval
	Idem []byte `json:"idem"`
}

// storedSealed keeps a sealed record's bytes exactly: the signature is over them, and a JSON column
// would be free to reorder them.
type storedSealed struct {
	Agent     string    `json:"agent"`
	At        time.Time `json:"at"`
	Record    []byte    `json:"record"`
	Signature string    `json:"signature"`
}

func storeSealed(agent string, at time.Time, s sealed) storedSealed {
	return storedSealed{agent, at, s.Record, s.Signature}
}

func (s storedSealed) sealed() sealed { return sealed{Record: s.Record, Signature: s.Signature} }

func (a *App) keepIdem(ik, txn string) error {
	return a.persist(docAgentKey, docID(ik), a.now().Add(idemKeptFor), func() any { return storedIdem{[]byte(ik), txn} })
}

func (a *App) keepApproval(id string) error {
	return a.persist(docApproval, id, time.Time{}, func() any {
		x := &a.agentX
		x.mu.Lock()
		defer x.mu.Unlock()
		if ap := x.approvals[id]; ap != nil {
			return storedApproval{*ap, []byte(ap.idem)}
		}
		return nil
	})
}

func (a *App) keepToken(hash string) error {
	x := &a.agentX
	x.mu.Lock()
	var until time.Time
	if t := x.tokens[hash]; t != nil {
		until = t.Expires.Add(time.Hour)
	}
	x.mu.Unlock()
	return a.persist(docToken, hash, until, func() any {
		x.mu.Lock()
		defer x.mu.Unlock()
		if t := x.tokens[hash]; t != nil {
			return *t
		}
		return nil
	})
}

// keepSpent stores that a token was spent, before the payment it pays for. If it cannot, the token is unspent again.
func (a *App) keepSpent(t *agentToken) error {
	err := a.keepToken(t.Hash)
	if err != nil {
		a.agentX.mu.Lock()
		t.Used = false
		a.agentX.mu.Unlock()
	}
	return err
}

// ---- the rest ----

type storedACP struct {
	ACPSession
	Shop    string    `json:"shop"`
	Created time.Time `json:"created"`
	Idem    string    `json:"idem,omitempty"`
}

func (a *App) keepACP(id string) error {
	return a.persist(docACP, id, a.now().Add(48*time.Hour), func() any {
		a.acp.mu.Lock()
		defer a.acp.mu.Unlock()
		if s := a.acp.m[id]; s != nil {
			return storedACP{*s, s.merchant, s.created, s.idem}
		}
		return nil
	})
}

type storedDevice struct {
	VPA  string          `json:"vpa"`
	Keys []authn.Passkey `json:"keys"`
}

func (a *App) keepDevice(vpa string) error {
	vpa = strings.ToLower(vpa)
	return a.persist(docDevice, vpa, time.Time{}, func() any {
		a.dev.mu.Lock()
		defer a.dev.mu.Unlock()
		return storedDevice{vpa, append([]authn.Passkey(nil), a.dev.keys[vpa]...)}
	})
}

// each decodes every record of a kind.
func each[T any](ctx context.Context, st StateStore, kind string, use func(id string, v T) error) error {
	docs, err := st.LoadDocs(ctx, kind)
	if err != nil {
		return err
	}
	for id, raw := range docs {
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("a stored %s cannot be read: %w", strings.ReplaceAll(kind, "_", " "), err)
		}
		if err := use(id, v); err != nil {
			return err
		}
	}
	return nil
}

// loadState reads everything this file keeps. It runs once, before the app serves anything.
func (a *App) loadState(ctx context.Context) error {
	st := a.state()
	if st == nil {
		return nil
	}
	now := a.now()
	docs, err := st.NewestDocs(ctx, docPayment, a.cfg.Keep)
	if err != nil {
		return err
	}
	a.mu.Lock()
	for id, raw := range docs {
		p, err := paymentFrom(raw)
		if err != nil {
			a.mu.Unlock()
			return err
		}
		a.payments[id] = p
	}
	a.mu.Unlock()
	a.agents.mu.Lock()
	a.agents.init()
	a.agents.mu.Unlock()
	a.agentX.mu.Lock()
	a.agentX.init()
	a.agentX.mu.Unlock()
	a.acp.mu.Lock()
	a.acp.init()
	a.acp.mu.Unlock()

	return errors.Join(
		each(ctx, st, docCollect, func(id string, v CollectItem) error {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.collects[id] = &v
			return nil
		}),
		each(ctx, st, docMandate, func(id string, v MandateItem) error {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.mandates[id] = &v
			return nil
		}),
		each(ctx, st, docSched, func(id string, v storedSched) error {
			s := v.Scheduled
			s.stored, s.outKey, s.inKey, s.failed, s.note, s.ended, s.loaded = v.Stored, v.OutKey, v.InKey, v.Failed, v.Remark, v.Ended, true
			if s.stored == "EXECUTING" { // the process died while paying it: the payment was stored before it was sent
				known, err := a.recall(s.PaymentTxnID)
				if err != nil {
					return err
				}
				if known {
					s.stored = "EXECUTED"
				} else {
					s.stored, s.PaymentTxnID = "SCHEDULED", ""
				}
			}
			a.svc.mu.Lock()
			defer a.svc.mu.Unlock()
			a.svc.sched[id] = &s
			return nil
		}),
		each(ctx, st, docSvcRec, func(_ string, v storedSvcRecord) error {
			a.svc.mu.Lock()
			defer a.svc.mu.Unlock()
			a.svc.records[v.Txn] = v.svcRecord
			return nil
		}),
		each(ctx, st, docReward, func(id string, v RewardEntry) error {
			a.svc.mu.Lock()
			defer a.svc.mu.Unlock()
			a.svc.rewards[id] = v
			return nil
		}),
		each(ctx, st, docNonce, func(_ string, v storedNonce) error {
			if now.After(v.Until) {
				return nil
			}
			a.agents.mu.Lock()
			defer a.agents.mu.Unlock()
			a.agents.nonces[string(v.Key)] = v.Until
			return nil
		}),
		each(ctx, st, docAgentKey, func(_ string, v storedIdem) error {
			a.agents.mu.Lock()
			defer a.agents.mu.Unlock()
			a.agents.idem[string(v.Key)] = v.Txn
			return nil
		}),
		each(ctx, st, docApproval, func(id string, v storedApproval) error {
			ap := v.AgentApproval
			ap.idem = string(v.Idem)
			if ap.State == "APPROVING" { // the process died while paying it
				known, err := a.recall(ap.TxnID)
				if err != nil {
					return err
				}
				if known {
					ap.State = "APPROVED"
				} else {
					ap.State, ap.TxnID = "PENDING", ""
				}
			}
			a.agentX.mu.Lock()
			defer a.agentX.mu.Unlock()
			a.agentX.approvals[id], a.agentX.byIdem[ap.idem] = &ap, id
			return nil
		}),
		each(ctx, st, docToken, func(id string, v agentToken) error {
			a.agentX.mu.Lock()
			defer a.agentX.mu.Unlock()
			a.agentX.tokens[id] = &v
			return nil
		}),
		each(ctx, st, docConsent, func(id string, v storedSealed) error {
			a.agentX.mu.Lock()
			defer a.agentX.mu.Unlock()
			a.agentX.consent[id] = v.sealed()
			return nil
		}),
		a.loadRequests(ctx, st),
		each(ctx, st, docX402, func(id string, v map[string]any) error {
			a.x402v2.mu.Lock()
			defer a.x402v2.mu.Unlock()
			if a.x402v2.m == nil {
				a.x402v2.m = map[string]map[string]any{}
			}
			a.x402v2.m[id] = v
			return nil
		}),
		each(ctx, st, docACP, func(id string, v storedACP) error {
			s := v.ACPSession
			s.merchant, s.created, s.idem = v.Shop, v.Created, v.Idem
			a.acp.mu.Lock()
			defer a.acp.mu.Unlock()
			a.acp.m[id] = &s
			if s.idem != "" {
				a.acp.idem[s.merchant+"\x00"+s.idem] = id
			}
			return nil
		}),
		each(ctx, st, docDevice, func(_ string, v storedDevice) error {
			a.dev.mu.Lock()
			defer a.dev.mu.Unlock()
			a.dev.keys[v.VPA] = v.Keys
			return nil
		}),
		each(ctx, st, docNotice, func(id string, v StatusNotice) error {
			if v.State == "operational" { // cleared
				return nil
			}
			a.notices.mu.Lock()
			defer a.notices.mu.Unlock()
			if a.notices.by == nil {
				a.notices.by = map[string]StatusNotice{}
			}
			a.notices.by[id] = v
			return nil
		}),
	)
}

func (a *App) loadRequests(ctx context.Context, st StateStore) error {
	by := map[string][]storedSealed{}
	docs, err := st.NewestDocs(ctx, docRequest, requestsRead)
	if err != nil {
		return err
	}
	for _, raw := range docs {
		var v storedSealed
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("a stored agent request cannot be read: %w", err)
		}
		by[v.Agent] = append(by[v.Agent], v)
	}
	a.agentX.mu.Lock()
	defer a.agentX.mu.Unlock()
	for agent, l := range by {
		sort.Slice(l, func(i, j int) bool { return l[i].At.Before(l[j].At) })
		if len(l) > requestsKept {
			l = l[len(l)-requestsKept:]
		}
		for _, r := range l {
			a.agentX.requests[agent] = append(a.agentX.requests[agent], r.sealed())
		}
	}
	return nil
}

// chargeID makes the id of a payment under a mandate, in the cell that holds the mandate.
func (a *App) chargeID(key string) (txnid.ID, error) {
	a.mu.Lock()
	it, ok := a.mandates[key]
	a.mu.Unlock()
	if !ok || it.Direction != "outgoing" {
		return txnid.ID{}, ErrNotFound
	}
	mid, err := txnid.Parse(it.ID)
	if err != nil {
		return txnid.ID{}, err
	}
	return a.newTxnIDIn(mid.Cell())
}
