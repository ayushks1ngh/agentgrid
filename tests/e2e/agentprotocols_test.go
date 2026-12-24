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

// The agent protocols (ADR-099), end to end on the demo banks: an AP2 cart paid from a reserve, an
// x402 v2 payment verified and settled once, and an ACP checkout session completed with a one-time
// token. The payer's bank checks every payment against the reserve.
func TestAgentProtocolsAP2X402AndACP(t *testing.T) {
	sw, w := liteNet(t)
	keySum := sha256.Sum256([]byte("shop-key"))
	shop := app.Merchant{ID: "shop-1", Name: "Bob Stores", VPA: "bob@beta", KeySHA256: hex.EncodeToString(keySum[:])}
	psp := app.New(app.Config{ID: "psp-alpha", Cell: uint(cell), Timeout: 2 * time.Second, Gateway: app.GatewayConfig{Merchants: []app.Merchant{shop}, PublicURL: "https://pay.example"}}, sw, nil)
	srv := httptest.NewServer(psp.Handler())
	t.Cleanup(srv.Close)
	do := func(method, path string, hdr map[string]string, body any) (int, map[string]any) {
		t.Helper()
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rd)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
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
	shopKey := map[string]string{"Authorization": "Bearer shop-key"}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, agent := do("POST", "/api/agents", nil, map[string]any{"payer": "alice@alpha", "name": "Buyer", "publicKey": base64.RawURLEncoding.EncodeToString(pub),
		"amount": "300.00", "perPayment": "150.00", "days": 7, "pin": pin})
	id, _ := agent["id"].(string)
	if id == "" {
		t.Fatalf("register: %v", agent)
	}
	n := 0
	signed := func(method, path string, body any) (int, map[string]any) {
		t.Helper()
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		n++
		ts, nonce := time.Now().Unix(), "proto-nonce-"+strconv.Itoa(n)+"-abcdef"
		h := map[string]string{"Agent-Id": id, "Agent-Timestamp": strconv.FormatInt(ts, 10), "Agent-Nonce": nonce,
			"Agent-Signature": base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(app.AgentSigningString(method, path, ts, nonce, b))))}
		if body == nil {
			return do(method, path, h, nil)
		}
		return do(method, path, h, json.RawMessage(b))
	}
	recordKey := func() ed25519.PublicKey {
		r, err := http.Get(srv.URL + "/.well-known/agent-keys")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var jwks struct{ Keys []map[string]string }
		_ = json.NewDecoder(r.Body).Decode(&jwks)
		for _, k := range jwks.Keys {
			if k["kid"] == "psp-records" {
				b, _ := base64.RawURLEncoding.DecodeString(k["x"])
				return b
			}
		}
		t.Fatal("no record key")
		return nil
	}()
	_, _, bob0 := w.balances()

	// 1. AP2: the shop's order as a signed cart; the agent pays it and gets a PaymentMandate.
	order, err := psp.CreateOrder(shop, app.OrderInput{OrderID: "AP2-1", Amount: "40.00", Note: "Masala chai x4"})
	if err != nil {
		t.Fatal(err)
	}
	code, cart := do("GET", "/gw/v1/public/orders/"+order.ID+"/ap2-cart", nil, nil)
	if code != 200 || cart["merchant_authorization"] == nil {
		t.Fatalf("cart: %d %v", code, cart)
	}
	if _, err := app.VerifyPSPJWT(recordKey, cart["merchant_authorization"].(string), time.Now()); err != nil {
		t.Fatalf("the cart's merchant_authorization: %v", err)
	}
	tampered, _ := json.Marshal(cart)
	tampered = bytes.Replace(tampered, []byte(`"value":40`), []byte(`"value":4`), 1)
	var bad map[string]any
	_ = json.Unmarshal(tampered, &bad)
	if code, out := signed("POST", "/agent/v1/ap2/pay", map[string]any{"cart_mandate": bad}); code != 400 {
		t.Fatalf("a cart changed after signing was paid: %d %v", code, out)
	}
	code, paid := signed("POST", "/agent/v1/ap2/pay", map[string]any{"cart_mandate": cart, "payment_mandate_id": "pm_test_1"})
	if code != 200 {
		t.Fatalf("AP2 pay: %d %v", code, paid)
	}
	pm := paid["payment_mandate"].(map[string]any)
	pmc := pm["payment_mandate_contents"].(map[string]any)
	if pmc["payment_mandate_id"] != "pm_test_1" || pmc["merchant_agent"] != "shop-1" || paid["order"].(map[string]any)["status"] != "PAID" {
		t.Fatalf("payment mandate: %v", paid)
	}
	ua, err := app.VerifyPSPJWT(recordKey, pm["user_authorization"].(string), time.Now())
	if err != nil || ua["agent"] != id || len(ua["transaction_data"].([]any)) != 2 {
		t.Fatalf("user_authorization: %v %v", err, ua)
	}
	if code, im := signed("GET", "/agent/v1/ap2/intent", nil); code != 200 || !strings.Contains(im["intent_mandate"].(map[string]any)["natural_language_description"].(string), "reserve") {
		t.Fatalf("intent mandate: %d %v", code, im)
	}

	// 2. x402 v2: the agent turns a 402 into a payment payload; the API verifies and settles it once.
	required := map[string]any{"x402Version": 2, "resource": map[string]any{"url": "https://api.example/v1/search"},
		"accepts": []map[string]any{
			{"scheme": "exact", "network": "eip155:8453", "amount": "10000", "asset": "0xUSDC", "payTo": "0xabc", "maxTimeoutSeconds": 60},
			{"scheme": "exact", "network": "upi:in", "amount": "50", "asset": "INR", "payTo": "bob@beta", "maxTimeoutSeconds": 60},
		}}
	code, auth := signed("POST", "/agent/v1/x402/v2/authorize", map[string]any{"paymentRequired": required})
	if code != 200 || auth["header"] == "" {
		t.Fatalf("authorize: %d %v", code, auth)
	}
	hdr, _ := base64.StdEncoding.DecodeString(auth["header"].(string))
	var payload map[string]any
	if json.Unmarshal(hdr, &payload) != nil || payload["x402Version"] != float64(2) {
		t.Fatalf("PAYMENT-SIGNATURE is base64 JSON of the payload: %s", hdr)
	}
	reqs := required["accepts"].([]map[string]any)[1]
	if _, v := do("POST", "/x402/v2/verify", nil, map[string]any{"x402Version": 2, "paymentPayload": payload, "paymentRequirements": reqs}); v["isValid"] != true || v["payer"] != id {
		t.Fatalf("verify: %v", v)
	}
	dear := map[string]any{"scheme": "exact", "network": "upi:in", "amount": "5000", "asset": "INR", "payTo": "bob@beta"}
	if _, v := do("POST", "/x402/v2/verify", nil, map[string]any{"x402Version": 2, "paymentPayload": payload, "paymentRequirements": dear}); v["isValid"] != false {
		t.Fatalf("a token for ₹0.50 verified for ₹50: %v", v)
	}
	_, s1 := do("POST", "/x402/v2/settle", nil, map[string]any{"x402Version": 2, "paymentPayload": payload, "paymentRequirements": reqs})
	_, s2 := do("POST", "/x402/v2/settle", nil, map[string]any{"x402Version": 2, "paymentPayload": payload, "paymentRequirements": reqs})
	if s1["success"] != true || s1["network"] != "upi:in" || s1["transaction"] == "" || s2["transaction"] != s1["transaction"] {
		t.Fatalf("settle once, the same answer again: %v / %v", s1, s2)
	}
	if _, v := do("POST", "/x402/v2/verify", nil, map[string]any{"x402Version": 2, "paymentPayload": payload, "paymentRequirements": reqs}); v["isValid"] != false {
		t.Fatalf("a spent token still verifies: %v", v)
	}
	if _, sup := do("GET", "/x402/v2/supported", nil, nil); !strings.Contains(func() string { b, _ := json.Marshal(sup); return string(b) }(), `"network":"upi:in"`) {
		t.Fatalf("supported: %v", sup)
	}

	// 3. ACP: an agent platform checks out from the catalogue and pays with a one-time token.
	_, prod := do("POST", "/gw/v1/products", shopKey, map[string]any{"name": "Chai leaves 250g", "price": "100.00", "gstRate": 5})
	pid, _ := prod["id"].(string)
	if pid == "" {
		t.Fatalf("product: %v", prod)
	}
	code, cs := do("POST", "/gw/v1/acp/checkout_sessions", map[string]string{"Authorization": "Bearer shop-key", "Idempotency-Key": "acp-1", "API-Version": "2025-09-29"},
		map[string]any{"items": []map[string]any{{"id": pid, "quantity": 1}}})
	if code != 201 || cs["status"] != "ready_for_payment" {
		t.Fatalf("create: %d %v", code, cs)
	}
	sid := cs["id"].(string)
	if _, again := do("POST", "/gw/v1/acp/checkout_sessions", map[string]string{"Authorization": "Bearer shop-key", "Idempotency-Key": "acp-1"},
		map[string]any{"items": []map[string]any{{"id": pid, "quantity": 1}}}); again["id"] != sid {
		t.Fatal("the same Idempotency-Key made a second session")
	}
	var total float64
	for _, x := range cs["totals"].([]any) {
		if x.(map[string]any)["type"] == "total" {
			total = x.(map[string]any)["amount"].(float64)
		}
	}
	if total != 10500 {
		t.Fatalf("₹100 with 5%% GST is 10500 paise: %v", cs["totals"])
	}
	_, tok := signed("POST", "/agent/v1/tokens", map[string]any{"payee": "bob@beta", "amount": "105.00"})
	if code, done := do("POST", "/gw/v1/acp/checkout_sessions/"+sid+"/complete", shopKey, map[string]any{"payment_data": map[string]any{"token": "apt_wrong", "provider": "agentgrid"}}); code != 402 || done["type"] != "processing_error" {
		t.Fatalf("a bad token completed the session: %d %v", code, done)
	}
	code, done := do("POST", "/gw/v1/acp/checkout_sessions/"+sid+"/complete", shopKey, map[string]any{"payment_data": map[string]any{"token": tok["token"], "provider": "agentgrid"}})
	if code != 200 || done["status"] != "completed" || done["order"] == nil {
		t.Fatalf("complete: %d %v", code, done)
	}
	oid := done["order"].(map[string]any)["id"].(string)
	if _, o := do("GET", "/gw/v1/orders/"+oid, shopKey, nil); o["status"] != "PAID" || o["paidByAgent"] != id {
		t.Fatalf("the shop's order: %v", o)
	}
	if code, _ := do("POST", "/gw/v1/acp/checkout_sessions/"+sid+"/cancel", shopKey, nil); code != 405 {
		t.Fatalf("a completed session was canceled: %d", code)
	}

	if _, _, bob := w.balances(); bob != bob0+4_000+50+10_500 {
		t.Fatalf("Bob should have ₹40 + ₹0.50 + ₹105 more: %d -> %d", bob0, bob)
	}
}
