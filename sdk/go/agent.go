package agentgrid

// Agent helpers (ADR-087 to ADR-099). Standard library only.
//
// AgentClient is an AI agent that pays from the reserve its payer blocked at their bank. Every
// request is signed with the agent's Ed25519 key; the payer's bank checks every payment.
// VerifyReceipt and VerifyPSPJWT are for the other side: an API checking a pay-per-call receipt,
// or anyone checking an AP2 mandate the PSP signed.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var b64u = base64.RawURLEncoding

// AgentSigningString is the exact text an agent signs (see agentgrid.md).
func AgentSigningString(method, path string, timestamp int64, nonce string, body []byte) string {
	sum := sha256.Sum256(body)
	return strings.Join([]string{"agentgrid-v1", method, path, strconv.FormatInt(timestamp, 10), nonce, hex.EncodeToString(sum[:])}, "\n")
}

// AgentKey turns a 32-byte Ed25519 seed in base64url into a private key.
func AgentKey(seed string) (ed25519.PrivateKey, error) {
	b, err := b64u.DecodeString(strings.TrimRight(strings.TrimSpace(seed), "="))
	if err != nil || len(b) != ed25519.SeedSize {
		return nil, &Error{Message: "an agent key is a 32-byte Ed25519 seed in base64url", Code: "BAD_CONFIG"}
	}
	return ed25519.NewKeyFromSeed(b), nil
}

// AgentPublicKey is the public half of an agent key, base64url, to give the payer at registration.
func AgentPublicKey(k ed25519.PrivateKey) string {
	return b64u.EncodeToString(k.Public().(ed25519.PublicKey))
}

// AgentClient signs every request as one agent.
type AgentClient struct {
	BaseURL string
	AgentID string
	Key     ed25519.PrivateKey
	HTTP    *http.Client
}

// NewAgentClient makes a client from the agent id and its seed (base64url).
func NewAgentClient(baseURL, agentID, seed string) (*AgentClient, error) {
	k, err := AgentKey(seed)
	if err != nil {
		return nil, err
	}
	if baseURL == "" || agentID == "" {
		return nil, &Error{Message: "baseURL and agentID are required", Code: "BAD_CONFIG"}
	}
	return &AgentClient{BaseURL: strings.TrimRight(baseURL, "/"), AgentID: agentID, Key: k, HTTP: &http.Client{Timeout: 15 * time.Second}}, nil
}

