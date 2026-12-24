package e2e

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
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

// Selling to agents (ADR-089): an agent pays a shop's order with one signed call, pays an API
// per call and gets a receipt the API can check, and a shop asks for a payment inside a chat.
func TestShopsAndAPIsSellToAgents(t *testing.T) {
	sw, w := liteNet(t)
	keySum := sha256.Sum256([]byte("shop-key"))
	shop := app.Merchant{ID: "shop-1", Name: "Bob Stores", VPA: "bob@beta", KeySHA256: hex.EncodeToString(keySum[:])}
	psp := app.New(app.Config{ID: "psp-alpha", Cell: uint(cell), Timeout: 2 * time.Second, Gateway: app.GatewayConfig{Merchants: []app.Merchant{shop}, PublicURL: "https://pay.example"}}, sw, nil)
	srv := httptest.NewServer(psp.Handler())
	t.Cleanup(srv.Close)
	call := func(method, path, bearer string, body any) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r.StatusCode, out
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, agent := call("POST", "/api/agents", "", map[string]any{"payer": "alice@alpha", "name": "Buyer", "publicKey": base64.RawURLEncoding.EncodeToString(pub),
		"amount": "200.00", "perPayment": "100.00", "days": 7, "pin": pin})
	id, _ := agent["id"].(string)
	if id == "" {
		t.Fatalf("register: %v", agent)
	}
	n := 0
	signed := func(path string, body any) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(body)
		n++
		ts, nonce := time.Now().Unix(), "sell-nonce-"+strconv.Itoa(n)+"-abcdef"
		req, _ := http.NewRequest("POST", srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Agent-Id", id)
		req.Header.Set("Agent-Timestamp", strconv.FormatInt(ts, 10))
		req.Header.Set("Agent-Nonce", nonce)
		req.Header.Set("Agent-Signature", base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(app.AgentSigningString("POST", path, ts, nonce, b)))))
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r.StatusCode, out
	}

	// 1. Agent checkout: one signed call pays the order, and the shop sees who paid.
	order, err := psp.CreateOrder(shop, app.OrderInput{OrderID: "ORD-7", Amount: "75.00"})
	if err != nil {
		t.Fatal(err)
	}
	if code, out := signed("/agent/v1/checkout", map[string]string{"orderId": order.ID}); code != 200 {
		t.Fatalf("agent checkout: %d %v", code, out)
	}
	if code, o := call("GET", "/gw/v1/orders/"+order.ID, "shop-key", nil); code != 200 || o["status"] != "PAID" || o["paidByAgent"] != id {
		t.Fatalf("the shop's view: %d %v", code, o)
	}

	// 2. Pay per call: the API's price, paid once per nonce, with a receipt the API checks.
	req := map[string]string{"payTo": "bob@beta", "amount": "0.50", "resource": "https://api.example/v1/search?q=chai", "nonce": "api-nonce-0001"}
	code, paid := signed("/agent/v1/x402/pay", req)
	if code != 200 {
		t.Fatalf("pay per call: %d %v", code, paid)
	}
	_, again := signed("/agent/v1/x402/pay", req)
	if again["payment"].(map[string]any)["txnId"] != paid["payment"].(map[string]any)["txnId"] {
		t.Fatal("the same resource and nonce paid twice")
	}
	if _, _, bob := w.balances(); bob != 5_000+7_500+50 {
		t.Fatalf("Bob should have the order and one call: %d", bob)
	}
	r, _ := http.Get(srv.URL + "/.well-known/agent-keys")
	var jwks struct{ Keys []map[string]string }
	_ = json.NewDecoder(r.Body).Decode(&jwks)
	r.Body.Close()
	var recordKey ed25519.PublicKey
	for _, k := range jwks.Keys {
		if k["kid"] == "psp-records" {
			recordKey, _ = base64.RawURLEncoding.DecodeString(k["x"])
		}
	}
	rb, _ := json.Marshal(paid["receipt"])
	var receipt app.X402Receipt
	_ = json.Unmarshal(rb, &receipt)
	got, err := app.VerifyX402Receipt(recordKey, receipt)
	if err != nil || got.Nonce != "api-nonce-0001" || got.Amount != 50 || got.PayTo != "bob@beta" {
		t.Fatalf("the API checks the receipt offline: %v %+v", err, got)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(receipt.Record)
	receipt.Record = base64.RawURLEncoding.EncodeToString(bytes.Replace(raw, []byte(`"amount":50`), []byte(`"amount":5000`), 1))
	if _, out := call("POST", "/x402/verify", "", map[string]any{"receipt": receipt}); out["valid"] != false {
		t.Fatalf("a changed receipt passed: %v", out)
	}

	// 3. A payment inside a conversation: one call, what to show and say.
	code, s := call("POST", "/gw/v1/sessions", "shop-key", map[string]any{"orderId": "CALL-1", "amount": "49.00", "channel": "voice"})
	if code != 200 || !strings.HasPrefix(s["upiLink"].(string), "upi://pay") || s["say"] == nil || !strings.Contains(s["checkoutUrl"].(string), "/checkout/") {
		t.Fatalf("session: %d %v", code, s)
	}
	if code, _ := call("POST", "/gw/v1/sessions", "", map[string]any{"orderId": "CALL-2", "amount": "49.00", "channel": "chat"}); code != 401 {
		t.Fatalf("a session without the shop's key: %d", code)
	}
	w.expectJournalsBalance()
}
