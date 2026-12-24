package app

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Selling to agents (ADR-089), the merchant side of ADR-087:
//   - Agent checkout: an agent pays a shop's order from its reserve with one signed call, no
//     browser. The order records the agent, and the shop's webhook says the payer was an agent
//     this PSP verified.
//   - Pay per call: an API answers HTTP 402 with its price; the agent pays from its reserve here,
//     and gets a receipt sealed with this PSP's published key that the API checks, offline or at
//     /x402/verify. Each call is one real UPI payment; nothing is settled later in a batch.
//   - Sessions: a chat or voice agent asks for a payment in one call and gets what to show or say:
//     the checkout link, the UPI link for any app, and optionally the link sent by message.

// ---- agent checkout ----

// AgentCheckout pays an order from the agent's reserve. The payer's bank checks the payment
// against the reserve like any other agent payment.
func (a *App) AgentCheckout(ctx context.Context, reg AgentReg, orderID string) (Order, error) {
	if _, ok := a.GetOrder(orderID); !ok {
		return Order{}, ErrNotFound
	}
	return a.CheckoutPay(ctx, orderID, Input{From: reg.Payer, agentID: reg.ID, reserveID: reg.ReserveID})
}

// orderAgent is the agent of the order's winning payment, if an agent paid it. Caller holds gmu.
func orderAgent(o Order) string {
	for _, at := range o.Attempts {
		if at.State == "SUCCESS" && at.Agent != "" {
			return at.Agent
		}
	}
	return ""
}

// ---- pay per call ----

// X402Requirement is what an API puts in its 402 answer, and what the agent pays.
type X402Requirement struct {
	PayTo    string `json:"payTo"`
	Amount   string `json:"amount"`   // rupees, as in "0.50"
	Resource string `json:"resource"` // the URL being paid for
	Nonce    string `json:"nonce"`    // chosen by the API, once per request it answered with 402
}

var x402Nonce = regexp.MustCompile(`^[A-Za-z0-9_.:-]{8,128}$`)

// X402Receipt is the sealed proof the agent sends back to the API. The record travels as
// base64url so that no JSON library on the way can reorder or re-escape the signed bytes.
type X402Receipt struct {
	Record    string `json:"record"`    // base64url of the record's JSON bytes
	Signature string `json:"signature"` // Ed25519 by the PSP's record key over those bytes, base64url
}

// X402Paid is what a receipt says.
type X402Paid struct {
	Type     string    `json:"type"`
	TxnID    string    `json:"txnId"`
	Agent    string    `json:"agent"`
	PayTo    string    `json:"payTo"`
	Amount   int64     `json:"amount"` // paise
	Resource string    `json:"resource"`
	Nonce    string    `json:"nonce"`
	PaidAt   time.Time `json:"paidAt"`
}

// PayPerCall pays an API's price from the agent's reserve and returns a receipt. The same
// resource and nonce pay once: asking again returns the same payment and receipt.
func (a *App) PayPerCall(ctx context.Context, reg AgentReg, req X402Requirement) (X402Receipt, Payment, error) {
	u, err := url.Parse(req.Resource)
	switch {
	case err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(req.Resource) > 1024:
		return X402Receipt{}, Payment{}, fmt.Errorf("%w: resource is the URL being paid for", ErrInvalid)
	case !x402Nonce.MatchString(req.Nonce):
		return X402Receipt{}, Payment{}, fmt.Errorf("%w: nonce is 8 to 128 letters, digits or _.:-", ErrInvalid)
	}
	sum := sha256.Sum256([]byte(req.Resource + "\x00" + req.Nonce))
	p, err := a.payAsAgent(ctx, reg, AgentPay{To: req.PayTo, Amount: req.Amount, Note: "API call " + u.Host + u.Path, IdempotencyKey: "x402-" + hex.EncodeToString(sum[:20])})
	if err != nil {
		return X402Receipt{}, Payment{}, err
	}
	if p.State != "SUCCESS" {
		return X402Receipt{}, p, nil // no receipt for a payment that did not succeed
	}
	s := a.seal(X402Paid{Type: "x402-receipt", TxnID: p.TxnID, Agent: reg.ID, PayTo: p.To, Amount: p.Amount, Resource: req.Resource, Nonce: req.Nonce, PaidAt: p.UpdatedAt})
	return X402Receipt{Record: base64.RawURLEncoding.EncodeToString(s.Record), Signature: s.Signature}, p, nil
}

