package app_test

import (
	"context"
	"strings"
	"testing"
	"time"
)

func makeRule(t *testing.T, g *gw, body string) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/rules", key, body)
	if c != 200 {
		t.Fatalf("rule: %d %s", c, b)
	}
	return decl(t, b)["id"].(string)
}

func paidBy(t *testing.T, g *gw, ref, amount, payer string) string {
	t.Helper()
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"`+ref+`","amount":"`+amount+`"}`)
	id := orderID(b)
	if _, p := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"`+payer+`","pin":"1234"}`); !strings.Contains(p, `"status":"PAID"`) {
		t.Fatalf("pay %s: %s", ref, p)
	}
	return id
}

func TestARuleTagsHoldsNotifiesAndProposesARefund(t *testing.T) {
	g := newGW(t, false, paidReply)
	rid := makeRule(t, g, `{"name":"Big orders","enabled":true,"when":{"event":"order.paid","amountOver":"100"},"then":{"tag":"big","hold":true,"notify":true,"proposeRefund":true}}`)
	small := paidBy(t, g, "S1", "50.00", "alice@alpha")
	big := paidBy(t, g, "B1", "150.00", "alice@alpha")
	if _, b := g.do(t, "GET", "/gw/v1/orders/"+small, key, ""); !strings.Contains(b, `"tags":[]`) || !strings.Contains(b, `"hold":false`) {
		t.Fatalf("a small order was touched: %s", b)
	}
	_, b := g.do(t, "GET", "/gw/v1/orders/"+big, key, "")
	if !strings.Contains(b, `"tags":["big"]`) || !strings.Contains(b, `"hold":true`) || !strings.Contains(b, `"holdBy":"rule:`+rid+`"`) {
		t.Fatalf("the big order: %s", b)
	}
	g.a.GatewayTick(context.Background())
	g.a.GatewayTick(context.Background()) // webhooks for one order go in order: paid, then rule.matched
	var hook string
	for _, h := range g.hook.got {
		if strings.Contains(h.body, `"event":"rule.matched"`) {
			hook = h.body
		}
	}
	if !strings.Contains(hook, `"rules":["`+rid+`"]`) || !strings.Contains(hook, big) || !strings.Contains(hook, `"hold":true`) {
		t.Fatalf("the rule.matched webhook: %q", hook)
	}
	_, reqs := g.do(t, "GET", "/gw/v1/refund-requests", key, "")
	if !strings.Contains(reqs, `"requestedBy":"rule:`+rid+`"`) || !strings.Contains(reqs, big) || strings.Contains(reqs, small) || !strings.Contains(reqs, `"status":"PENDING"`) {
		t.Fatalf("the proposed refund: %s", reqs)
	}
	if strings.Contains(reqs, `"PROCESSED"`) || strings.Contains(b, `"refunds":[{`) {
		t.Fatal("a rule moved money by itself")
	}
	// The same event does not fire again on a later sync.
	g.a.GatewayTick(context.Background())
	if _, reqs2 := g.do(t, "GET", "/gw/v1/refund-requests", key, ""); strings.Count(reqs2, `"requestedBy":"rule:`) != 1 {
		t.Fatalf("the rule fired twice: %s", reqs2)
	}
	if _, b := g.do(t, "POST", "/gw/v1/orders/"+big+"/release", key, ""); !strings.Contains(b, `"hold":false`) || !strings.Contains(b, `"tags":["big"]`) {
		t.Fatalf("release: %s", b)
	}
}

