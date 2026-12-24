package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
)

// Agents that spend (ADR-087). A payer registers an AI agent by its public key and blocks money
// for it at their own bank, with their PIN, in the manner of UPI Reserve Pay. The agent then
// asks this PSP to pay with requests it signs; the PSP checks the signature, the clock and that
// the request is not a replay, and sends the payment with the agent and reserve named. The
// payer's bank decides every payment against the reserve: the agent, the payee, the cap, the
// expiry and what is left. Neither the agent nor this PSP can move more than the payer blocked.

const (
	docAgent       = "agent"
	agentClockSkew = 5 * time.Minute
	agentMaxDays   = 90
	agentMaxPerPay = 10000 * 100 // ₹10,000, the most a reserve can hold at the bank
)

// AgentReg is a registered agent.
type AgentReg struct {
	ID        string    `json:"id"`
	Payer     string    `json:"payer"`
	Name      string    `json:"name"`
	PublicKey string    `json:"publicKey"` // Ed25519, base64url, 32 bytes
	ReserveID string    `json:"reserveId"`
	Created   time.Time `json:"created"`
	Revoked   bool      `json:"revoked,omitempty"`
	// TokenHash is the SHA-256 of the agent's MCP access token (ADR-091), for clients that cannot
	// sign each request. The token itself is shown to the payer once.
	TokenHash string `json:"tokenHash,omitempty"`
}

type agentStore struct {
	mu     sync.Mutex
	m      map[string]*AgentReg
	nonces map[string]time.Time // agent id + nonce -> when it may be forgotten
	idem   map[string]string    // agent id + idempotency key -> txn id
}

func (s *agentStore) init() {
	if s.m == nil {
		s.m, s.nonces, s.idem = map[string]*AgentReg{}, map[string]time.Time{}, map[string]string{}
	}
}

func (s *agentStore) get(id string) (AgentReg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	r, ok := s.m[id]
	if !ok {
		return AgentReg{}, false
	}
	return *r, true
}

func randomID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// AgentSetup is what a payer submits to let an agent spend.
type AgentSetup struct {
	Payer      string   `json:"payer"`
	Name       string   `json:"name"`
	PublicKey  string   `json:"publicKey"`
	Amount     string   `json:"amount"`     // rupees blocked for the agent
	PerPayment string   `json:"perPayment"` // rupees, the most one payment may take
	Days       int      `json:"days"`
	Payees     []string `json:"payees"` // empty: any payee
	PIN        string   `json:"pin"`
}

// AgentView is what the payer app shows about an agent and its reserve.
type AgentView struct {
	AgentReg
	Remaining  int64     `json:"remaining"`
	Spent      int64     `json:"spent"`
	PerPayment int64     `json:"perPayment"`
	Expires    int64     `json:"expires"`
	Payees     []string  `json:"payees"`
	Status     string    `json:"status"`
	Payments   []Payment `json:"payments"`
	// AccessToken is returned once, when the agent is registered.
	AccessToken string `json:"accessToken,omitempty"`
}

func parseAgentKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(s), "="))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: the public key is an Ed25519 key, 32 bytes in base64url", ErrInvalid)
	}
	return ed25519.PublicKey(b), nil
}

