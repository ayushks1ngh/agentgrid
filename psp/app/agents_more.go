package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// More of ADR-088, around the agent reserves of ADR-087:
//   - Approvals: a purchase above the agent's per-payment cap, or to a payee its reserve does not
//     allow, does not fail outright; it waits for the payer, who approves it with their PIN.
//   - One-time tokens: an agent can ask for a token for one payee and one amount, valid for at
//     most an hour and once, and hand it to a shop's checkout instead of paying itself (in the
//     manner of a shared payment token).
//   - Evidence: the payer's consent (what they let the agent do, confirmed by their bank) and each
//     request the agent signed are kept and sealed with the PSP's own key, for disputes.

// ---- approvals ----

// AgentApproval is a purchase waiting for the payer.
type AgentApproval struct {
	ID      string    `json:"id"`
	Agent   string    `json:"agent"`
	Name    string    `json:"agentName"`
	Payer   string    `json:"payer"`
	To      string    `json:"to"`
	Amount  int64     `json:"amount"`
	Note    string    `json:"note,omitempty"`
	Reason  string    `json:"reason"`
	State   string    `json:"state"` // PENDING, APPROVED, DECLINED
	TxnID   string    `json:"txnId,omitempty"`
	Created time.Time `json:"created"`
	idem    string
}

type agentExtras struct {
	mu        sync.Mutex
	approvals map[string]*AgentApproval
	byIdem    map[string]string // agent id + idempotency key -> approval id
	tokens    map[string]*agentToken
	consent   map[string]sealed   // agent id -> the payer's consent
	requests  map[string][]sealed // agent id -> the requests it signed, newest last
	keyOnce   sync.Once
	key       ed25519.PrivateKey
}

func (x *agentExtras) init() {
	if x.approvals == nil {
		x.approvals, x.byIdem, x.tokens = map[string]*AgentApproval{}, map[string]string{}, map[string]*agentToken{}
		x.consent, x.requests = map[string]sealed{}, map[string][]sealed{}
	}
}

// needsApproval says why a purchase must wait for the payer, or "" when the reserve allows it.
func needsApproval(v AgentView, to string, amount int64) string {
	switch {
	case v.Status != "ACTIVE":
		return ""
	case v.PerPayment > 0 && amount > v.PerPayment:
		return fmt.Sprintf("above the ₹%s it may pay at once", rupees(v.PerPayment))
	case len(v.Payees) > 0 && !slices.Contains(v.Payees, to):
		return "to a payee it is not allowed to pay"
	}
	return ""
}

func (a *App) askApproval(reg AgentReg, in AgentPay, amount int64, reason string) AgentApproval {
	ap := a.newApproval(reg, in, amount, reason)
	_ = a.keepApproval(ap.ID) // if it is lost, the agent's next try asks again
	return ap
}

func (a *App) newApproval(reg AgentReg, in AgentPay, amount int64, reason string) AgentApproval {
	x := &a.agentX
	x.mu.Lock()
	defer x.mu.Unlock()
	x.init()
	ik := reg.ID + "\x00" + in.IdempotencyKey
	if id, ok := x.byIdem[ik]; ok {
		return *x.approvals[id]
	}
	ap := &AgentApproval{ID: randomID("apr_"), Agent: reg.ID, Name: reg.Name, Payer: reg.Payer, To: strings.ToLower(strings.TrimSpace(in.To)), Amount: amount,
		Note: in.Note, Reason: reason, State: "PENDING", Created: a.now(), idem: ik}
	x.approvals[ap.ID], x.byIdem[ik] = ap, ap.ID
	return *ap
}