func TestAHoldStopsPayingSellersUntilReleased(t *testing.T) {
	g := newGW(t, false, paidReply)
	makeRule(t, g, `{"name":"Hold all","enabled":true,"when":{"event":"order.paid"},"then":{"hold":true}}`)
	s := seller(t, g, "Asha Crafts", "asha@beta")
	_, body := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"M1","amount":"100.00","splits":[{"seller":"`+s+`","amount":"60.00"}]}`)
	id := orderID(body)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	if _, l := g.do(t, "GET", "/gw/v1/splits", key, ""); !strings.Contains(l, `"state":"HELD"`) {
		t.Fatalf("a held split: %s", l)
	}
	before := len(g.sw.seen)
	if _, r := g.do(t, "POST", "/gw/v1/splits/payout", key, `{"pin":"1234"}`); strings.Contains(r, "PAID") || len(g.sw.seen) != before {
		t.Fatalf("a held order's seller was paid: %s", r)
	}
	g.do(t, "POST", "/gw/v1/orders/"+id+"/release", key, "")
	if _, r := g.do(t, "POST", "/gw/v1/splits/payout", key, `{"pin":"1234"}`); !strings.Contains(r, `"state":"PAID"`) {
		t.Fatalf("after release: %s", r)
	}
}

func TestRulesMatchOnPayerRepeatAndMetadataAndCanBeTurnedOff(t *testing.T) {
	g, _ := newKeyed(t)
	makeRule(t, g, `{"name":"Alpha payers","enabled":true,"when":{"event":"order.paid","payerLike":"*@ALPHA"},"then":{"tag":"alpha"}}`)
	makeRule(t, g, `{"name":"Regulars","enabled":true,"when":{"event":"order.paid","repeat":{"count":2,"window":"1h"}},"then":{"tag":"regular"}}`)
	makeRule(t, g, `{"name":"Gifts","enabled":true,"when":{"event":"order.paid","metaKey":"kind","metaValue":"gift"},"then":{"tag":"gift"}}`)
	off := makeRule(t, g, `{"name":"Off","enabled":false,"when":{"event":"order.paid"},"then":{"tag":"never"}}`)
	first := paidBy(t, g, "R1", "10.00", "alice@alpha")
	g.advance(10 * time.Minute)
	second := paidBy(t, g, "R2", "10.00", "alice@alpha")
	_, gb := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"G1","amount":"10.00","metadata":{"kind":"gift"}}`)
	gift := orderID(gb)
	g.do(t, "POST", "/gw/v1/public/orders/"+gift+"/pay", "", `{"from":"bob@beta","pin":"1234"}`)
	tags := func(id string) string {
		_, b := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
		return b[strings.Index(b, `"tags":`):]
	}
	if s := tags(first); !strings.HasPrefix(s, `"tags":["alpha"]`) {
		t.Errorf("first: %s", s[:40])
	}
	if s := tags(second); !strings.HasPrefix(s, `"tags":["alpha","regular"]`) {
		t.Errorf("second (a repeat within the hour): %s", s[:40])
	}
	if s := tags(gift); !strings.HasPrefix(s, `"tags":["gift"]`) {
		t.Errorf("gift: %s", s[:40])
	}
	if _, all := g.do(t, "GET", "/gw/v1/orders", key, ""); strings.Contains(all, "never") {
		t.Fatal("a rule that is off fired")
	}
	// Rules survive a restart; a deleted one is gone.
	g.do(t, "POST", "/gw/v1/rules/"+off+"/delete", key, "")
	g.start(t)
	_, list := g.do(t, "GET", "/gw/v1/rules", key, "")
	if strings.Count(list, `"id":"rule_`) != 3 || strings.Contains(list, off) {
		t.Fatalf("rules after a restart: %s", list)
	}
}