func (c *AgentClient) call(ctx context.Context, method, path string, body any) (int, map[string]any, error) {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	nb := make([]byte, 18)
	_, _ = rand.Read(nb)
	ts, nonce := time.Now().Unix(), b64u.EncodeToString(nb)
	sig := ed25519.Sign(c.Key, []byte(AgentSigningString(method, path, ts, nonce, raw)))
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, &Error{Message: err.Error(), Code: "BAD_CONFIG"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Agent-Id", c.AgentID)
	req.Header.Set("Agent-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("Agent-Nonce", nonce)
	req.Header.Set("Agent-Signature", b64u.EncodeToString(sig))
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return 0, nil, &Error{Message: "could not reach the PSP: " + err.Error(), Code: "NETWORK"}
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if res.StatusCode >= 300 && res.StatusCode != 202 {
		msg, _ := out["error"].(string)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", res.StatusCode)
		}
		return res.StatusCode, out, &Error{Message: msg, Status: res.StatusCode, Body: out}
	}
	return res.StatusCode, out, nil
}

// Pay pays a UPI address. A new idempotencyKey per purchase, the same one to retry. Above the cap
// the answer is {"state": "NEEDS_APPROVAL", "approval": …} with status 202.
func (c *AgentClient) Pay(ctx context.Context, to, amount, note, idempotencyKey string) (map[string]any, error) {
	if idempotencyKey == "" {
		return nil, &Error{Message: "idempotencyKey is required: a new one per purchase, the same one to retry", Code: "BAD_REQUEST"}
	}
	r, err := Rupees(amount)
	if err != nil {
		return nil, err
	}
	_, out, err := c.call(ctx, "POST", "/agent/v1/pay", map[string]string{"to": to, "amount": r, "note": note, "idempotencyKey": idempotencyKey})
	return out, err
}

// PayOrder pays a shop's checkout order (order_…).
func (c *AgentClient) PayOrder(ctx context.Context, orderID string) (map[string]any, error) {
	_, out, err := c.call(ctx, "POST", "/agent/v1/checkout", map[string]string{"orderId": orderID})
	return out, err
}

// Reserve says what the reserve allows now.
func (c *AgentClient) Reserve(ctx context.Context) (map[string]any, error) {
	_, out, err := c.call(ctx, "GET", "/agent/v1/reserve", nil)
	return out, err
}

// Approval says whether the payer approved a waiting purchase.
func (c *AgentClient) Approval(ctx context.Context, id string) (map[string]any, error) {
	_, out, err := c.call(ctx, "GET", "/agent/v1/approvals/"+url.PathEscape(id), nil)
	return out, err
}

// MakeToken makes a one-time token for one payee and one exact amount.
func (c *AgentClient) MakeToken(ctx context.Context, payee, amount string, minutes int) (map[string]any, error) {
	r, err := Rupees(amount)
	if err != nil {
		return nil, err
	}
	_, out, err := c.call(ctx, "POST", "/agent/v1/tokens", map[string]any{"payee": payee, "amount": r, "minutes": minutes})
	return out, err
}

// PayAPICall pays an API's Agentgrid 402 (payTo, amount, resource, nonce) and returns the X-Payment value.
func (c *AgentClient) PayAPICall(ctx context.Context, payTo, amount, resource, nonce string) (string, error) {
	_, out, err := c.call(ctx, "POST", "/agent/v1/x402/pay", map[string]string{"payTo": payTo, "amount": amount, "resource": resource, "nonce": nonce})
	if err != nil {
		return "", err
	}
	h, _ := out["header"].(string)
	return h, nil
}

// X402Authorize turns an x402 v2 PaymentRequired (the decoded PAYMENT-REQUIRED header) into the
// PAYMENT-SIGNATURE header value. Nothing is paid until the API settles it, once.
func (c *AgentClient) X402Authorize(ctx context.Context, paymentRequired map[string]any) (string, error) {
	_, out, err := c.call(ctx, "POST", "/agent/v1/x402/v2/authorize", map[string]any{"paymentRequired": paymentRequired})
	if err != nil {
		return "", err
	}
	h, _ := out["header"].(string)
	return h, nil
}

// PayCartMandate pays an AP2 CartMandate and returns {"payment_mandate": …, "order": …}.
func (c *AgentClient) PayCartMandate(ctx context.Context, cartMandate map[string]any, paymentMandateID string) (map[string]any, error) {
	body := map[string]any{"cart_mandate": cartMandate}
	if paymentMandateID != "" {
		body["payment_mandate_id"] = paymentMandateID
	}
	_, out, err := c.call(ctx, "POST", "/agent/v1/ap2/pay", body)
	return out, err
}

// IntentMandate returns the reserve as an AP2 IntentMandate with the PSP's attestation.
func (c *AgentClient) IntentMandate(ctx context.Context) (map[string]any, error) {
	_, out, err := c.call(ctx, "GET", "/agent/v1/ap2/intent", nil)
	return out, err
}

// Receipt is a pay-per-call receipt: base64url record bytes and the PSP's signature over them.
type Receipt struct {
	Record    string `json:"record"`
	Signature string `json:"signature"`
}

func pspKey(recordKey string) (ed25519.PublicKey, error) {
	b, err := b64u.DecodeString(strings.TrimRight(recordKey, "="))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, &Error{Message: "the PSP record key is 32 bytes in base64url (kid psp-records in /.well-known/agent-keys)", Code: "BAD_CONFIG"}
	}
	return b, nil
}

// VerifyReceipt checks a pay-per-call receipt against the PSP's record key and returns what it
// says. The API must still check payTo, the amount, the resource and that the nonce is its own, once.
func VerifyReceipt(r Receipt, recordKey string) (map[string]any, error) {
	pub, err := pspKey(recordKey)
	if err != nil {
		return nil, err
	}
	rec, err1 := b64u.DecodeString(strings.TrimRight(r.Record, "="))
	sig, err2 := b64u.DecodeString(strings.TrimRight(r.Signature, "="))
	if err1 != nil || err2 != nil || !ed25519.Verify(pub, rec, sig) {
		return nil, &Error{Message: "the receipt is not signed by this PSP", Code: "BAD_SIGNATURE"}
	}
	var paid map[string]any
	if json.Unmarshal(rec, &paid) != nil || paid["type"] != "x402-receipt" {
		return nil, &Error{Message: "not a pay-per-call receipt", Code: "BAD_SIGNATURE"}
	}
	return paid, nil
}

// VerifyPSPJWT checks a JWT the PSP signed (an AP2 merchant_authorization, user_authorization or
// attestation) and returns its claims. An expired one is refused.
func VerifyPSPJWT(token, recordKey string) (map[string]any, error) {
	pub, err := pspKey(recordKey)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, &Error{Message: "not a compact JWT", Code: "BAD_SIGNATURE"}
	}
	hb, _ := b64u.DecodeString(parts[0])
	var h map[string]any
	if json.Unmarshal(hb, &h) != nil || h["alg"] != "EdDSA" {
		return nil, &Error{Message: "the JWT is not EdDSA", Code: "BAD_SIGNATURE"}
	}
	sig, err := b64u.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, &Error{Message: "the JWT is not signed by this PSP", Code: "BAD_SIGNATURE"}
	}
	pb, _ := b64u.DecodeString(parts[1])
	var c map[string]any
	if err := json.Unmarshal(pb, &c); err != nil {
		return nil, &Error{Message: "the JWT's claims are not JSON", Code: "BAD_SIGNATURE"}
	}
	if exp, ok := c["exp"].(float64); ok && time.Now().Unix() >= int64(exp) {
		return nil, &Error{Message: "the JWT has expired", Code: "STALE"}
	}
	return c, nil
}
