package app_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

func restricted(t *testing.T, g *gw, scopes string) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/keys/restricted", key, `{"name":"warehouse","scopes":`+scopes+`}`)
	k := regexp.MustCompile(`"key":"(rk_[A-Za-z0-9_-]+)"`).FindStringSubmatch(b)
	if c != 200 || k == nil {
		t.Fatalf("restricted key: %d %s", c, b)
	}
	return k[1]
}

func TestARestrictedKeyDoesOnlyWhatItsScopesAllow(t *testing.T) {
	g := newGW(t, false, paidReply)
	rk := restricted(t, g, `["orders:read","orders:write"]`)
	_, b := g.do(t, "POST", "/gw/v1/orders", rk, `{"orderId":"R1","amount":"10.00"}`)
	id := orderID(b)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	for name, c := range map[string]struct {
		method, path, body string
		want               int
	}{
		"reads orders":           {"GET", "/gw/v1/orders", "", 200},
		"refund needs its scope": {"POST", "/gw/v1/orders/" + id + "/refunds", `{"refundId":"x","pin":"1234"}`, 403},
		"no key management":      {"POST", "/gw/v1/keys/rotate", `{"graceHours":1}`, 403},
		"no new restricted keys": {"POST", "/gw/v1/keys/restricted", `{"name":"x","scopes":["refunds:write"]}`, 403},
		"no key list":            {"GET", "/gw/v1/keys", "", 403},
		"no settings":            {"POST", "/gw/v1/settings", `{"refundApprovalOver":""}`, 403},
		"no customers":           {"POST", "/gw/v1/customers", `{"name":"x"}`, 403},
	} {
		code, body := g.do(t, c.method, c.path, rk, c.body)
		if code != c.want {
			t.Errorf("%s: %d, want %d (%s)", name, code, c.want, body)
		}
		if c.want == 403 && !strings.Contains(body, "SCOPE_MISSING") {
			t.Errorf("%s: unclear refusal %s", name, body)
		}
	}
	// Revoked, it stops at once; the full key is not touched.
	_, keys := g.do(t, "GET", "/gw/v1/keys", key, "")
	kid := regexp.MustCompile(`"id":"(key_[0-9a-f]+)","source":"issued"[^}]*"name":"warehouse"`).FindStringSubmatch(keys)
	if kid == nil {
		t.Fatalf("keys: %s", keys)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/keys/"+kid[1]+"/revoke", key, ""); c != 200 {
		t.Fatalf("revoke: %d", c)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders", rk, ""); c != 401 {
		t.Fatalf("a revoked key worked: %d", c)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders", key, ""); c != 200 {
		t.Fatalf("the full key stopped: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/keys/restricted", key, `{"name":"x","scopes":["god:mode"]}`); c != 400 {
		t.Fatalf("an unknown scope: %d", c)
	}
}

func TestEveryRouteHasAScopeDecision(t *testing.T) {
	// Every shop route either maps to a scope or is deliberately closed to restricted keys.
	closed := map[string]bool{"POST /gw/v1/keys/rotate": true, "POST /gw/v1/keys/test": true, "POST /gw/v1/keys/restricted": true, "POST /gw/v1/keys/{id}/revoke": true,
		"POST /gw/v1/settings": true, "POST /gw/v1/billing": true, "GET /gw/v1/settings": true, "GET /gw/v1/refund-requests": true, "GET /gw/v1/keys": true, "GET /gw/v1/requests": true, "GET /gw/v1/brand": true, "POST /gw/v1/brand": true, "GET /gw/v1/domain": true, "POST /gw/v1/domain": true, "POST /gw/v1/domain/verify": true, "POST /gw/v1/domain/remove": true, "GET /gw/v1/rules": true, "POST /gw/v1/rules": true, "POST /gw/v1/rules/{id}": true, "POST /gw/v1/rules/{id}/delete": true, "POST /gw/v1/rules/backtest": true, "POST /gw/v1/orders/{id}/release": true, "GET /gw/v1/apps": true, "POST /gw/v1/apps": true, "POST /gw/v1/apps/{id}/uninstall": true, "POST /gw/v1/assistant": true, "POST /gw/v1/followups/dismiss": true, "GET /gw/v1/followups": true, "GET /gw/v1/rules/suggestions": true, "GET /gw/v1/agent/audit": true, "POST /gw/v1/refund-requests/{id}/approve": true, "POST /gw/v1/refund-requests/{id}/reject": true,
		"POST /gw/v1/bills/{id}/pay": true, "POST /gw/v1/bills/{id}/decline": true, "GET /gw/v1/agent/audit.csv": true, "GET /gw/v1/activation": true, "POST /gw/v1/activation": true, "POST /gw/v1/vendors": true, "POST /gw/v1/bills/recurring": true, "POST /gw/v1/bills/recurring/{id}/stop": true, "GET /gw/v1/balance": true, "POST /gw/v1/balance": true}
	for _, r := range shopRoutes(t) {
		if closed[r] {
			if app.ScopeFor(r) != "" {
				t.Errorf("%s should be closed to restricted keys", r)
			}
		} else if app.ScopeFor(r) == "" {
			t.Errorf("%s has no scope: add it to scopeFor or to the closed list", r)
		}
	}
}

func TestVersionsAndTheCatalogue(t *testing.T) {
	g := newGW(t, false, paidReply)
	req, _ := http.NewRequest("GET", g.ts.URL+"/gw/v1/orders", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.Header.Get("OpenUPI-Version") != app.LatestAPIVersion() {
		t.Fatalf("version header: %q", resp.Header.Get("OpenUPI-Version"))
	}
	req.Header.Set("OpenUPI-Version", "1999-01-01")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("an unknown version: %d", resp.StatusCode)
	}
	_, cat := g.do(t, "GET", "/gw/v1/events", "", "")
	for _, ev := range []string{"order.paid", "order.failed", "order.expired", "order.cancelled", "order.reversed", "refund.processed", "refund.failed", "ping"} {
		if !strings.Contains(cat, `"name":"`+ev+`"`) {
			t.Errorf("catalogue misses %s", ev)
		}
	}
}
