package app

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// Attempt is one try to pay an order. Its transaction id is chosen and saved
// before the payment is sent, so a crash between the two leaves an attempt that
// can be looked up at the switch instead of money moved with no order to show
// for it. State is the last state known (SENDING until the switch answers).
type Attempt struct {
	TxnID string    `json:"txnId"`
	State string    `json:"state"`
	At    time.Time `json:"at"`
	// Payer is who paid (the VPA a refund goes back to). Empty for a refund's own payment.
	Payer string `json:"payer,omitempty"`
	// Rail is the rail that carries it; empty is UPI (ADR-069).
	Rail string `json:"rail,omitempty"`
	// Agent is the AI agent that paid from its reserve, verified by this PSP (ADR-087, ADR-089).
	Agent string `json:"agent,omitempty"`
	// Logged: the payment itself is stored before it is sent (ADR-109), so an attempt whose payment
	// was never stored was never sent. Attempts saved by older versions do not have it.
	Logged bool `json:"logged,omitempty"`
	// earlier: read from the store, so the process that made it is gone.
	earlier bool
}

// stateAbandoned marks an attempt whose payment the switch has no record of,
// after a grace period: it never started, so it moved no money.
const stateAbandoned = "ABANDONED"

// OrderRecord is an order as stored: everything needed to carry on after a
// restart, including the phone code's hash and the webhook waiting to be sent.
type OrderRecord struct {
	ID         string            `json:"id"`
	MerchantID string            `json:"merchantId"`
	Merchant   string            `json:"merchant"`
	OrderID    string            `json:"orderId"`
	Amount     int64             `json:"amount"`
	Note       string            `json:"note,omitempty"`
	ReturnURL  string            `json:"returnUrl,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Status     string            `json:"status"`
	CreatedAt  time.Time         `json:"createdAt"`
	ExpiresAt  time.Time         `json:"expiresAt"`
	Attempts   []Attempt         `json:"attempts,omitempty"`
	Refunds    []Refund          `json:"refunds,omitempty"`
	EverPaid   bool              `json:"everPaid,omitempty"`
	Phone      string            `json:"phone,omitempty"`
	OTP        OTPRecord         `json:"otp"`
	Hooks      []HookRecord      `json:"hooks,omitempty"`
	// Hook is the single webhook older versions stored; it is read into Hooks and never written.
	Hook     *HookRecord `json:"hook,omitempty"`
	LastHook string      `json:"lastHook,omitempty"`
	// Fields added after the first version. Each must be here, or a restart loses it:
	// a test order would come back live (ADR-048) and a euro order as rupees (ADR-068).
	Test     bool     `json:"test,omitempty"`
	Splits   []Split  `json:"splits,omitempty"`
	Currency string   `json:"currency,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Hold     bool     `json:"hold,omitempty"`
	HoldBy   string   `json:"holdBy,omitempty"`
}

// OTPRecord is the phone code's state; only a hash of the code is kept.
type OTPRecord struct {
	Hash     []byte    `json:"hash,omitempty"`
	SentAt   time.Time `json:"sentAt"`
	Expires  time.Time `json:"expires"`
	Sends    int       `json:"sends"`
	Tries    int       `json:"tries"`
	Verified bool      `json:"verified"`
	Live     bool      `json:"live"`
}

// HookRecord is the webhook waiting to be delivered; Body is built once so a
// retry, before or after a restart, repeats the same bytes.
type HookRecord struct {
	ID      string    `json:"id"`
	Event   string    `json:"event"`
	Body    []byte    `json:"body"`
	Made    time.Time `json:"made"`
	Created time.Time `json:"created,omitempty"`
	Next    time.Time `json:"next"`
	Tries   int       `json:"tries"`
	GaveUp  bool      `json:"gaveUp"`
	Done    bool      `json:"done"`
	LastErr string    `json:"lastErr,omitempty"`
	LastAt  time.Time `json:"lastAt,omitempty"`
	App     string    `json:"app,omitempty"` // an installed app's copy (ADR-071)
}

// OrderStore keeps orders across restarts. Save replaces the stored copy of
// one order (it is an upsert by ID); Load returns everything still kept. One PSP
// process writes at a time: two replicas sharing a store would overwrite each
// other's changes, so the gateway runs as a single replica (ADR-032).
type OrderStore interface {
	Save(ctx context.Context, r OrderRecord) error
	Load(ctx context.Context) ([]OrderRecord, error)
	Delete(ctx context.Context, id string) error
}

