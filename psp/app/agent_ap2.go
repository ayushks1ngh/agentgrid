package app

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// AP2 (ADR-099): Agentgrid speaks the mandate format of Google's Agent Payments Protocol
// (github.com/google-agentic-commerce/AP2, code/sdk/python/ap2/models). Three records:
//   - CartMandate: a shop's order as a cart, signed for the shop (merchant_authorization, a JWT).
//   - PaymentMandate: what an agent paid for that cart, with the payer's authorisation. On UPI the
//     payer authorised the reserve with their PIN at their bank (ADR-087), so user_authorization is
//     the PSP's attestation of that reserve over the cart and payment hashes, not a wallet credential.
//   - IntentMandate: an agent's reserve, described as AP2 describes a human-not-present intent.
// Every signature is EdDSA by the PSP's record key, published as kid "psp-records" in
// /.well-known/agent-keys. Hashes are SHA-256, base64url, over canonical JSON: the record's keys
// sorted, no spaces (canonicalJSON).

type ap2Amount struct {
	Currency string  `json:"currency"`
	Value    float64 `json:"value"`
}

type ap2Item struct {
	Label        string    `json:"label"`
	Amount       ap2Amount `json:"amount"`
	RefundPeriod int       `json:"refund_period"`
}

type ap2Method struct {
	SupportedMethods string         `json:"supported_methods"`
	Data             map[string]any `json:"data,omitempty"`
}

type ap2Details struct {
	ID           string    `json:"id"`
	DisplayItems []ap2Item `json:"display_items"`
	Total        ap2Item   `json:"total"`
}

type ap2PaymentRequest struct {
	MethodData []ap2Method `json:"method_data"`
	Details    ap2Details  `json:"details"`
}

// AP2CartContents is AP2's CartContents.
type AP2CartContents struct {
	ID                           string            `json:"id"`
	UserCartConfirmationRequired bool              `json:"user_cart_confirmation_required"`
	PaymentRequest               ap2PaymentRequest `json:"payment_request"`
	CartExpiry                   string            `json:"cart_expiry"`
	MerchantName                 string            `json:"merchant_name"`
}

// AP2CartMandate is AP2's CartMandate.
type AP2CartMandate struct {
	Contents              AP2CartContents `json:"contents"`
	MerchantAuthorization string          `json:"merchant_authorization,omitempty"`
}

// AP2PaymentMandateContents is AP2's PaymentMandateContents.
type AP2PaymentMandateContents struct {
	PaymentMandateID    string         `json:"payment_mandate_id"`
	PaymentDetailsID    string         `json:"payment_details_id"`
	PaymentDetailsTotal ap2Item        `json:"payment_details_total"`
	PaymentResponse     map[string]any `json:"payment_response"`
	MerchantAgent       string         `json:"merchant_agent"`
	Timestamp           string         `json:"timestamp"`
}

// AP2PaymentMandate is AP2's PaymentMandate.
type AP2PaymentMandate struct {
	PaymentMandateContents AP2PaymentMandateContents `json:"payment_mandate_contents"`
	UserAuthorization      string                    `json:"user_authorization,omitempty"`
}

// AP2IntentMandate is AP2's IntentMandate.
type AP2IntentMandate struct {
	UserCartConfirmationRequired bool     `json:"user_cart_confirmation_required"`
	NaturalLanguageDescription   string   `json:"natural_language_description"`
	Merchants                    []string `json:"merchants"`
	SKUs                         []string `json:"skus"`
	RequiresRefundability        bool     `json:"requires_refundability"`
	IntentExpiry                 string   `json:"intent_expiry"`
}

// canonicalJSON is v as JSON with every object's keys sorted and no spaces.
func canonicalJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var any_ any
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	if err := d.Decode(&any_); err != nil {
		return nil, err
	}
	return json.Marshal(any_) // Go writes map keys sorted
}

func hashOf(v any) (string, error) {
	b, err := canonicalJSON(v)
	if err != nil {
		return "", err
	}
	s := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(s[:]), nil
}

// signJWT makes a compact JWS, EdDSA by the PSP's record key.
func (a *App) signJWT(claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": "psp-records"})
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	return in + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(a.recordKey(), []byte(in)))
}