// Approvals lists a payer's purchases waiting for them, and recent decisions.
func (a *App) Approvals(payer string) []AgentApproval {
	x := &a.agentX
	x.mu.Lock()
	defer x.mu.Unlock()
	x.init()
	out := []AgentApproval{}
	for _, ap := range x.approvals {
		if ap.Payer == payer {
			out = append(out, *ap)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// DecideApproval approves (with the payer's PIN, as an ordinary payment the bank checks) or declines.
func (a *App) DecideApproval(ctx context.Context, payer, id string, approve bool, pin string) (AgentApproval, error) {
	x := &a.agentX
	x.mu.Lock()
	x.init()
	ap, ok := x.approvals[id]
	if !ok || ap.Payer != payer {
		x.mu.Unlock()
		return AgentApproval{}, ErrNotFound
	}
	if ap.State != "PENDING" {
		cp := *ap
		x.mu.Unlock()
		return cp, fmt.Errorf("%w: this purchase was already %s", ErrInvalid, strings.ToLower(ap.State))
	}
	if !approve {
		ap.State = "DECLINED"
		cp := *ap
		x.mu.Unlock()
		if err := a.keepApproval(id); err != nil {
			x.mu.Lock()
			defer x.mu.Unlock()
			ap.State = "PENDING"
			return *ap, err
		}
		return cp, nil
	}
	txn, err := a.newTxnID(payer)
	if err != nil {
		x.mu.Unlock()
		return AgentApproval{}, err
	}
	// One decision at a time, stored with the id its payment will have, so that a crash while
	// paying leaves something to look up and never a second purchase.
	ap.State, ap.TxnID = "APPROVING", txn.String()
	cp := *ap
	x.mu.Unlock()
	if err = a.keepApproval(id); err == nil {
		_, err = a.payChecked(ctx, Input{From: payer, To: cp.To, Amount: rupees(cp.Amount), Note: cp.Note, PIN: pin}, txn)
	}
	defer func() {
		_ = a.keepApproval(id)
		_ = a.keepPayment(txn.String())
	}()
	x.mu.Lock()
	defer x.mu.Unlock()
	if err != nil {
		ap.State, ap.TxnID = "PENDING", ""
		return *ap, err
	}
	ap.State = "APPROVED"
	a.mu.Lock()
	if q := a.payments[ap.TxnID]; q != nil {
		q.Agent = ap.Agent // shown under the agent; paid with the PIN, not from the reserve
	}
	a.mu.Unlock()
	return *ap, nil
}

// ---- one-time tokens ----

type agentToken struct {
	Hash    string
	Agent   string
	Payee   string
	Amount  int64
	Expires time.Time
	Used    bool
}

func tokenHash(t string) string { s := sha256.Sum256([]byte(t)); return hex.EncodeToString(s[:]) }

// IssueAgentToken makes a token the agent can hand to a shop: one payee, one amount, once, soon.
func (a *App) IssueAgentToken(reg AgentReg, payee, amount string, minutes int) (map[string]any, error) {
	amt, err := ParseAmount(amount)
	if err != nil {
		return nil, err
	}
	payee = strings.ToLower(strings.TrimSpace(payee))
	if !strings.Contains(payee, "@") || len(payee) > 256 {
		return nil, fmt.Errorf("%w: the payee looks like name@bank", ErrInvalid)
	}
	if minutes <= 0 || minutes > 60 {
		minutes = 15
	}
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	tok := "apt_" + base64.RawURLEncoding.EncodeToString(b)
	exp := a.now().Add(time.Duration(minutes) * time.Minute)
	x := &a.agentX
	x.mu.Lock()
	x.init()
	for k, t := range x.tokens {
		if a.now().After(t.Expires) {
			delete(x.tokens, k)
		}
	}
	x.tokens[tokenHash(tok)] = &agentToken{Hash: tokenHash(tok), Agent: reg.ID, Payee: payee, Amount: amt, Expires: exp}
	x.mu.Unlock()
	if err := a.keepToken(tokenHash(tok)); err != nil {
		return nil, err
	}
	return map[string]any{"token": tok, "payee": payee, "amount": amt, "expiresAt": exp}, nil
}

// RedeemAgentToken pays a checkout order with a token: the order's shop must be the token's
// payee and the amount must match exactly. The token is spent before the payment is sent.
func (a *App) RedeemAgentToken(ctx context.Context, orderID, token string) (Order, error) {
	a.gmu.Lock()
	o, ok := a.orders[orderID]
	var mid string
	var amount int64
	if ok {
		mid, amount = o.MerchantID, o.Amount
	}
	a.gmu.Unlock()
	if !ok {
		return Order{}, ErrNotFound
	}
	m, ok := a.merchant(mid)
	if !ok {
		return Order{}, ErrNotFound
	}
	x := &a.agentX
	x.mu.Lock()
	x.init()
	t := x.tokens[tokenHash(token)]
	switch {
	case t == nil || t.Used || a.now().After(t.Expires):
		x.mu.Unlock()
		return Order{}, fmt.Errorf("%w: this token is unknown, used or expired", ErrInvalid)
	case t.Payee != strings.ToLower(m.VPA) || t.Amount != amount:
		x.mu.Unlock()
		return Order{}, fmt.Errorf("%w: this token is for another payee or amount", ErrInvalid)
	}
	t.Used = true
	x.mu.Unlock()
	if err := a.keepSpent(t); err != nil {
		return Order{}, err
	}
	reg, ok := a.agents.get(t.Agent)
	if !ok || reg.Revoked {
		return Order{}, fmt.Errorf("%w: the agent that made this token was stopped", ErrInvalid)
	}
	return a.CheckoutPay(ctx, orderID, Input{From: reg.Payer, agentID: reg.ID, reserveID: reg.ReserveID})
}

// ---- evidence ----

// sealed is a record and the PSP's signature over its exact bytes.
type sealed struct {
	Record    json.RawMessage `json:"record"`
	Signature string          `json:"signature"` // Ed25519 by the PSP's record key, base64url
}

// recordKey is the PSP's key for sealing evidence: AGENT_RECORD_KEY (an Ed25519 seed, base64url)
// or, without it, a key that lasts until this process stops.
func (a *App) recordKey() ed25519.PrivateKey {
	x := &a.agentX
	x.keyOnce.Do(func() {
		if seed, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(os.Getenv("AGENT_RECORD_KEY"), "=")); err == nil && len(seed) == ed25519.SeedSize {
			x.key = ed25519.NewKeyFromSeed(seed)
			return
		}
		_, x.key, _ = ed25519.GenerateKey(rand.Reader)
	})
	return x.key
}

func (a *App) seal(v any) sealed {
	b, _ := json.Marshal(v)
	return sealed{Record: b, Signature: base64.RawURLEncoding.EncodeToString(ed25519.Sign(a.recordKey(), b))}
}

func (a *App) keepConsent(reg AgentReg, s AgentSetup, per, amt int64, payees []string, bankCode string) {
	rec := a.seal(map[string]any{"type": "agent-consent", "agent": reg.ID, "agentKey": reg.PublicKey, "payer": reg.Payer, "reserve": reg.ReserveID,
		"amount": amt, "perPayment": per, "days": s.Days, "payees": payees, "confirmedBy": "payer's bank, with the UPI PIN", "bankCode": bankCode, "at": a.now()})
	x := &a.agentX
	x.mu.Lock()
	x.init()
	x.consent[reg.ID] = rec
	x.mu.Unlock()
	_ = a.persist(docConsent, reg.ID, time.Time{}, func() any { return storeSealed(reg.ID, a.now(), rec) })
}

func (a *App) keepRequest(agent string, r *http.Request, body []byte) {
	rec := a.seal(map[string]any{"type": "agent-request", "agent": agent, "method": r.Method, "path": r.URL.Path, "timestamp": r.Header.Get("Agent-Timestamp"),
		"nonce": r.Header.Get("Agent-Nonce"), "agentSignature": r.Header.Get("Agent-Signature"), "body": string(body), "receivedAt": a.now()})
	x := &a.agentX
	x.mu.Lock()
	x.init()
	l := append(x.requests[agent], rec)
	if len(l) > requestsKept {
		l = l[len(l)-requestsKept:]
	}
	x.requests[agent] = l
	x.mu.Unlock()
	at := a.now()
	_ = a.persist(docRequest, randomID("req_"), at.Add(recordsKeptFor), func() any { return storeSealed(agent, at, rec) })
}

// Evidence is everything kept about an agent, for the payer or a dispute.
func (a *App) Evidence(payer, id string) (map[string]any, error) {
	reg, ok := a.agents.get(id)
	if !ok || reg.Payer != payer {
		return nil, ErrNotFound
	}
	x := &a.agentX
	x.mu.Lock()
	defer x.mu.Unlock()
	x.init()
	pub := a.recordKey().Public().(ed25519.PublicKey)
	return map[string]any{"agent": reg, "consent": x.consent[id], "requests": slices.Clone(x.requests[id]),
		"recordKey": base64.RawURLEncoding.EncodeToString(pub), "howToCheck": "Each signature is Ed25519 by recordKey over the exact bytes of its record; each agentSignature is the agent's own, over agentgrid-v1, the method, path, timestamp, nonce and the SHA-256 of the body."}, nil
}

func (a *App) agentMoreRoutes(mux *http.ServeMux, fail func(http.ResponseWriter, error)) {
	mux.HandleFunc("GET /api/agents/approvals", func(w http.ResponseWriter, r *http.Request) {
		if err := checkPayer(r.URL.Query().Get("payer")); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, a.Approvals(r.URL.Query().Get("payer")))
	})
	mux.HandleFunc("POST /api/agents/approvals/decide", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Payer, ID, PIN string
			Approve        bool
		}
		if !readBody(w, r, &in) {
			return
		}
		if in.Approve {
			if err := a.checkDevice(r.Context(), in.Payer); err != nil {
				fail(w, err)
				return
			}
		}
		ap, err := a.DecideApproval(r.Context(), in.Payer, in.ID, in.Approve, in.PIN)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, ap)
	})
	mux.HandleFunc("GET /api/agents/evidence", func(w http.ResponseWriter, r *http.Request) {
		ev, err := a.Evidence(r.URL.Query().Get("payer"), r.URL.Query().Get("id"))
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, ev)
	})
	mux.HandleFunc("GET /agent/v1/approvals/{id}", func(w http.ResponseWriter, r *http.Request) {
		reg, _, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		x := &a.agentX
		x.mu.Lock()
		x.init()
		ap, ok := x.approvals[r.PathValue("id")]
		var cp AgentApproval
		if ok {
			cp = *ap
		}
		x.mu.Unlock()
		if !ok || cp.Agent != reg.ID {
			fail(w, ErrNotFound)
			return
		}
		writeJSON(w, 200, cp)
	})
	mux.HandleFunc("POST /agent/v1/tokens", func(w http.ResponseWriter, r *http.Request) {
		reg, body, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		var in struct {
			Payee, Amount string
			Minutes       int
		}
		if err := json.Unmarshal(body, &in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "send JSON with payee, amount and minutes"})
			return
		}
		a.keepRequest(reg.ID, r, body)
		out, err := a.IssueAgentToken(reg, in.Payee, in.Amount, in.Minutes)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	// A shop's checkout (or the agent itself) pays an order with a token.
	mux.HandleFunc("POST /gw/v1/public/orders/{id}/agent-token", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Token string }
		if !readBody(w, r, &in) {
			return
		}
		o, err := a.RedeemAgentToken(r.Context(), r.PathValue("id"), strings.TrimSpace(in.Token))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, a.publicOrder(o))
	})
}
