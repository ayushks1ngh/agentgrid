package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// x402 v2 (ADR-099): Agentgrid is a facilitator for the x402 protocol, version 2
// (github.com/coinbase/x402, specs/x402-specification-v2.md), on a fiat network:
//   - scheme "exact", network "upi:in" (CAIP-2 style, as the spec suggests for non-blockchain
//     networks), asset "INR", amount in paise as a decimal string, payTo a UPI address.
//   - The payment payload is {"token": "apt_…"}: a one-time token the agent made for exactly that
//     payee and amount (ADR-088). /verify only reads it. /settle spends it and pays from the agent's
//     reserve, which the payer's bank checks; the transaction id is the UPI transaction.
//   - Settling the same token again answers with the same settlement, so a resource server can
//     retry safely.
// The v1 pay-first flow with sealed receipts (ADR-089) stays as it is.

const (
	x402Version = 2
	x402Scheme  = "exact"
	x402Network = "upi:in"
)

// X402V2Requirements is x402 v2's PaymentRequirements.
type X402V2Requirements struct {
	Scheme            string         `json:"scheme"`
	Network           string         `json:"network"`
	Amount            string         `json:"amount"` // paise, as a decimal string
	Asset             string         `json:"asset"`  // "INR"
	PayTo             string         `json:"payTo"`  // a UPI address
	MaxTimeoutSeconds int            `json:"maxTimeoutSeconds"`
	Extra             map[string]any `json:"extra,omitempty"`
}

// X402V2Payload is x402 v2's PaymentPayload.
type X402V2Payload struct {
	X402Version int                `json:"x402Version"`
	Resource    map[string]any     `json:"resource,omitempty"`
	Accepted    X402V2Requirements `json:"accepted"`
	Payload     struct {
		Token string `json:"token"`
	} `json:"payload"`
	Extensions map[string]any `json:"extensions,omitempty"`
}

type x402Settled struct {
	mu sync.Mutex
	m  map[string]map[string]any // token hash -> the settlement answer
}

func (r X402V2Requirements) check() (int64, error) {
	if r.Scheme != x402Scheme || r.Network != x402Network {
		return 0, fmt.Errorf("unsupported_scheme: Agentgrid settles scheme %q on network %q", x402Scheme, x402Network)
	}
	if strings.ToUpper(r.Asset) != "INR" {
		return 0, errors.New("invalid_payment_requirements: the asset on upi:in is INR")
	}
	amt, err := strconv.ParseInt(r.Amount, 10, 64)
	if err != nil || amt <= 0 {
		return 0, errors.New("invalid_payment_requirements: amount is paise as a whole number, such as \"50\" for ₹0.50")
	}
	if !strings.Contains(r.PayTo, "@") {
		return 0, errors.New("invalid_payment_requirements: payTo is a UPI address, name@bank")
	}
	return amt, nil
}

// X402Verify checks a payment against the requirements without spending anything.
func (a *App) X402Verify(p X402V2Payload, req X402V2Requirements) (payer string, err error) {
	amt, err := req.check()
	if err != nil {
		return "", err
	}
	if p.X402Version != x402Version {
		return "", errors.New("invalid_x402_version: this facilitator speaks x402 version 2")
	}
	x := &a.agentX
	x.mu.Lock()
	x.init()
	t := x.tokens[tokenHash(p.Payload.Token)]
	var tc agentToken
	if t != nil {
		tc = *t
	}
	x.mu.Unlock()
	switch {
	case t == nil:
		return "", errors.New("invalid_payload: the token is unknown")
	case tc.Used:
		return "", errors.New("invalid_payload: the token was already spent")
	case a.now().After(tc.Expires):
		return "", errors.New("invalid_payload: the token has expired")
	case tc.Payee != strings.ToLower(strings.TrimSpace(req.PayTo)):
		return "", errors.New("invalid_payload: the token is for another payee")
	case tc.Amount != amt:
		return "", errors.New("invalid_payload: the token is for another amount")
	}
	reg, ok := a.agents.get(tc.Agent)
	if !ok || reg.Revoked {
		return "", errors.New("invalid_payload: the agent that made the token was stopped")
	}
	return reg.ID, nil
}

