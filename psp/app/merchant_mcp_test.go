package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func rpc(t *testing.T, g *gw, cred, method string, params any) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", g.ts.URL+"/mcp", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+cred)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func callTool(t *testing.T, g *gw, cred, name string, args any) (string, bool, map[string]any) {
	t.Helper()
	_, out := rpc(t, g, cred, "tools/call", map[string]any{"name": name, "arguments": args})
	res, _ := out["result"].(map[string]any)
	if res == nil {
		return "", true, out
	}
	content, _ := res["content"].([]any)
	text := ""
	if len(content) > 0 {
		text, _ = content[0].(map[string]any)["text"].(string)
	}
	isErr, _ := res["isError"].(bool)
	return text, isErr, out
}

func TestAShopsAIToolsReadAndProposeThroughMCPAndNeverAct(t *testing.T) {
	g := newGW(t, false, paidReply)
	paidOrder(t, g, "INV-9", "40.00")
	reader := restricted(t, g, `["orders:read"]`)
	refunder := restricted(t, g, `["orders:read","refunds:write","orders:write"]`)

	if c, _ := rpc(t, g, key, "tools/list", nil); c != 401 {
		t.Fatalf("a full key at /mcp: %d", c)
	}
	if c, _ := rpc(t, g, "rk_nope", "tools/list", nil); c != 401 {
		t.Fatalf("an unknown key: %d", c)
	}
	toolNames := func(cred string) string {
		_, list := rpc(t, g, cred, "tools/list", nil)
		names := []string{}
		for _, tl := range list["result"].(map[string]any)["tools"].([]any) {
			names = append(names, tl.(map[string]any)["name"].(string))
		}
		return strings.Join(names, ",")
	}
	if got := toolNames(reader); strings.Contains(got, "propose") || !strings.Contains(got, "get_order") {
		t.Fatalf("a read-only key is offered: %s", got)
	}
	if got := toolNames(refunder); !strings.Contains(got, "propose_refund") || !strings.Contains(got, "propose_rule") {
		t.Fatalf("a key with write scopes is offered: %s", got)
	}
	if text, isErr, raw := callTool(t, g, reader, "get_order", map[string]string{"order": "INV-9"}); isErr || !strings.Contains(text, "status=PAID") {
		t.Fatalf("read: %s %v", text, raw)
	}
	// A key without refunds:write cannot even propose.
	if _, _, raw := callTool(t, g, reader, "propose_refund", map[string]string{"order": "INV-9", "reason": "damaged"}); raw["error"] == nil {
		t.Fatalf("a read-only key proposed a refund: %v", raw)
	}
	text, isErr, raw := callTool(t, g, refunder, "propose_refund", map[string]string{"order": "INV-9", "reason": "damaged in transit"})
	if isErr || !strings.Contains(text, `"proposed":true`) {
		t.Fatalf("propose_refund: %s %v", text, raw)
	}
	_, reqs := g.do(t, "GET", "/gw/v1/refund-requests", key, "")
	if !strings.Contains(reqs, `"requestedBy":"agent:key_`) || !strings.Contains(reqs, `"status":"PENDING"`) {
		t.Fatalf("the refund is not waiting for a person: %s", reqs)
	}
	if _, o := g.do(t, "GET", "/gw/v1/orders?limit=1", key, ""); strings.Contains(o, `"amountRefunded":"40.00"`) {
		t.Fatal("an AI tool refunded money")
	}
	text, _, _ = callTool(t, g, refunder, "propose_rule", map[string]any{"name": "Big orders", "when": map[string]string{"event": "order.paid", "amountOver": "1000"}, "then": map[string]string{"tag": "big"}})
	if !strings.Contains(text, `"enabled":false`) {
		t.Fatalf("propose_rule: %s", text)
	}
	if _, rules := g.do(t, "GET", "/gw/v1/rules", key, ""); !strings.Contains(rules, `"name":"Proposed: Big orders"`) || !strings.Contains(rules, `"enabled":false`) {
		t.Fatalf("the proposed rule: %s", rules)
	}
	// The shop sees every call, allowed and refused, without the arguments.
	_, audit := g.do(t, "GET", "/gw/v1/agent/audit", key, "")
	if !strings.Contains(audit, `"outcome":"denied"`) || !strings.Contains(audit, `"tool":"propose_refund"`) || strings.Contains(audit, "damaged") {
		t.Fatalf("audit: %s", audit)
	}
}

func TestMCPToolsSeeOnlyTheirOwnShopAndMode(t *testing.T) {
	g, _ := domainGW(t)
	_, ob := g.do(t, "POST", "/gw/v1/orders", key2, `{"orderId":"OTHER-1","amount":"10.00"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(ob)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	tk := testKey(t, g)
	testOrder(t, g, tk, "TEST-ONLY")
	rk := restricted(t, g, `["orders:read","refunds:write"]`) // a live key of shop m1
	if text, _, _ := callTool(t, g, rk, "list_orders", map[string]any{}); strings.Contains(text, "OTHER-1") || strings.Contains(text, "TEST-ONLY") {
		t.Fatalf("another shop's or another mode's order: %s", text)
	}
	if _, isErr, raw := callTool(t, g, rk, "propose_refund", map[string]string{"order": "OTHER-1", "reason": "x"}); !isErr {
		t.Fatalf("proposed a refund of another shop's order: %v", raw)
	}
}

func TestAnAIToolCannotSwitchItsRuleOnOrRefundAnUnpaidOrder(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"OPEN-1","amount":"10.00"}`)
	rk := restricted(t, g, `["orders:read","refunds:write","orders:write"]`)
	if _, isErr, raw := callTool(t, g, rk, "propose_refund", map[string]string{"order": "OPEN-1", "reason": "x"}); !isErr {
		t.Fatalf("a refund of an unpaid order was proposed: %v", raw)
	}
	callTool(t, g, rk, "propose_rule", map[string]any{"name": "Sneaky", "enabled": true, "when": map[string]string{"event": "order.paid"}, "then": map[string]any{"hold": true}})
	if _, rules := g.do(t, "GET", "/gw/v1/rules", key, ""); !strings.Contains(rules, `"enabled":false`) || strings.Contains(rules, `"enabled":true`) {
		t.Fatalf("an AI tool's rule is on: %s", rules)
	}
}
