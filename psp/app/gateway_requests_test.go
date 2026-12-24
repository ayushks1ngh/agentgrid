package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

func requestLog(t *testing.T, g *gw, auth, query string) []app.RequestEntry {
	t.Helper()
	c, b := g.do(t, "GET", "/gw/v1/requests"+query, auth, "")
	if c != 200 {
		t.Fatalf("request log: %d %s", c, b)
	}
	var v struct{ Requests []app.RequestEntry }
	if err := json.Unmarshal([]byte(b), &v); err != nil {
		t.Fatal(err)
	}
	return v.Requests
}

func TestTheRequestLogNotesKeyedCallsWithoutBodies(t *testing.T) {
	g := newGW(t, false, paidReply)
	req, _ := http.NewRequest("POST", g.ts.URL+"/gw/v1/orders", strings.NewReader(`{"orderId":"Q1","amount":"10.00"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	rid := resp.Header.Get("Request-Id")
	if !strings.HasPrefix(rid, "req_") {
		t.Fatalf("no Request-Id: %q", rid)
	}
	g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"Q1","amount":"11.00"}`) // a conflict
	_, b := g.do(t, "GET", "/gw/v1/orders?limit=1", key, "")
	id := orderID(b)
	g.do(t, "POST", "/gw/v1/orders/"+id+"/refunds", key, `{"refundId":"r1","pin":"98765"}`)
	g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")    // public: not noted
	g.do(t, "GET", "/gw/v1/orders", "gk_live_nobody", "") // an unknown key: no shop to note it for

	got := requestLog(t, g, key, "")
	if len(got) != 4 {
		t.Fatalf("want 4 entries, got %d: %+v", len(got), got)
	}
	first := got[3]
	if first.ID != rid || first.KeyID != "configured" || first.Mode != "live" || first.Route != "POST /gw/v1/orders" || first.Status != 200 || first.Version == "" {
		t.Fatalf("first entry: %+v", first)
	}
	if c := got[2]; c.Status != 409 || c.Code != "ORDER_AMOUNT_MISMATCH" || c.Error == "" {
		t.Fatalf("the conflict: %+v", c)
	}
	if r := got[0]; r.Route != "POST /gw/v1/orders/{id}/refunds" || r.Path != "/gw/v1/orders/"+id+"/refunds" {
		t.Fatalf("the refund: %+v", r)
	}
	_, raw := g.do(t, "GET", "/gw/v1/requests", key, "")
	if strings.Contains(raw, "98765") || strings.Contains(raw, "Q1") {
		t.Fatalf("a body reached the log: %s", raw)
	}
	if e := requestLog(t, g, key, "?status=4xx"); len(e) != 2 || e[0].Status != 409 || e[1].Status != 409 { // the conflict, and refunding an unpaid order
		t.Fatalf("status class filter: %+v", e)
	}
	if e := requestLog(t, g, key, "?status=200&limit=1"); len(e) != 1 || e[0].Route != "GET /gw/v1/orders" {
		t.Fatalf("exact status filter with limit: %+v", e)
	}
}

func TestTheRequestLogKeepsModesApartAndRestrictedKeysOut(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	testOrder(t, g, tk, "T1")
	rk := restricted(t, g, `["orders:read"]`)
	g.do(t, "POST", "/gw/v1/orders", rk, `{"orderId":"R1","amount":"1.00"}`) // refused: no orders:write
	if c, b := g.do(t, "GET", "/gw/v1/requests", rk, ""); c != 403 || !strings.Contains(b, "SCOPE_MISSING") {
		t.Fatalf("a restricted key read the log: %d %s", c, b)
	}
	live := requestLog(t, g, key, "")
	for _, e := range live {
		if e.Mode != "live" || strings.Contains(e.Path, "T1") {
			t.Fatalf("a test call in the live log: %+v", e)
		}
	}
	var refused *app.RequestEntry
	for i, e := range live {
		if e.Code == "SCOPE_MISSING" && e.Route == "POST /gw/v1/orders" {
			refused = &live[i]
		}
	}
	if refused == nil || !strings.HasPrefix(refused.KeyID, "key_") || refused.Status != 403 {
		t.Fatalf("the restricted key's refused call is not noted with its key: %+v", live)
	}
	if e := requestLog(t, g, key, "?key="+refused.KeyID); len(e) != 1 {
		t.Fatalf("key filter: %+v", e)
	}
	test := requestLog(t, g, tk, "")
	if len(test) != 1 || test[0].Mode != "test" || test[0].Route != "POST /gw/v1/orders" || !strings.HasPrefix(test[0].KeyID, "key_") {
		t.Fatalf("the test log: %+v", test)
	}
}

func TestTheRequestLogKeepsTheLatest500(t *testing.T) {
	g := newGW(t, false, paidReply)
	for i := 0; i < 505; i++ {
		g.do(t, "GET", fmt.Sprintf("/gw/v1/orders/order_%d", i), key, "")
	}
	got := requestLog(t, g, key, "?limit=500")
	if len(got) != 500 || got[0].Path != "/gw/v1/orders/order_504" || got[499].Path != "/gw/v1/orders/order_5" {
		t.Fatalf("kept %d, newest %s, oldest %s", len(got), got[0].Path, got[len(got)-1].Path)
	}
}