// X402Settle spends the token and pays from the agent's reserve. It answers in x402 v2's
// SettlementResponse shape; the same token answers the same way again.
func (a *App) X402Settle(ctx context.Context, p X402V2Payload, req X402V2Requirements) map[string]any {
	h := tokenHash(p.Payload.Token)
	s := &a.x402v2
	s.mu.Lock()
	if prev, ok := s.m[h]; ok {
		s.mu.Unlock()
		return prev
	}
	s.mu.Unlock()
	answer := func(ok bool, reason, txn, payer string) map[string]any {
		out := map[string]any{"success": ok, "transaction": txn, "network": x402Network, "payer": payer}
		if reason != "" {
			out["errorReason"] = reason
		}
		return out
	}
	x := &a.agentX
	payer, err := a.X402Verify(p, req)
	if err != nil {
		// The token may be spent because this very settlement was being paid when the process
		// stopped. Its payment has an idempotency key, so asking for it again returns that payment.
		if reg, t, ok := a.x402Unfinished(p, req); ok {
			return a.x402Pay(ctx, reg, t, req, answer)
		}
		reason, _, _ := strings.Cut(err.Error(), ":")
		return answer(false, reason, "", "")
	}
	x.mu.Lock()
	t := x.tokens[h]
	if t == nil || t.Used { // spent by a racing settle between the check and here
		x.mu.Unlock()
		return a.x402Recall(h, answer(false, "invalid_payload", "", payer))
	}
	t.Used = true
	tc := *t
	x.mu.Unlock()
	if a.keepSpent(t) != nil {
		return answer(false, "unexpected_settle_error", "", payer)
	}
	reg, _ := a.agents.get(payer)
	return a.x402Pay(ctx, reg, tc, req, answer)
}

func x402Key(tokenHash string) string { return "x402t-" + tokenHash[:40] }

// x402Unfinished finds a token that a settlement spent but never answered for.
func (a *App) x402Unfinished(p X402V2Payload, req X402V2Requirements) (AgentReg, agentToken, bool) {
	h := tokenHash(p.Payload.Token)
	x := &a.agentX
	x.mu.Lock()
	t := x.tokens[h]
	if t == nil || !t.Used {
		x.mu.Unlock()
		return AgentReg{}, agentToken{}, false
	}
	tc := *t
	x.mu.Unlock()
	if amt, err := req.check(); err != nil || amt != tc.Amount || tc.Payee != strings.ToLower(strings.TrimSpace(req.PayTo)) {
		return AgentReg{}, agentToken{}, false
	}
	reg, ok := a.agents.get(tc.Agent)
	a.agents.mu.Lock()
	_, paying := a.agents.idem[tc.Agent+"\x00"+x402Key(h)] // absent when the token was spent at a checkout instead
	a.agents.mu.Unlock()
	return reg, tc, ok && paying
}

// x402Pay pays for a spent token, once however often it is called, and remembers the answer.
func (a *App) x402Pay(ctx context.Context, reg AgentReg, t agentToken, req X402V2Requirements, answer func(bool, string, string, string) map[string]any) map[string]any {
	h, payer, s := t.Hash, reg.ID, &a.x402v2
	pay, err := a.payAsAgent(ctx, reg, AgentPay{To: req.PayTo, Amount: FormatMoney("INR", t.Amount), Note: "x402 payment", IdempotencyKey: x402Key(h)})
	var out map[string]any
	switch {
	case err != nil:
		out = answer(false, "unexpected_settle_error", "", payer)
	case pay.State == "SUCCESS":
		out = answer(true, "", pay.TxnID, payer)
	case pay.State == "FAILED" || pay.State == "DECLINED" || pay.State == "EXPIRED":
		out = answer(false, "payment_refused", pay.TxnID, payer)
	default: // still with the bank: pending (a lost reply is DEEMED, never failed); the spec wants the id
		out = answer(false, "settlement_pending", pay.TxnID, payer)
	}
	s.mu.Lock()
	if s.m == nil {
		s.m = map[string]map[string]any{}
	}
	s.m[h] = out
	s.mu.Unlock()
	if err == nil { // an answer that names no payment is not worth repeating after a restart
		_ = a.persist(docX402, h, a.now().Add(recordsKeptFor), func() any { return out })
	}
	return out
}

