package app_test

import (
	"strings"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

func seller(t *testing.T, g *gw, name, vpa string) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/sellers", key, `{"name":"`+name+`","vpa":"`+vpa+`"}`)
	if c != 200 {
		t.Fatalf("seller: %d %s", c, b)
	}
	return idOf(t, b, "sel_")
}

func TestSplitsArePaidOnceTheOrderIsPaidAndOnlyOnce(t *testing.T) {
	g := newGW(t, false, paidReply)
	a, b := seller(t, g, "Asha Crafts", "asha@beta"), seller(t, g, "Bala Weaves", "bala@beta")
	c, body := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"M1","amount":"100.00","splits":[{"seller":"`+a+`","amount":"60.00"},{"seller":"`+b+`","amount":"30.00"}]}`)
	if c != 200 || !strings.Contains(body, `"state":"WAITING"`) {
		t.Fatalf("order: %d %s", c, body)
	}
	id := orderID(body)
	before := len(g.sw.seen)
	if _, r := g.do(t, "POST", "/gw/v1/splits/payout", key, `{"pin":"1234"}`); strings.Contains(r, "PAID") || len(g.sw.seen) != before {
		t.Fatalf("paid out before the order was paid: %s", r)
	}
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	if _, l := g.do(t, "GET", "/gw/v1/splits", key, ""); strings.Count(l, `"state":"DUE"`) != 2 {
		t.Fatalf("due: %s", l)
	}
	before = len(g.sw.seen)
	if c, r := g.do(t, "POST", "/gw/v1/splits/payout", key, `{"pin":"1234"}`); c != 200 || strings.Count(r, `"state":"PAID"`) != 2 {
		t.Fatalf("payout: %d %s", c, r)
	}
	g.sw.mu.Lock()
	sent := g.sw.seen[before:]
	g.sw.mu.Unlock()
	if len(sent) != 2 || sent[0].PayerVpa != "shop@beta" || sent[0].Amount.MinorUnits+sent[1].Amount.MinorUnits != 9000 {
		t.Fatalf("payouts sent: %v", sent)
	}
	if _, r := g.do(t, "POST", "/gw/v1/splits/payout", key, `{"pin":"1234"}`); strings.Contains(r, "PAID") || len(g.sw.seen) != before+2 {
		t.Fatalf("paid out twice: %s", r)
	}
}

func TestSplitsAreChecked(t *testing.T) {
	g := newGW(t, false, paidReply)
	a := seller(t, g, "Asha Crafts", "asha@beta")
	for name, splits := range map[string]string{
		"more than the order": `[{"seller":"` + a + `","amount":"101.00"}]`,
		"unknown seller":      `[{"seller":"sel_nope","amount":"10.00"}]`,
		"less than a rupee":   `[{"seller":"` + a + `","amount":"0.50"}]`,
	} {
		if c, _ := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"X`+name[:3]+`","amount":"100.00","splits":`+splits+`}`); c != 400 {
			t.Errorf("%s: %d", name, c)
		}
	}
	if c, _ := g.do(t, "POST", "/gw/v1/sellers", key, `{"name":"Me","vpa":"shop@beta"}`); c != 400 {
		t.Fatalf("the shop as its own seller: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/splits/payout", key, `{}`); c != 400 {
		t.Fatalf("payout without a PIN: %d", c)
	}
}

func TestAPayoutInDoubtIsWaitedOnNeverRepeated(t *testing.T) {
	g := newGW(t, false, paidReply)
	a := seller(t, g, "Asha Crafts", "asha@beta")
	_, body := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"D1","amount":"100.00","splits":[{"seller":"`+a+`","amount":"40.00"}]}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(body)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	g.sw.reply = func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return &openupiv1.PayResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_DEEMED, State: openupiv1.TxnState_TXN_STATE_DEEMED}, nil
	}
	answer := openupiv1.TxnState_TXN_STATE_DEEMED
	g.sw.status = func(string) (*openupiv1.GetTxnStatusResponse, error) {
		return &openupiv1.GetTxnStatusResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: answer}, nil
	}
	if _, r := g.do(t, "POST", "/gw/v1/splits/payout", key, `{"pin":"1234"}`); !strings.Contains(r, `"state":"PAYING"`) {
		t.Fatalf("in doubt: %s", r)
	}
	n := len(g.sw.seen)
	g.do(t, "POST", "/gw/v1/splits/payout", key, `{"pin":"1234"}`)
	if len(g.sw.seen) != n {
		t.Fatal("a payout in doubt was sent again")
	}
	answer = openupiv1.TxnState_TXN_STATE_SUCCESS
	if _, l := g.do(t, "GET", "/gw/v1/splits", key, ""); !strings.Contains(l, `"state":"PAID"`) {
		t.Fatalf("after the bank answered: %s", l)
	}
}

func TestATestOrdersSplitsArePaidByTheSimulator(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	_, b := g.do(t, "POST", "/gw/v1/sellers", tk, `{"name":"Asha","vpa":"asha@beta"}`)
	sel := idOf(t, b, "sel_")
	_, body := g.do(t, "POST", "/gw/v1/orders", tk, `{"orderId":"TS","amount":"20.00","splits":[{"seller":"`+sel+`","amount":"5.00"}]}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(body)+"/pay", "", `{"from":"success@sandbox","pin":"1234"}`)
	if _, r := g.do(t, "POST", "/gw/v1/splits/payout", tk, `{"pin":"1234"}`); !strings.Contains(r, `"state":"PAID"`) || len(g.sw.seen) != 0 {
		t.Fatalf("test payout: %s, real switch calls %d", r, len(g.sw.seen))
	}
}