// VerifyPSPJWT checks a JWT signed by the PSP's record key and returns its claims. exp, when set,
// must be in the future at now.
func VerifyPSPJWT(pub ed25519.PublicKey, tok string, now time.Time) (map[string]any, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a compact JWT")
	}
	hb, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	pb, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, errors.New("the JWT is not base64url")
	}
	var h map[string]any
	if json.Unmarshal(hb, &h) != nil || h["alg"] != "EdDSA" {
		return nil, errors.New("the JWT is not EdDSA")
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, errors.New("the JWT is not signed by this PSP")
	}
	var c map[string]any
	if err := json.Unmarshal(pb, &c); err != nil {
		return nil, errors.New("the JWT's claims are not JSON")
	}
	if exp, ok := c["exp"].(float64); ok && now.Unix() >= int64(exp) {
		return nil, errors.New("the JWT has expired")
	}
	return c, nil
}

func ap2Money(cur string, minor int64) ap2Amount {
	if cur == "" {
		cur = "INR"
	}
	return ap2Amount{Currency: cur, Value: float64(minor) / 100}
}

// CartMandateFor is an open order as an AP2 CartMandate, signed for its shop for 15 minutes (or
// until the order expires, if sooner).
func (a *App) CartMandateFor(orderID string) (AP2CartMandate, error) {
	o, ok := a.GetOrder(orderID)
	if !ok {
		return AP2CartMandate{}, ErrNotFound
	}
	if o.Status != "CREATED" {
		return AP2CartMandate{}, fmt.Errorf("%w: only an order nobody has paid yet can be a cart (this one is %s)", ErrInvalid, o.Status)
	}
	m, ok := a.merchant(o.MerchantID)
	if !ok {
		return AP2CartMandate{}, ErrNotFound
	}
	now := a.now()
	exp := now.Add(15 * time.Minute)
	if !o.ExpiresAt.IsZero() && o.ExpiresAt.Before(exp) {
		exp = o.ExpiresAt
	}
	label := o.Note
	if label == "" {
		label = "Order " + o.OrderID
	}
	total := ap2Item{Label: "Total", Amount: ap2Money(o.Currency, o.Amount)}
	c := AP2CartContents{
		ID: o.ID,
		PaymentRequest: ap2PaymentRequest{
			MethodData: []ap2Method{{SupportedMethods: "upi", Data: map[string]any{"payee": m.VPA, "network": "upi:in"}}},
			Details:    ap2Details{ID: o.ID, DisplayItems: []ap2Item{{Label: label, Amount: total.Amount}}, Total: total},
		},
		CartExpiry:   exp.UTC().Format(time.RFC3339),
		MerchantName: m.Name,
	}
	h, err := hashOf(c)
	if err != nil {
		return AP2CartMandate{}, err
	}
	jwt := a.signJWT(map[string]any{"iss": "agentgrid", "sub": m.ID, "aud": "agentgrid", "iat": now.Unix(), "exp": exp.Unix(),
		"jti": randomID("cm_"), "cart_hash": h})
	return AP2CartMandate{Contents: c, MerchantAuthorization: jwt}, nil
}

// checkCart verifies a CartMandate this PSP signed, and that it still matches its order.
func (a *App) checkCart(cm AP2CartMandate) (Order, error) {
	claims, err := VerifyPSPJWT(a.recordKey().Public().(ed25519.PublicKey), cm.MerchantAuthorization, a.now())
	if err != nil {
		return Order{}, fmt.Errorf("%w: merchant_authorization: %v", ErrInvalid, err)
	}
	h, err := hashOf(cm.Contents)
	if err != nil || claims["cart_hash"] != h {
		return Order{}, fmt.Errorf("%w: the cart was changed after the shop signed it", ErrInvalid)
	}
	o, ok := a.GetOrder(cm.Contents.ID)
	if !ok {
		return Order{}, ErrNotFound
	}
	if m, ok := a.merchant(o.MerchantID); !ok || claims["sub"] != m.ID {
		return Order{}, fmt.Errorf("%w: the cart is not this order's shop's", ErrInvalid)
	}
	if want := ap2Money(o.Currency, o.Amount); cm.Contents.PaymentRequest.Details.Total.Amount != want {
		return Order{}, fmt.Errorf("%w: the cart's total is not the order's", ErrInvalid)
	}
	return o, nil
}