// VerifyX402Receipt checks a receipt against the PSP's record key (published as psp-records in
// /.well-known/agent-keys). An API must still check that payTo is itself, the amount is its price,
// and the nonce is one it issued and has not accepted before.
func VerifyX402Receipt(pub ed25519.PublicKey, r X402Receipt) (X402Paid, error) {
	sig, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(r.Signature, "="))
	rec, rerr := base64.RawURLEncoding.DecodeString(strings.TrimRight(r.Record, "="))
	if err != nil || rerr != nil || !ed25519.Verify(pub, rec, sig) {
		return X402Paid{}, errors.New("the receipt is not signed by this PSP")
	}
	var p X402Paid
	if err := json.Unmarshal(rec, &p); err != nil || p.Type != "x402-receipt" {
		return X402Paid{}, errors.New("the receipt is not a pay-per-call receipt")
	}
	return p, nil
}

// ---- sessions for chat and voice agents ----

// SessionInput asks for a payment inside a conversation.
type SessionInput struct {
	OrderInput
	Channel string `json:"channel"` // chat or voice
	SendTo  string `json:"sendTo"`  // optional phone number to send the link to
}

func (a *App) createSession(ctx context.Context, m Merchant, in SessionInput) (map[string]any, error) {
	if in.Channel != "chat" && in.Channel != "voice" {
		return nil, fmt.Errorf("%w: channel is chat or voice", ErrInvalid)
	}
	o, err := a.CreateOrder(m, in.OrderInput)
	if err != nil {
		return nil, err
	}
	view := a.merchantView(o)
	link, _ := a.OrderLink(o.ID)
	amount := FormatMoney(o.Currency, o.Amount)
	out := map[string]any{"order": view, "checkoutUrl": view["checkoutUrl"], "upiLink": link}
	if in.Channel == "voice" {
		out["say"] = fmt.Sprintf("I've sent you a payment link for %s. Open it and pay in any UPI app; I'll know the moment it's paid.", amount)
	} else {
		out["show"] = fmt.Sprintf("Pay %s to %s: %s", amount, m.Name, view["checkoutUrl"])
	}
	if p := strings.TrimSpace(in.SendTo); p != "" {
		n := a.cfg.Gateway.Notifier
		if n == nil {
			return out, fmt.Errorf("%w: this server cannot send messages", ErrInvalid)
		}
		if err := n.Send(ctx, p, fmt.Sprintf("%s asks you to pay %s: %s", m.Name, amount, view["checkoutUrl"])); err != nil {
			out["sent"] = false
			out["sendError"] = err.Error()
		} else {
			out["sent"] = true
		}
	}
	return out, nil
}

func (a *App) agentSellRoutes(mux *http.ServeMux, fail func(http.ResponseWriter, error)) {
	mux.HandleFunc("POST /agent/v1/checkout", func(w http.ResponseWriter, r *http.Request) {
		reg, body, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		var in struct{ OrderID string }
		if err := json.Unmarshal(body, &in); err != nil || in.OrderID == "" {
			writeJSON(w, 400, map[string]string{"error": "send JSON with orderId"})
			return
		}
		a.keepRequest(reg.ID, r, body)
		o, err := a.AgentCheckout(r.Context(), reg, in.OrderID)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, a.publicOrder(o))
	})
	mux.HandleFunc("POST /agent/v1/x402/pay", func(w http.ResponseWriter, r *http.Request) {
		reg, body, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		var in X402Requirement
		if err := json.Unmarshal(body, &in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "send JSON with payTo, amount, resource and nonce from the API's 402 answer"})
			return
		}
		a.keepRequest(reg.ID, r, body)
		rc, p, err := a.PayPerCall(r.Context(), reg, in)
		if err != nil {
			fail(w, err)
			return
		}
		if p.State != "SUCCESS" {
			writeJSON(w, 402, map[string]any{"error": "the payment did not go through", "payment": p})
			return
		}
		b, _ := json.Marshal(rc)
		writeJSON(w, 200, map[string]any{"receipt": rc, "header": base64.RawURLEncoding.EncodeToString(b), "payment": p})
	})
	// For an API that would rather ask than check the signature itself.
	mux.HandleFunc("POST /x402/verify", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Receipt X402Receipt }
		if !readBody(w, r, &in) {
			return
		}
		paid, err := VerifyX402Receipt(a.recordKey().Public().(ed25519.PublicKey), in.Receipt)
		if err != nil {
			writeJSON(w, 200, map[string]any{"valid": false, "error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"valid": true, "paid": paid})
	})
}