// RegisterAgent registers an agent and blocks money for it at the payer's bank, which checks the PIN.
func (a *App) RegisterAgent(ctx context.Context, in AgentSetup) (AgentView, error) {
	if err := checkPayer(in.Payer); err != nil {
		return AgentView{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > 60 {
		return AgentView{}, fmt.Errorf("%w: give the agent a name, up to 60 characters", ErrInvalid)
	}
	if _, err := parseAgentKey(in.PublicKey); err != nil {
		return AgentView{}, err
	}
	amt, err := ParseAmount(in.Amount)
	if err != nil {
		return AgentView{}, err
	}
	per, err := ParseAmount(in.PerPayment)
	if err != nil {
		return AgentView{}, err
	}
	switch {
	case per > amt:
		return AgentView{}, fmt.Errorf("%w: one payment cannot be more than the whole amount", ErrInvalid)
	case amt > agentMaxPerPay:
		return AgentView{}, fmt.Errorf("%w: an agent can hold at most ₹10,000", ErrInvalid)
	case in.Days < 1 || in.Days > agentMaxDays:
		return AgentView{}, fmt.Errorf("%w: choose between 1 and %d days", ErrInvalid, agentMaxDays)
	case len(in.Payees) > 20:
		return AgentView{}, fmt.Errorf("%w: list at most 20 payees", ErrInvalid)
	case in.PIN == "":
		return AgentView{}, fmt.Errorf("%w: enter your PIN to block the money", ErrInvalid)
	}
	payees := []string{}
	for _, p := range in.Payees {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			if !strings.Contains(p, "@") || len(p) > 256 {
				return AgentView{}, fmt.Errorf("%w: a payee looks like name@bank", ErrInvalid)
			}
			payees = append(payees, p)
		}
	}
	if err := a.checkDevice(ctx, in.Payer); err != nil { // a bound address needs its device too (ADR-058)
		return AgentView{}, err
	}
	token := randomID("aat_") + randomID("")
	reg := &AgentReg{ID: randomID("agt_"), Payer: in.Payer, Name: name, PublicKey: strings.TrimRight(strings.TrimSpace(in.PublicKey), "="),
		ReserveID: randomID("rsv_"), Created: a.now(), TokenHash: tokenHash(token)}
	h, err := a.liteHeader(in.Payer)
	if err != nil {
		return AgentView{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	r, err := a.switchc.CreateAgentReserve(cctx, connect.NewRequest(&openupiv1.CreateAgentReserveRequest{Header: h, PayerVpa: in.Payer,
		ReserveId: reg.ReserveID, AgentId: reg.ID, Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"},
		PerPayment: &openupiv1.Amount{MinorUnits: per, Currency: "INR"}, ExpiresAtUnix: a.now().Add(time.Duration(in.Days) * 24 * time.Hour).Unix(),
		Payees: payees, EncryptedPinBlock: []byte(in.PIN)}))
	if err != nil {
		return AgentView{}, fmt.Errorf("the bank did not answer; nothing was blocked if the agent does not appear in your list: %w", err)
	}
	if c := r.Msg.GetCode(); c != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		return AgentView{}, fmt.Errorf("%w: your bank said %s", ErrInvalid, strings.ToLower(strings.ReplaceAll(short(c.String(), "RESPONSE_CODE_"), "_", " ")))
	}
	a.agents.mu.Lock()
	a.agents.init()
	a.agents.m[reg.ID] = reg
	a.agents.mu.Unlock()
	a.keepConsent(*reg, in, per, amt, payees, short(r.Msg.GetCode().String(), "RESPONSE_CODE_"))
	if err := a.putDoc(docAgent, reg.ID, reg); err != nil {
		return AgentView{}, err
	}
	v := a.agentView(ctx, *reg)
	v.AccessToken = token // shown once, for an MCP client that cannot sign (ADR-091)
	return v, nil
}

// agentView reads the agent's reserve from the bank and its payments from this PSP.
func (a *App) agentView(ctx context.Context, reg AgentReg) AgentView {
	v := AgentView{AgentReg: reg, Status: "UNKNOWN", Payees: []string{}, Payments: []Payment{}}
	v.TokenHash = "" // never shown, even hashed
	if h, err := a.liteHeader(reg.Payer); err == nil {
		cctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
		r, err := a.switchc.GetAgentReserve(cctx, connect.NewRequest(&openupiv1.GetAgentReserveRequest{Header: h, PayerVpa: reg.Payer, ReserveId: reg.ReserveID}))
		cancel()
		if err == nil && r.Msg.GetCode() == openupiv1.ResponseCode_RESPONSE_CODE_OK {
			m := r.Msg
			v.Remaining, v.Spent, v.PerPayment, v.Expires, v.Status = m.GetRemaining().GetMinorUnits(), m.GetSpent().GetMinorUnits(), m.GetPerPayment().GetMinorUnits(), m.GetExpiresAtUnix(), m.GetStatus()
			if len(m.GetPayees()) > 0 {
				v.Payees = m.GetPayees()
			}
		}
	}
	a.mu.Lock()
	for _, p := range a.payments {
		if p.Agent == reg.ID {
			v.Payments = append(v.Payments, *p)
		}
	}
	a.mu.Unlock()
	sort.Slice(v.Payments, func(i, j int) bool { return v.Payments[i].CreatedAt.After(v.Payments[j].CreatedAt) })
	return v
}

// Agents lists a payer's agents.
func (a *App) Agents(ctx context.Context, payer string) ([]AgentView, error) {
	if err := checkPayer(payer); err != nil {
		return nil, err
	}
	a.agents.mu.Lock()
	a.agents.init()
	regs := []AgentReg{}
	for _, r := range a.agents.m {
		if r.Payer == payer {
			regs = append(regs, *r)
		}
	}
	a.agents.mu.Unlock()
	sort.Slice(regs, func(i, j int) bool { return regs[i].Created.After(regs[j].Created) })
	out := make([]AgentView, 0, len(regs))
	for _, r := range regs {
		out = append(out, a.agentView(ctx, r))
	}
	return out, nil
}

// RevokeAgent stops an agent at once: its key stops working here, and its reserve is released
// at the bank, so the money goes back to the payer's account. No PIN: it can only protect them.
func (a *App) RevokeAgent(ctx context.Context, payer, id string) (AgentView, error) {
	a.agents.mu.Lock()
	a.agents.init()
	reg, ok := a.agents.m[id]
	if !ok || reg.Payer != payer {
		a.agents.mu.Unlock()
		return AgentView{}, ErrNotFound
	}
	reg.Revoked = true
	cp := *reg
	a.agents.mu.Unlock()
	if err := a.putDoc(docAgent, cp.ID, cp); err != nil {
		return AgentView{}, err
	}
	h, err := a.liteHeader(payer)
	if err != nil {
		return AgentView{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	if _, err := a.switchc.ReleaseAgentReserve(cctx, connect.NewRequest(&openupiv1.ReleaseAgentReserveRequest{Header: h, PayerVpa: payer, ReserveId: cp.ReserveID})); err != nil {
		// The key is already refused here, so the agent cannot pay; the release can be repeated.
		return a.agentView(ctx, cp), fmt.Errorf("the agent is stopped, but the bank did not answer about returning the money; try again: %w", err)
	}
	return a.agentView(ctx, cp), nil
}

// ---- signed requests from agents ----

// Errors an agent sees. They say what to fix, never which check of several passed.
var (
	errAgentAuth   = errors.New("the request is not signed by an active agent")
	errAgentClock  = errors.New("the request's timestamp is more than five minutes from now")
	errAgentReplay = errors.New("this nonce was already used")
)

// AgentSigningString is what an agent signs: a fixed prefix, the method, the path, the time, a
// nonce and the SHA-256 of the body, one per line.
func AgentSigningString(method, path string, ts int64, nonce string, body []byte) string {
	sum := sha256.Sum256(body)
	return "agentgrid-v1\n" + method + "\n" + path + "\n" + strconv.FormatInt(ts, 10) + "\n" + nonce + "\n" + hex.EncodeToString(sum[:])
}

// verifyAgent checks a signed request and returns the agent and its body.
func (a *App) verifyAgent(r *http.Request) (AgentReg, []byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 16<<10))
	if err != nil {
		return AgentReg{}, nil, fmt.Errorf("%w: the body is too large", ErrInvalid)
	}
	id, nonce := r.Header.Get("Agent-Id"), r.Header.Get("Agent-Nonce")
	ts, err := strconv.ParseInt(r.Header.Get("Agent-Timestamp"), 10, 64)
	sig, serr := base64.RawURLEncoding.DecodeString(strings.TrimRight(r.Header.Get("Agent-Signature"), "="))
	if id == "" || err != nil || serr != nil || len(nonce) < 16 || len(nonce) > 64 {
		return AgentReg{}, nil, errAgentAuth
	}
	reg, ok := a.agents.get(id)
	if !ok || reg.Revoked {
		return AgentReg{}, nil, errAgentAuth
	}
	key, err := parseAgentKey(reg.PublicKey)
	if err != nil || !ed25519.Verify(key, []byte(AgentSigningString(r.Method, r.URL.Path, ts, nonce, body)), sig) {
		return AgentReg{}, nil, errAgentAuth
	}
	now := a.now()
	if d := now.Sub(time.Unix(ts, 0)); d > agentClockSkew || d < -agentClockSkew {
		return AgentReg{}, nil, errAgentClock
	}
	k, until := id+"\x00"+nonce, now.Add(2*agentClockSkew+time.Minute)
	if err := a.spendNonce(k, until); err != nil {
		return AgentReg{}, nil, err
	}
	// Stored before the request is acted on, so it cannot be replayed at the next process.
	if err := a.persist(docNonce, docID(k), until, func() any { return storedNonce{[]byte(k), until} }); err != nil {
		return AgentReg{}, nil, err
	}
	return reg, body, nil
}

func (a *App) spendNonce(k string, until time.Time) error {
	now := a.now()
	a.agents.mu.Lock()
	defer a.agents.mu.Unlock()
	for k, until := range a.agents.nonces { // forget nonces past any timestamp still accepted
		if now.After(until) {
			delete(a.agents.nonces, k)
		}
	}
	if _, used := a.agents.nonces[k]; used {
		return errAgentReplay
	}
	a.agents.nonces[k] = until
	return nil
}

// AgentPay is an agent's payment request.
type AgentPay struct {
	To             string `json:"to"`
	Amount         string `json:"amount"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotencyKey"`
}

// agentPayOrAsk pays, or, above the cap or to a payee the reserve does not allow, asks the payer
// instead (ADR-088). The bank still refuses anything outside the reserve either way.
func (a *App) agentPayOrAsk(ctx context.Context, reg AgentReg, in AgentPay) (Payment, *AgentApproval, error) {
	a.agents.mu.Lock()
	a.agents.init()
	_, paidBefore := a.agents.idem[reg.ID+"\x00"+in.IdempotencyKey]
	a.agents.mu.Unlock()
	if amt, err := ParseAmount(in.Amount); err == nil && !paidBefore && strings.TrimSpace(in.IdempotencyKey) != "" {
		if why := needsApproval(a.agentView(ctx, reg), strings.ToLower(strings.TrimSpace(in.To)), amt); why != "" {
			ap := a.askApproval(reg, in, amt, why)
			return Payment{}, &ap, nil
		}
	}
	p, err := a.payAsAgent(ctx, reg, in)
	return p, nil, err
}

// payAsAgent sends a payment from the agent's reserve. The same idempotency key returns the same
// payment, retried with the same ids if it had no answer, so an agent's retry never pays twice.
func (a *App) payAsAgent(ctx context.Context, reg AgentReg, in AgentPay) (Payment, error) {
	if k := strings.TrimSpace(in.IdempotencyKey); k == "" || len(k) > 64 {
		return Payment{}, fmt.Errorf("%w: send an idempotencyKey of up to 64 characters", ErrInvalid)
	}
	ik := reg.ID + "\x00" + in.IdempotencyKey
	id, err := a.newTxnID(reg.Payer)
	if err != nil {
		return Payment{}, err
	}
	a.agents.mu.Lock()
	a.agents.init()
	txn, seen := a.agents.idem[ik]
	if !seen {
		a.agents.idem[ik] = id.String()
	}
	a.agents.mu.Unlock()
	if seen {
		if _, err := a.recall(txn); err != nil {
			return Payment{}, err
		}
		a.mu.Lock()
		p, ok := a.payments[txn]
		var cp Payment
		if ok {
			cp = *p
		}
		a.mu.Unlock()
		switch {
		case ok && (cp.Error != "" || cp.restored && !isFinal(cp.State)):
			return a.Retry(ctx, txn)
		case ok:
			return cp, nil
		}
		// The key was taken but no payment of it was ever stored, so none was sent: pay now, with
		// the id the key already has, which the switch treats as one payment whatever happens.
		if id, err = txnid.Parse(txn); err != nil {
			return Payment{}, err
		}
	}
	if err := a.keepIdem(ik, id.String()); err != nil {
		return Payment{}, err
	}
	return a.payWith(ctx, Input{From: reg.Payer, To: strings.ToLower(strings.TrimSpace(in.To)), Amount: in.Amount, Note: in.Note,
		agentID: reg.ID, reserveID: reg.ReserveID}, id)
}

func (a *App) loadAgentDocs(ctx context.Context, d DocStore) error {
	raw, err := d.LoadDocs(ctx, docAgent)
	if err != nil {
		return err
	}
	a.agents.mu.Lock()
	defer a.agents.mu.Unlock()
	a.agents.init()
	for _, b := range raw {
		var r AgentReg
		if err := json.Unmarshal(b, &r); err != nil {
			return fmt.Errorf("a stored agent cannot be read: %w", err)
		}
		a.agents.m[r.ID] = &r
	}
	return nil
}

func (a *App) agentRoutes(mux *http.ServeMux) {
	fail := func(w http.ResponseWriter, err error) {
		switch {
		case errors.Is(err, ErrInvalid):
			writeJSON(w, 400, map[string]string{"error": err.Error()})
		case errors.Is(err, ErrNotFound):
			writeJSON(w, 404, map[string]string{"error": "no such agent for this payer"})
		case errors.Is(err, errAgentAuth), errors.Is(err, errAgentClock), errors.Is(err, errAgentReplay):
			writeJSON(w, 401, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, 502, map[string]string{"error": err.Error()})
		}
	}
	// The payer's side: register, list, stop.
	mux.HandleFunc("GET /api/agents", func(w http.ResponseWriter, r *http.Request) {
		v, err := a.Agents(r.Context(), r.URL.Query().Get("payer"))
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, v)
	})
	mux.HandleFunc("POST /api/agents", func(w http.ResponseWriter, r *http.Request) {
		var in AgentSetup
		if !readBody(w, r, &in) {
			return
		}
		v, err := a.RegisterAgent(r.Context(), in)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, v)
	})
	mux.HandleFunc("POST /api/agents/revoke", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Payer, ID string }
		if !readBody(w, r, &in) {
			return
		}
		v, err := a.RevokeAgent(r.Context(), in.Payer, in.ID)
		if err != nil && v.ID == "" {
			fail(w, err)
			return
		}
		writeJSON(w, 200, v)
	})
	// The published keys of active agents (a JWKS), so a shop or another party can check that a
	// request came from an agent this PSP registered.
	mux.HandleFunc("GET /.well-known/agent-keys", func(w http.ResponseWriter, r *http.Request) {
		a.agents.mu.Lock()
		a.agents.init()
		keys := []map[string]string{}
		for _, reg := range a.agents.m {
			if !reg.Revoked {
				keys = append(keys, map[string]string{"kty": "OKP", "crv": "Ed25519", "x": reg.PublicKey, "kid": reg.ID, "use": "sig", "alg": "EdDSA"})
			}
		}
		a.agents.mu.Unlock()
		sort.Slice(keys, func(i, j int) bool { return keys[i]["kid"] < keys[j]["kid"] })
		// The PSP's own key, which seals consent and request records (ADR-088).
		keys = append(keys, map[string]string{"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(a.recordKey().Public().(ed25519.PublicKey)),
			"kid": "psp-records", "use": "sig", "alg": "EdDSA"})
		w.Header().Set("Cache-Control", "max-age=60")
		writeJSON(w, 200, map[string]any{"keys": keys})
	})
	// The agent's side: every request signed.
	mux.HandleFunc("POST /agent/v1/pay", func(w http.ResponseWriter, r *http.Request) {
		reg, body, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		var in AgentPay
		dec := json.NewDecoder(strings.NewReader(string(body)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "send JSON with to, amount, note and idempotencyKey"})
			return
		}
		a.keepRequest(reg.ID, r, body)
		p, ap, err := a.agentPayOrAsk(r.Context(), reg, in)
		switch {
		case err != nil:
			fail(w, err)
		case ap != nil:
			writeJSON(w, 202, map[string]any{"state": "NEEDS_APPROVAL", "approval": *ap})
		default:
			writeJSON(w, 200, p)
		}
	})
	a.agentMoreRoutes(mux, fail)
	a.agentSellRoutes(mux, fail)
	a.ap2Routes(mux, fail)
	a.x402v2Routes(mux, fail)
	a.agentMCPRoutes(mux)
	mux.HandleFunc("GET /agent/v1/reserve", func(w http.ResponseWriter, r *http.Request) {
		reg, _, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		v := a.agentView(r.Context(), reg)
		writeJSON(w, 200, map[string]any{"agent": reg.ID, "remaining": v.Remaining, "spent": v.Spent, "perPayment": v.PerPayment,
			"expires": v.Expires, "payees": v.Payees, "status": v.Status})
	})
}
