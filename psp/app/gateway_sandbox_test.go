package app_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T, g *gw) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/keys/test", key, "")
	k := regexp.MustCompile(`"key":"(gk_test_[A-Za-z0-9_-]+)"`).FindStringSubmatch(b)
	if c != 200 || k == nil {
		t.Fatalf("test key: %d %s", c, b)
	}
	return k[1]
}

func testOrder(t *testing.T, g *gw, tk, ref string) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/orders", tk, `{"orderId":"`+ref+`","amount":"20.00"}`)
	if c != 200 || !strings.Contains(b, `"test":true`) {
		t.Fatalf("test order: %d %s", c, b)
	}
	return orderID(b)
}

func orderStatus(t *testing.T, g *gw, id string) string {
	t.Helper()
	_, b := g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")
	return regexp.MustCompile(`"status":"([A-Z]+)"`).FindStringSubmatch(b)[1]
}

func TestATestOrderNeverReachesTheRealSwitch(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	id := testOrder(t, g, tk, "T1")
	if c, b := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"success@sandbox","pin":"1234"}`); c != 200 || !strings.Contains(b, `"status":"PAID"`) || !strings.Contains(b, `"test":true`) {
		t.Fatalf("pay: %d %s", c, b)
	}
	if len(g.sw.seen) != 0 {
		t.Fatalf("a test payment reached the real switch %d times", len(g.sw.seen))
	}
	if c, b := g.do(t, "POST", "/gw/v1/orders/"+id+"/refunds", tk, `{"refundId":"tr1","pin":"1234"}`); c != 200 || len(g.sw.seen) != 0 {
		t.Fatalf("test refund: %d %s (real switch calls %d)", c, b, len(g.sw.seen))
	}
}

func TestTestAndLiveNeverSeeEachOther(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	tid := testOrder(t, g, tk, "SAME")
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"SAME","amount":"99.00"}`) // the same shop id in live mode is a different order
	lid := orderID(b)
	if tid == lid || strings.Contains(b, `"test":true`) {
		t.Fatalf("live and test shared an order: %s %s", tid, lid)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders/"+tid, key, ""); c != 404 {
		t.Fatalf("the live key read a test order: %d", c)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders/"+lid, tk, ""); c != 404 {
		t.Fatalf("the test key read a live order: %d", c)
	}
	if _, l := g.do(t, "GET", "/gw/v1/orders", key, ""); strings.Contains(l, tid) {
		t.Fatal("the live list shows a test order")
	}
	if _, l := g.do(t, "GET", "/gw/v1/orders", tk, ""); strings.Contains(l, lid) || !strings.Contains(l, tid) {
		t.Fatalf("the test list: %s", l)
	}
	// Rotating the live key does not end the test key.
	rotate(t, g, key, `{"graceHours":0}`)
	if c, _ := g.do(t, "GET", "/gw/v1/orders", tk, ""); c != 200 {
		t.Fatalf("a live rotation ended the test key: %d", c)
	}
}

func TestTheSimulatorPlaysEachOutcome(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	pay := func(ref, from, pin string) (string, string) {
		id := testOrder(t, g, tk, ref)
		g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"`+from+`","pin":"`+pin+`"}`)
		return id, orderStatus(t, g, id)
	}
	if _, s := pay("D", "decline@sandbox", "1234"); s != "FAILED" {
		t.Errorf("decline: %s", s)
	}
	if _, s := pay("N", "nofunds@sandbox", "1234"); s != "FAILED" {
		t.Errorf("no funds: %s", s)
	}
	if _, s := pay("P", "success@sandbox", "0000"); s != "FAILED" {
		t.Errorf("wrong PIN: %s", s)
	}
	slow, s := pay("S", "slow@sandbox", "1234")
	deemed, d := pay("M", "deemed@sandbox", "1234")
	if s != "PROCESSING" || d != "PROCESSING" {
		t.Fatalf("slow and deemed start as processing (never failed): %s %s", s, d)
	}
	g.advance(11 * time.Second)
	g.a.GatewayTick(context.Background())
	if s := orderStatus(t, g, slow); s != "PAID" {
		t.Errorf("slow after its wait: %s", s)
	}
	if d := orderStatus(t, g, deemed); d != "PROCESSING" {
		t.Errorf("deemed settled too early: %s", d)
	}
	g.advance(20 * time.Second)
	g.a.GatewayTick(context.Background())
	if d := orderStatus(t, g, deemed); d != "PAID" {
		t.Errorf("deemed after its wait: %s", d)
	}
	if len(g.sw.seen) != 0 {
		t.Fatalf("the real switch was called %d times", len(g.sw.seen))
	}
}

func TestTheConsoleTestViewAndWebhooksSayTheMode(t *testing.T) {
	g := newGW(t, false, paidReply)
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	tk := testKey(t, g)
	id := testOrder(t, g, tk, "W1")
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"success@sandbox","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	if _, _, l := owner.do(t, "GET", "/gw/v1/orders", "", ""); strings.Contains(l, id) {
		t.Fatal("the live console view shows a test order")
	}
	req := func() (int, string) {
		_, _, body := owner.doH(t, "GET", "/gw/v1/orders", map[string]string{"X-OpenUPI-Mode": "test"})
		return 0, body
	}
	if _, l := req(); !strings.Contains(l, id) {
		t.Fatalf("the test view does not show the test order: %s", l)
	}
	deadline := time.Now().Add(2 * time.Second)
	for g.hook.n() == 0 && time.Now().Before(deadline) {
		g.a.GatewayTick(context.Background())
		time.Sleep(20 * time.Millisecond)
	}
	if g.hook.n() == 0 || !strings.Contains(g.hook.got[0].body, `"livemode":false`) {
		t.Fatalf("test webhook: %d %+v", g.hook.n(), g.hook.got)
	}
}