// MemoryOrderStore is an OrderStore in memory, for tests and for a restart
// simulated by giving a second App the same store.
type MemoryOrderStore struct {
	mu   sync.Mutex
	m    map[string]OrderRecord
	docs map[string][]byte
	when map[string]docTimes
	seq  int64
	Fail error // when set, Save returns it (to test a store that is down)
}

func NewMemoryOrderStore() *MemoryOrderStore { return &MemoryOrderStore{m: map[string]OrderRecord{}} }

func (s *MemoryOrderStore) Save(_ context.Context, r OrderRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail != nil {
		return s.Fail
	}
	s.m[r.ID] = cloneRecord(r)
	return nil
}

func (s *MemoryOrderStore) Load(context.Context) ([]OrderRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]OrderRecord, 0, len(s.m))
	for _, r := range s.m {
		out = append(out, cloneRecord(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

type docTimes struct {
	saved int64
	until time.Time
}

func (s *MemoryOrderStore) SaveDoc(ctx context.Context, kind, id string, doc []byte) error {
	return s.SaveDocUntil(ctx, kind, id, doc, time.Time{})
}

func (s *MemoryOrderStore) SaveDocUntil(_ context.Context, kind, id string, doc []byte, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail != nil {
		return s.Fail
	}
	if s.docs == nil {
		s.docs, s.when = map[string][]byte{}, map[string]docTimes{}
	}
	s.seq++
	s.docs[kind+"/"+id], s.when[kind+"/"+id] = append([]byte(nil), doc...), docTimes{s.seq, until}
	return nil
}

func (s *MemoryOrderStore) NewestDocs(ctx context.Context, kind string, n int) (map[string][]byte, error) {
	all, err := s.LoadDocs(ctx, kind)
	if err != nil || len(all) <= n {
		return all, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return s.when[kind+"/"+ids[i]].saved > s.when[kind+"/"+ids[j]].saved })
	for _, id := range ids[n:] {
		delete(all, id)
	}
	return all, nil
}

func (s *MemoryOrderStore) GetDoc(_ context.Context, kind, id string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail != nil {
		return nil, s.Fail
	}
	return append([]byte(nil), s.docs[kind+"/"+id]...), nil
}

func (s *MemoryOrderStore) Ping(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Fail
}

func (s *MemoryOrderStore) LoadDocs(_ context.Context, kind string) (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range s.docs {
		if strings.HasPrefix(k, kind+"/") {
			out[strings.TrimPrefix(k, kind+"/")] = append([]byte(nil), v...)
		}
	}
	return out, nil
}

func (s *MemoryOrderStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
	return nil
}

func cloneRecord(r OrderRecord) OrderRecord {
	r.Attempts = append([]Attempt(nil), r.Attempts...)
	r.Refunds = append([]Refund(nil), r.Refunds...)
	r.OTP.Hash = append([]byte(nil), r.OTP.Hash...)
	r.Metadata = copyMeta(r.Metadata)
	r.Splits = append([]Split(nil), r.Splits...)
	r.Tags = append([]string(nil), r.Tags...)
	if r.Hook != nil {
		h := *r.Hook
		h.Body = append([]byte(nil), h.Body...)
		r.Hook = &h
	}
	hs := make([]HookRecord, len(r.Hooks))
	for i, h := range r.Hooks {
		h.Body = append([]byte(nil), h.Body...)
		hs[i] = h
	}
	if len(hs) == 0 {
		hs = nil
	}
	r.Hooks = hs
	return r
}

func (o *Order) record() OrderRecord {
	r := OrderRecord{ID: o.ID, MerchantID: o.MerchantID, Merchant: o.Merchant, OrderID: o.OrderID, Amount: o.Amount, Note: o.Note,
		ReturnURL: o.ReturnURL, Metadata: o.Metadata, Status: o.Status, CreatedAt: o.CreatedAt, ExpiresAt: o.ExpiresAt, Attempts: o.Attempts, Refunds: o.Refunds,
		EverPaid: o.everPaid, Phone: o.phone, LastHook: o.lastHook,
		Test: o.Test, Splits: o.Splits, Currency: o.Currency, Tags: o.Tags, Hold: o.Hold, HoldBy: o.HoldBy,
		OTP: OTPRecord{Hash: o.otp.hash[:], SentAt: o.otp.sentAt, Expires: o.otp.expires, Sends: o.otp.sends, Tries: o.otp.tries, Verified: o.otp.verified, Live: o.otp.live}}
	for _, d := range o.hooks {
		r.Hooks = append(r.Hooks, HookRecord{ID: d.id, Event: d.event, Body: d.body, Made: d.made, Created: d.created, Next: d.next, Tries: d.tries, GaveUp: d.gaveUp, Done: d.done, LastErr: d.lastErr, LastAt: d.lastAt, App: d.app})
	}
	return cloneRecord(r)
}

func orderFromRecord(r OrderRecord) *Order {
	r = cloneRecord(r)
	o := &Order{ID: r.ID, MerchantID: r.MerchantID, Merchant: r.Merchant, OrderID: r.OrderID, Amount: r.Amount, Note: r.Note,
		ReturnURL: r.ReturnURL, Metadata: r.Metadata, Status: r.Status, Message: orderMessage(r.Status), CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt,
		Attempts: r.Attempts, Refunds: r.Refunds, everPaid: r.EverPaid, phone: r.Phone, lastHook: r.LastHook,
		Test: r.Test, Splits: r.Splits, Currency: r.Currency, Tags: r.Tags, Hold: r.Hold, HoldBy: r.HoldBy}
	copy(o.otp.hash[:], r.OTP.Hash)
	o.otp.sentAt, o.otp.expires, o.otp.sends, o.otp.tries, o.otp.verified, o.otp.live = r.OTP.SentAt, r.OTP.Expires, r.OTP.Sends, r.OTP.Tries, r.OTP.Verified, r.OTP.Live
	if h := r.Hook; h != nil && len(r.Hooks) == 0 { // an order saved by the first version
		r.Hooks = []HookRecord{*h}
	}
	for _, h := range r.Hooks {
		if h.Created.IsZero() {
			h.Created = h.Made // an order saved before the field existed
		}
		o.hooks = append(o.hooks, &delivery{id: h.ID, event: h.Event, body: h.Body, made: h.Made, created: h.Created, next: h.Next, tries: h.Tries, gaveUp: h.GaveUp, done: h.Done, lastErr: h.LastErr, lastAt: h.LastAt, app: h.App})
	}
	return o
}

// LoadOrders reads the stored orders into memory. Call it once at start, before
// serving. Without a store (the default) orders live only in memory.
func (a *App) LoadOrders(ctx context.Context) error {
	if err := a.loadOrders(ctx); err != nil {
		return err
	}
	return a.loadState(ctx)
}

func (a *App) loadOrders(ctx context.Context) error {
	st := a.cfg.Gateway.Store
	if st == nil {
		return nil
	}
	recs, err := st.Load(ctx)
	if err != nil {
		return err
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if err := a.loadDocsLocked(ctx); err != nil {
		return err
	}
	for _, r := range recs {
		o := orderFromRecord(r)
		for _, at := range o.allAttempts() {
			at.earlier = true
		}
		a.orders[o.ID] = o
		a.index(o)
		a.byRef[refKey(o.MerchantID, o.Test, o.OrderID)] = o.ID
		for _, at := range o.Attempts {
			a.byTxn[at.TxnID] = o
		}
	}
	return nil
}

// save writes an order to the store. Caller holds gmu. A failure is returned to
// callers that cannot go on without it (creating an order, recording an attempt)
// and otherwise only logged and retried: the order stays marked dirty and the
// next tick saves it again.
func (a *App) save(o *Order) error {
	defer a.index(o)
	st := a.cfg.Gateway.Store
	if st == nil {
		return nil
	}
	if err := st.Save(context.Background(), o.record()); err != nil {
		o.dirty = true
		return err
	}
	o.dirty = false
	return nil
}

// saveLater is save for changes that can wait for the next tick if the store is down.
func (a *App) saveLater(o *Order) {
	if err := a.save(o); err != nil {
		slog.Warn("gateway: could not save an order; will retry", "order", o.ID, "err", err.Error())
	}
}