// PayCartMandate pays a CartMandate from the agent's reserve and returns the PaymentMandate.
func (a *App) PayCartMandate(ctx context.Context, reg AgentReg, cm AP2CartMandate, mandateID string) (AP2PaymentMandate, Order, error) {
	o, err := a.checkCart(cm)
	if err != nil {
		return AP2PaymentMandate{}, Order{}, err
	}
	paid, err := a.AgentCheckout(ctx, reg, o.ID)
	if err != nil {
		return AP2PaymentMandate{}, Order{}, err
	}
	if mandateID == "" || len(mandateID) > 64 {
		mandateID = randomID("pm_")
	}
	txn := ""
	a.gmu.Lock()
	if cur, ok := a.orders[o.ID]; ok {
		for _, at := range cur.Attempts {
			if at.State == "SUCCESS" {
				txn = at.TxnID
			}
		}
	}
	a.gmu.Unlock()
	d := cm.Contents.PaymentRequest.Details
	pmc := AP2PaymentMandateContents{
		PaymentMandateID: mandateID, PaymentDetailsID: d.ID, PaymentDetailsTotal: d.Total,
		PaymentResponse: map[string]any{"request_id": d.ID, "method_name": "upi",
			"details": map[string]any{"txn_id": txn, "status": paid.Status, "reserve_id": reg.ReserveID, "agent_id": reg.ID}},
		MerchantAgent: o.MerchantID, Timestamp: a.now().UTC().Format(time.RFC3339),
	}
	ch, _ := hashOf(cm)
	ph, _ := hashOf(pmc)
	ua := a.signJWT(map[string]any{"iss": "agentgrid", "sub": reg.Payer, "aud": o.MerchantID, "iat": a.now().Unix(),
		"typ": "agentgrid-reserve-authorization", "agent": reg.ID, "reserve": reg.ReserveID,
		"note":             "The payer authorised this reserve with their UPI PIN at their bank; the bank checked this payment against it.",
		"transaction_data": []string{ch, ph}})
	return AP2PaymentMandate{PaymentMandateContents: pmc, UserAuthorization: ua}, paid, nil
}

// IntentMandateFor describes the agent's reserve as an AP2 IntentMandate, with the PSP's attestation.
func (a *App) IntentMandateFor(ctx context.Context, reg AgentReg) (AP2IntentMandate, string) {
	v := a.agentView(ctx, reg)
	desc := fmt.Sprintf("%s may spend up to %s in all, at most %s a payment, from a reserve the payer blocked at their bank with their UPI PIN.",
		reg.Name, FormatMoney("INR", v.Remaining), FormatMoney("INR", v.PerPayment))
	if len(v.Payees) > 0 {
		desc += " Only these payees: " + strings.Join(v.Payees, ", ") + "."
	}
	im := AP2IntentMandate{NaturalLanguageDescription: desc, Merchants: v.Payees, IntentExpiry: time.Unix(v.Expires, 0).UTC().Format(time.RFC3339)}
	if len(im.Merchants) == 0 {
		im.Merchants = nil
	}
	h, _ := hashOf(im)
	att := a.signJWT(map[string]any{"iss": "agentgrid", "sub": reg.Payer, "iat": a.now().Unix(), "exp": v.Expires,
		"typ": "agentgrid-intent-attestation", "agent": reg.ID, "reserve": reg.ReserveID, "intent_hash": h})
	return im, att
}

func (a *App) ap2Routes(mux *http.ServeMux, fail func(http.ResponseWriter, error)) {
	// A shop's open order as a CartMandate, for an agent that shops by AP2. Public like the order's
	// checkout page: the id is the secret, and the cart says only what checkout shows.
	mux.HandleFunc("GET /gw/v1/public/orders/{id}/ap2-cart", func(w http.ResponseWriter, r *http.Request) {
		cm, err := a.CartMandateFor(r.PathValue("id"))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, cm)
	})
	mux.HandleFunc("POST /agent/v1/ap2/pay", func(w http.ResponseWriter, r *http.Request) {
		reg, body, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		var in struct {
			CartMandate      AP2CartMandate `json:"cart_mandate"`
			PaymentMandateID string         `json:"payment_mandate_id"`
		}
		if err := json.Unmarshal(body, &in); err != nil || in.CartMandate.MerchantAuthorization == "" {
			writeJSON(w, 400, map[string]string{"error": "send JSON with cart_mandate: a CartMandate from /gw/v1/public/orders/{id}/ap2-cart"})
			return
		}
		a.keepRequest(reg.ID, r, body)
		pm, o, err := a.PayCartMandate(r.Context(), reg, in.CartMandate, in.PaymentMandateID)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"payment_mandate": pm, "order": a.publicOrder(o)})
	})
	mux.HandleFunc("GET /agent/v1/ap2/intent", func(w http.ResponseWriter, r *http.Request) {
		reg, _, err := a.verifyAgent(r)
		if err != nil {
			fail(w, err)
			return
		}
		im, att := a.IntentMandateFor(r.Context(), reg)
		writeJSON(w, 200, map[string]any{"intent_mandate": im, "attestation": att})
	})
}