func TestABacktestCountsWhatARuleWouldHaveDoneAndChangesNothing(t *testing.T) {
	g := newGW(t, false, paidReply)
	paidBy(t, g, "A", "50.00", "alice@alpha")
	paidBy(t, g, "B", "150.00", "alice@alpha")
	paidBy(t, g, "C", "250.00", "bob@beta")
	_, open := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"D","amount":"900.00"}`) // never paid
	c, b := g.do(t, "POST", "/gw/v1/rules/backtest", key, `{"name":"x","when":{"event":"order.paid","amountOver":"100"},"then":{"tag":"big","hold":true}}`)
	rep := decl(t, b)
	acts, _ := rep["actions"].(map[string]any)
	if c != 200 || rep["considered"] != float64(3) || rep["matched"] != float64(2) || acts["hold"] != float64(2) || strings.Contains(b, orderID(open)) {
		t.Fatalf("backtest: %d %s", c, b)
	}
	if _, all := g.do(t, "GET", "/gw/v1/orders", key, ""); strings.Contains(all, `"big"`) || strings.Contains(all, `"hold":true`) {
		t.Fatalf("a backtest changed orders: %s", all)
	}
	if _, l := g.do(t, "GET", "/gw/v1/rules", key, ""); strings.Contains(l, "rule_") {
		t.Fatalf("a backtest saved a rule: %s", l)
	}
}

func TestRulesAreCheckedAndOnlyPeopleWhoMaySetThemCan(t *testing.T) {
	g := newGW(t, false, paidReply)
	for _, bad := range []string{
		`{"name":"","when":{"event":"order.paid"},"then":{"tag":"x"}}`,
		`{"name":"n","when":{"event":"order.created"},"then":{"tag":"x"}}`,
		`{"name":"n","when":{"event":"order.paid"},"then":{}}`,
		`{"name":"n","when":{"event":"order.paid"},"then":{"tag":"Not OK"}}`,
		`{"name":"n","when":{"event":"order.failed"},"then":{"proposeRefund":true}}`,
		`{"name":"n","when":{"event":"order.paid","amountOver":"1e5"},"then":{"tag":"x"}}`,
		`{"name":"n","when":{"event":"order.paid","payerLike":"[a-"},"then":{"tag":"x"}}`,
		`{"name":"n","when":{"event":"order.paid","metaKey":"k"},"then":{"tag":"x"}}`,
		`{"name":"n","when":{"event":"order.paid","repeat":{"count":1,"window":"1h"}},"then":{"tag":"x"}}`,
		`{"name":"n","when":{"event":"order.paid","repeat":{"count":3,"window":"10s"}},"then":{"tag":"x"}}`,
	} {
		if c, b := g.do(t, "POST", "/gw/v1/rules", key, bad); c != 400 {
			t.Errorf("accepted %s: %d %s", bad, c, b)
		}
	}
	for i := 0; i < 20; i++ {
		makeRule(t, g, `{"name":"r","enabled":true,"when":{"event":"order.paid"},"then":{"tag":"x"}}`)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/rules", key, `{"name":"r21","when":{"event":"order.paid"},"then":{"tag":"x"}}`); c != 400 {
		t.Fatalf("a 21st rule: %d", c)
	}
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	fin := member(t, g, owner, "fin@shop.example", "finance")
	if c, _, _ := fin.do(t, "POST", "/gw/v1/rules", fin.csrf, `{"name":"n","when":{"event":"order.paid"},"then":{"tag":"x"}}`); c != 403 {
		t.Fatalf("finance made a rule: %d", c)
	}
	if c, _, _ := fin.do(t, "POST", "/gw/v1/rules/backtest", fin.csrf, `{"name":"n","when":{"event":"order.paid"},"then":{"tag":"x"}}`); c != 200 {
		t.Fatalf("finance cannot backtest: %d", c)
	}
	rk := restricted(t, g, `["orders:read","orders:write"]`)
	if c, b := g.do(t, "POST", "/gw/v1/rules", rk, `{"name":"n","when":{"event":"order.paid"},"then":{"tag":"x"}}`); c != 403 || !strings.Contains(b, "SCOPE_MISSING") {
		t.Fatalf("a restricted key made a rule: %d %s", c, b)
	}
}

func TestARepeatCountsOnlyThisShopsOrdersAndAnUpdateTakesEffect(t *testing.T) {
	g, _ := domainGW(t) // two shops
	rid := makeRule(t, g, `{"name":"Regulars","enabled":true,"when":{"event":"order.paid","repeat":{"count":2,"window":"1h"}},"then":{"tag":"regular"}}`)
	_, ob := g.do(t, "POST", "/gw/v1/orders", key2, `{"orderId":"O1","amount":"10.00"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(ob)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`) // at the other shop
	mine := paidBy(t, g, "M1", "10.00", "alice@alpha")
	if _, b := g.do(t, "GET", "/gw/v1/orders/"+mine, key, ""); strings.Contains(b, "regular") {
		t.Fatalf("another shop's order counted: %s", b)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/rules/rule_nope", key, `{"name":"n","when":{"event":"order.paid"},"then":{"tag":"x"}}`); c != 404 {
		t.Fatalf("updating no rule: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/rules/"+rid, key2, `{"name":"n","when":{"event":"order.paid"},"then":{"tag":"x"}}`); c != 404 {
		t.Fatalf("another shop changed my rule: %d", c)
	}
	if c, b := g.do(t, "POST", "/gw/v1/rules/"+rid, key, `{"name":"Everyone","enabled":true,"when":{"event":"order.paid"},"then":{"tag":"all"}}`); c != 200 || !strings.Contains(b, `"id":"`+rid+`"`) {
		t.Fatalf("update: %d %s", c, b)
	}
	next := paidBy(t, g, "M2", "10.00", "bob@beta")
	if _, b := g.do(t, "GET", "/gw/v1/orders/"+next, key, ""); !strings.Contains(b, `"tags":["all"]`) {
		t.Fatalf("the updated rule did not apply: %s", b)
	}
}
