package e2e

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

// An AI agent spends on UPI rails (ADR-087): the payer blocks money for it at their own bank
// with their PIN, the agent pays with signed requests and no PIN, and the bank alone decides
// each payment against the reserve. Through the real switch, banks and PSP over HTTP.
func TestAnAgentPaysFromItsReserveAndTheBankHoldsTheLine(t *testing.T) {
	sw, w := liteNet(t)
	shop := app.Merchant{ID: "shop-1", Name: "Bob Stores", VPA: "bob@beta", KeySHA256: strings.Repeat("a", 64)}
	psp := app.New(app.Config{ID: "psp-alpha", Cell: uint(cell), Timeout: 2 * time.Second, Gateway: app.GatewayConfig{Merchants: []app.Merchant{shop}, PublicURL: "https://pay.example"}}, sw, nil)
	srv := httptest.NewServer(psp.Handler())
	t.Cleanup(srv.Close)

	post := func(path string, body any) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(body)
		r, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r.StatusCode, out
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	key := base64.RawURLEncoding.EncodeToString(pub)
	setup := map[string]any{"payer": "alice@alpha", "name": "Grocery agent", "publicKey": key, "amount": "200.00", "perPayment": "50.00",
		"days": 7, "payees": []string{"bob@beta"}}

	setup["pin"] = "0000"
	if code, out := post("/api/agents", setup); code != 400 {
		t.Fatalf("a wrong PIN blocked money: %d %v", code, out)
	}
	setup["pin"] = pin
	code, agent := post("/api/agents", setup)
	if code != 200 || agent["status"] != "ACTIVE" || agent["remaining"].(float64) != 20000 {
		t.Fatalf("register: %d %v", code, agent)
	}
	id := agent["id"].(string)
	if alice, _, _ := w.balances(); alice != 100_000-20_000 {
		t.Fatalf("the blocked money left Alice's spendable balance: %d", alice)
	}

	n := 0
	signed := func(method, path string, body any, sign ed25519.PrivateKey, ts time.Time, nonce string) (int, map[string]any) {
		t.Helper()
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		if nonce == "" {
			n++
			nonce = "nonce-" + strconv.Itoa(n) + "-" + hex.EncodeToString(pub[:4])
		}
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Agent-Id", id)
		req.Header.Set("Agent-Timestamp", strconv.FormatInt(ts.Unix(), 10))
		req.Header.Set("Agent-Nonce", nonce)
		req.Header.Set("Agent-Signature", base64.RawURLEncoding.EncodeToString(ed25519.Sign(sign, []byte(app.AgentSigningString(method, path, ts.Unix(), nonce, b)))))
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r.StatusCode, out
	}
	pay := func(key, to, amount string) map[string]any {
		t.Helper()
		code, out := signed("POST", "/agent/v1/pay", map[string]string{"to": to, "amount": amount, "idempotencyKey": key}, priv, time.Now(), "")
		if code != 200 {
			t.Fatalf("pay %s: %d %v", key, code, out)
		}
		return out
	}

	for i := 1; i <= 4; i++ { // four payments of ₹50 use up the ₹200
		if p := pay("k"+strconv.Itoa(i), "bob@beta", "50.00"); p["state"] != "SUCCESS" || p["agent"] != id {
			t.Fatalf("payment %d: %v", i, p)
		}
	}
	if p := pay("k1", "bob@beta", "50.00"); p["state"] != "SUCCESS" {
		t.Fatalf("a repeated idempotency key: %v", p)
	}
	if _, _, bob := w.balances(); bob != 5_000+20_000 {
		t.Fatalf("a repeat paid twice, or a payment went missing: Bob has %d", bob)
	}
	if p := pay("k5", "bob@beta", "1.00"); p["state"] != "FAILED" || p["code"] != "INSUFFICIENT_FUNDS" {
		t.Fatalf("past what was blocked: %v", p)
	}

	// ADR-088: above the cap, the purchase waits for the payer instead of failing, and the payer
	// approves it with their PIN as an ordinary payment.
	code, out := signed("POST", "/agent/v1/pay", map[string]string{"to": "bob@beta", "amount": "80.00", "idempotencyKey": "big"}, priv, time.Now(), "")
	if code != 202 || out["state"] != "NEEDS_APPROVAL" {
		t.Fatalf("over the cap: %d %v", code, out)
	}
	apID := out["approval"].(map[string]any)["id"].(string)
	if code, again := signed("POST", "/agent/v1/pay", map[string]string{"to": "bob@beta", "amount": "80.00", "idempotencyKey": "big"}, priv, time.Now(), ""); code != 202 || again["approval"].(map[string]any)["id"] != apID {
		t.Fatalf("the same request asks once: %d %v", code, again)
	}
	if code, d := post("/api/agents/approvals/decide", map[string]any{"payer": "alice@alpha", "id": apID, "approve": true, "pin": pin}); code != 200 || d["state"] != "APPROVED" {
		t.Fatalf("approve: %d %v", code, d)
	}
	if code, st := signed("GET", "/agent/v1/approvals/"+apID, nil, priv, time.Now(), ""); code != 200 || st["state"] != "APPROVED" || st["txnId"] == "" {
		t.Fatalf("the agent sees the decision: %d %v", code, st)
	}
	if _, _, bob := w.balances(); bob != 5_000+20_000+8_000 {
		t.Fatalf("the approved purchase was not paid: Bob has %d", bob)
	}

	// A one-time token for one payee and amount, which a shop's checkout redeems once.
	order, err := psp.CreateOrder(shop, app.OrderInput{OrderID: "ORD-1", Amount: "30.00"})
	if err != nil {
		t.Fatal(err)
	}
	// The first reserve is used up; a second agent, with its own reserve, makes the token.
	pub3, priv3, _ := ed25519.GenerateKey(rand.Reader)
	setup["publicKey"], setup["name"] = base64.RawURLEncoding.EncodeToString(pub3), "Shopping agent"
	_, third := post("/api/agents", setup)
	firstID, firstPriv := id, priv
	id, priv = third["id"].(string), priv3
	_, tok := signed("POST", "/agent/v1/tokens", map[string]any{"payee": "bob@beta", "amount": "30.00", "minutes": 10}, priv, time.Now(), "")
	if tok["token"] == nil {
		t.Fatalf("token: %v", tok)
	}
	if code, _ := post("/gw/v1/public/orders/"+order.ID+"/agent-token", map[string]string{"token": "apt_made-up"}); code != 400 {
		t.Fatalf("a made-up token: %d", code)
	}
	code, paid := post("/gw/v1/public/orders/"+order.ID+"/agent-token", map[string]any{"token": tok["token"]})
	if code != 200 {
		t.Fatalf("redeem: %d %v", code, paid)
	}
	if code, _ := post("/gw/v1/public/orders/"+order.ID+"/agent-token", map[string]any{"token": tok["token"]}); code != 400 && code != 409 {
		t.Fatalf("a token used twice: %d", code)
	}
	if o, _ := psp.GetOrder(order.ID); o.Status != "PAID" {
		t.Fatalf("the order paid by token: %s", o.Status)
	}
	id, priv = firstID, firstPriv

	// Evidence: the payer's consent and every request the agent signed, sealed by the PSP.
	r0, _ := http.Get(srv.URL + "/api/agents/evidence?payer=alice@alpha&id=" + id)
	var ev struct {
		Consent struct {
			Record    json.RawMessage
			Signature string
		}
		Requests []struct {
			Record    json.RawMessage
			Signature string
		}
		RecordKey string
	}
	_ = json.NewDecoder(r0.Body).Decode(&ev)
	r0.Body.Close()
	rk, _ := base64.RawURLEncoding.DecodeString(ev.RecordKey)
	sig, _ := base64.RawURLEncoding.DecodeString(ev.Consent.Signature)
	if len(rk) != ed25519.PublicKeySize || !ed25519.Verify(rk, ev.Consent.Record, sig) || len(ev.Requests) < 6 {
		t.Fatalf("evidence: consent checks %v, %d requests", len(rk) == 32 && ed25519.Verify(rk, ev.Consent.Record, sig), len(ev.Requests))
	}

	// The checks at the door: a forged signature, an old timestamp, a replayed nonce.
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	if code, _ := signed("GET", "/agent/v1/reserve", nil, other, time.Now(), ""); code != 401 {
		t.Fatalf("a request signed by another key: %d", code)
	}
	if code, _ := signed("GET", "/agent/v1/reserve", nil, priv, time.Now().Add(-10*time.Minute), ""); code != 401 {
		t.Fatalf("a request from ten minutes ago: %d", code)
	}
	if code, _ := signed("GET", "/agent/v1/reserve", nil, priv, time.Now(), "the-same-nonce-twice"); code != 200 {
		t.Fatalf("reserve: %d", code)
	}
	if code, _ := signed("GET", "/agent/v1/reserve", nil, priv, time.Now(), "the-same-nonce-twice"); code != 401 {
		t.Fatalf("a replayed nonce: %d", code)
	}

	// The key is published while the agent is active, and stopping it stops it at once.
	r, _ := http.Get(srv.URL + "/.well-known/agent-keys")
	var jwks struct{ Keys []map[string]string }
	_ = json.NewDecoder(r.Body).Decode(&jwks)
	r.Body.Close()
	found, pspKey := false, false
	for _, k := range jwks.Keys {
		found = found || (k["kid"] == id && k["x"] == key)
		pspKey = pspKey || k["kid"] == "psp-records"
	}
	if len(jwks.Keys) != 3 || !found || !pspKey {
		t.Fatalf("published keys: %+v", jwks)
	}

	// A second agent, then stop it: the payer gets the money back and its key stops working.
	pub2, priv2, _ := ed25519.GenerateKey(rand.Reader)
	setup["publicKey"], setup["name"] = base64.RawURLEncoding.EncodeToString(pub2), "Travel agent"
	_, second := post("/api/agents", setup)
	before, _, _ := w.balances()
	if code, out := post("/api/agents/revoke", map[string]string{"payer": "alice@alpha", "id": second["id"].(string)}); code != 200 || out["status"] != "RELEASED" {
		t.Fatalf("revoke: %d %v", code, out)
	}
	if after, _, _ := w.balances(); after != before+20_000 {
		t.Fatalf("the released reserve did not come back: %d -> %d", before, after)
	}
	id, priv = second["id"].(string), priv2
	if code, _ := signed("POST", "/agent/v1/pay", map[string]string{"to": "bob@beta", "amount": "1.00", "idempotencyKey": "after"}, priv, time.Now(), ""); code != 401 {
		t.Fatalf("a stopped agent paid: %d", code)
	}
	w.expectJournalsBalance()
}
