package e2e

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

// An MCP client spends from its reserve with the access token shown at registration (ADR-091),
// and a stopped agent's token stops working at once.
func TestAnMCPClientPaysWithinItsReserve(t *testing.T) {
	sw, w := liteNet(t)
	psp := app.New(app.Config{ID: "psp-alpha", Cell: uint(cell), Timeout: 2 * time.Second}, sw, nil)
	srv := httptest.NewServer(psp.Handler())
	t.Cleanup(srv.Close)
	post := func(path, bearer string, body any) (int, []byte) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", srv.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		return r.StatusCode, buf.Bytes()
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	_, raw := post("/api/agents", "", map[string]any{"payer": "alice@alpha", "name": "Claude", "publicKey": base64.RawURLEncoding.EncodeToString(pub),
		"amount": "100.00", "perPayment": "40.00", "days": 1, "pin": pin})
	var agent struct{ ID, AccessToken string }
	_ = json.Unmarshal(raw, &agent)
	if !strings.HasPrefix(agent.AccessToken, "aat_") {
		t.Fatalf("no access token: %s", raw)
	}
	lr, _ := http.Get(srv.URL + "/api/agents?payer=alice@alpha")
	var list bytes.Buffer
	_, _ = list.ReadFrom(lr.Body)
	lr.Body.Close()
	if !strings.Contains(list.String(), agent.ID) || strings.Contains(list.String(), agent.AccessToken) || strings.Contains(list.String(), "tokenHash") {
		t.Fatalf("the list shows the agent but never its token: %s", list.String())
	}
	rpc := func(bearer, method string, params any) (int, map[string]any) {
		t.Helper()
		code, b := post("/agent/mcp", bearer, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return code, out
	}
	if code, _ := rpc("aat_wrong", "tools/list", nil); code != 401 {
		t.Fatalf("a wrong token: %d", code)
	}
	_, listed := rpc(agent.AccessToken, "tools/list", nil)
	names := []string{}
	for _, tl := range listed["result"].(map[string]any)["tools"].([]any) {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "approval_status,make_payment_token,pay,pay_api_call,pay_cart_mandate,pay_order,reserve_status,x402_payment_signature" {
		t.Fatalf("tools: %v", names)
	}
	call := func(tool string, args any) string {
		t.Helper()
		_, out := rpc(agent.AccessToken, "tools/call", map[string]any{"name": tool, "arguments": args})
		res := out["result"].(map[string]any)
		return res["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	if got := call("pay", map[string]string{"to": "bob@beta", "amount": "40.00", "idempotencyKey": "mcp-1"}); !strings.Contains(got, `"state":"SUCCESS"`) {
		t.Fatalf("pay: %s", got)
	}
	if got := call("pay", map[string]string{"to": "bob@beta", "amount": "60.00", "idempotencyKey": "mcp-2"}); !strings.Contains(got, "NEEDS_APPROVAL") {
		t.Fatalf("over the cap asks the payer: %s", got)
	}
	if got := call("reserve_status", map[string]any{}); !strings.Contains(got, `"remaining":6000`) {
		t.Fatalf("status: %s", got)
	}
	if _, _, bob := w.balances(); bob != 5_000+4_000 {
		t.Fatalf("Bob: %d", bob)
	}
	post("/api/agents/revoke", "", map[string]string{"payer": "alice@alpha", "id": agent.ID})
	if code, _ := rpc(agent.AccessToken, "tools/list", nil); code != 401 {
		t.Fatalf("a stopped agent's token: %d", code)
	}
}