func (a *App) x402Recall(h string, fallback map[string]any) map[string]any {
	a.x402v2.mu.Lock()
	defer a.x402v2.mu.Unlock()
	if prev, ok := a.x402v2.m[h]; ok {
		return prev
	}
	return fallback
}

// X402Authorize makes the payment payload for one of a 402's accepted requirements: a one-time
// token for exactly that payee and amount, wrapped as x402 v2 wants it. Nothing is paid until a
// resource server settles it.
func (a *App) X402Authorize(reg AgentReg, required map[string]any) (X402V2Payload, string, error) {
	raw, _ := json.Marshal(required["accepts"])
	var accepts []X402V2Requirements
	_ = json.Unmarshal(raw, &accepts)
	var pick *X402V2Requirements
	for i := range accepts {
		if _, err := accepts[i].check(); err == nil {
			pick = &accepts[i]
			break
		}
	}
	if pick == nil {
		return X402V2Payload{}, "", fmt.Errorf("%w: the 402 offers no %s payment on %s", ErrInvalid, x402Scheme, x402Network)
	}
	amt, _ := strconv.ParseInt(pick.Amount, 10, 64)
	minutes := 5
	if pick.MaxTimeoutSeconds > 300 {
		minutes = (pick.MaxTimeoutSeconds + 59) / 60
	}
	tok, err := a.IssueAgentToken(reg, pick.PayTo, FormatMoney("INR", amt), minutes)
	if err != nil {
		return X402V2Payload{}, "", err
	}
	p := X402V2Payload{X402Version: x402Version, Accepted: *pick}
	if res, ok := required["resource"].(map[string]any); ok {
		p.Resource = res
	}
	p.Payload.Token = tok["token"].(string)
	b, _ := json.Marshal(p)
	return p, base64.StdEncoding.EncodeToString(b), nil
}

func (a *App) x402v2Routes(mux *http.ServeMux, fail func(http.ResponseWriter, error)) {
	mux.HandleFunc("GET /x402/v2/supported", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"kinds":      []map[string]any{{"x402Version": x402Version, "scheme": x402Scheme, "network": x402Network}},
			"extensions": []string{},
			"signers":    map[string][]string{},
		})
	})
	type facReq struct {
		X402Version         int                `json:"x402Version"`
		PaymentPayload      X402V2Payload      `json:"paymentPayload"`
		PaymentRequirements X402V2Requirements `json:"paymentRequirements"`
	}
	mux.HandleFunc("POST /x402/v2/verify", func(w http.ResponseWriter, r *http.Request) {
		var in facReq
		if !readBody(w, r, &in) {
			return
		}
		payer, err := a.X402Verify(in.PaymentPayload, in.PaymentRequirements)
		if err != nil {
			reason, _, _ := strings.Cut(err.Error(), ":")
			writeJSON(w, 200, map[string]any{"isValid": false, "invalidReason": reason, "invalidMessage": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"isValid": true, "payer": payer})
	})
	mux.HandleFunc("POST /x402/v2/settle", func(w http.ResponseWriter, r *http.Request) {
		var in facReq
		if !readBody(w, r, &in) {
			return
		}
		writeJSON(w, 200, a.X402Settle(r.Context(), in.PaymentPayload, in.PaymentRequirements))
	})
	// For the agent: turn a 402's PaymentRequired into the PAYMENT-SIGNATURE header value.
	mux.HandleFunc("POST /agent/v1/x402/v2/authorize", func(w http.ResponseWriter, r *http.Request) {
		reg, body, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		var in struct {
			PaymentRequired map[string]any `json:"paymentRequired"`
		}
		if err := json.Unmarshal(body, &in); err != nil || in.PaymentRequired == nil {
			writeJSON(w, 400, map[string]string{"error": "send JSON with paymentRequired: the decoded PAYMENT-REQUIRED header of the 402"})
			return
		}
		a.keepRequest(reg.ID, r, body)
		p, header, err := a.X402Authorize(reg, in.PaymentRequired)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"paymentPayload": p, "header": header})
	})
}
