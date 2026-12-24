package app_test

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
)

const shopPIN = "7777"

func refund(t *testing.T, g *gw, id, body string) (int, string) {
	t.Helper()
	return g.do(t, "POST", "/gw/v1/orders/"+id+"/refunds", key, body)
}

// payReplies answers the customer's payment with success and a refund (a payment from the
// shop's VPA) with whatever refundReply says.
func payReplies(refundReply func(*openupiv1.PayRequest) *openupiv1.PayResponse) func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
	return func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if r.PayerVpa == "shop@beta" {
			return refundReply(r), nil
		}
		return ok(nil), nil
	}
}

func okReply(*openupiv1.PayRequest) *openupiv1.PayResponse { return ok(nil) }

func TestARefundIsAPaymentFromTheShopBackToThePayerAndTheShopIsToldOnce(t *testing.T) {
	g := newGW(t, false, payReplies(okReply))
	id, _ := payOrder(t, g, "A1")
	c, rb := refund(t, g, id, `{"refundId":"R1","amount":"4.00","pin":"`+shopPIN+`","reason":"damaged"}`)
	if c != 200 || !strings.Contains(rb, `"status":"PROCESSED"`) || !strings.Contains(rb, `"amount":"4.00"`) {
		t.Fatalf("refund: %d %s", c, rb)
	}
	g.sw.mu.Lock()
	seen := g.sw.seen
	g.sw.mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("a customer payment and one refund: %d requests", len(seen))
	}
	r := seen[1]
	if r.PayerVpa != "shop@beta" || r.PayeeVpa != "alice@alpha" || r.Amount.MinorUnits != 400 || string(r.EncryptedPinBlock) != shopPIN || !strings.Contains(r.Note, "Refund") {
		t.Fatalf("the refund must pay the customer back from the shop with the shop's PIN: %+v", r)
	}
	if _, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, ""); !strings.Contains(gb, `"amountRefunded":"4.00"`) || !strings.Contains(gb, `"status":"PAID"`) {
		t.Fatalf("the order shows what was refunded: %s", gb)
	}
	g.a.GatewayTick(context.Background())
	g.a.GatewayTick(context.Background())
	got := events(g)
	if len(got) != 2 || got[0] != "order.paid" || got[1] != "refund.processed" {
		t.Fatalf("the shop must hear the refund once: %v", got)
	}
	for _, h := range g.hook.got {
		if strings.Contains(h.body, shopPIN) {
			t.Fatalf("the PIN is in a webhook: %s", h.body)
		}
	}
	if !strings.Contains(g.hook.got[1].body, `"refundId":"R1"`) || !strings.Contains(g.hook.got[1].body, `"amountPaise":400`) {
		t.Fatalf("%s", g.hook.got[1].body)
	}
}

func TestRefundsCannotReturnMoreThanWasPaidAndTheSameIdIsTheSameRefund(t *testing.T) {
	g := newGW(t, false, payReplies(okReply))
	id, _ := payOrder(t, g, "A1") // 10.00
	pin := `"pin":"` + shopPIN + `"`
	if c, _ := refund(t, g, id, `{"refundId":"R1","amount":"4.00",`+pin+`}`); c != 200 {
		t.Fatalf("first: %d", c)
	}
	if c, b := refund(t, g, id, `{"refundId":"R2","amount":"7.00",`+pin+`}`); c != 400 || !strings.Contains(b, "REFUND_EXCEEDS_PAYMENT") {
		t.Fatalf("over the remainder: %d %s", c, b)
	}
	// The same id again: the same refund, no second payment.
	g.sw.mu.Lock()
	before := len(g.sw.seen)
	g.sw.mu.Unlock()
	if c, b := refund(t, g, id, `{"refundId":"R1","amount":"4.00",`+pin+`}`); c != 200 || !strings.Contains(b, `"refundId":"R1"`) {
		t.Fatalf("repeat: %d %s", c, b)
	}
	if c, b := refund(t, g, id, `{"refundId":"R1","amount":"5.00",`+pin+`}`); c != 409 || !strings.Contains(b, "REFUND_AMOUNT_MISMATCH") {
		t.Fatalf("the same id with another amount: %d %s", c, b)
	}
	g.sw.mu.Lock()
	after := len(g.sw.seen)
	g.sw.mu.Unlock()
	if after != before {
		t.Fatalf("a repeated refund id sent money again: %d -> %d requests", before, after)
	}
	// Everything left, by leaving the amount out; then nothing is left.
	if c, b := refund(t, g, id, `{"refundId":"R3",`+pin+`}`); c != 200 || !strings.Contains(b, `"amount":"6.00"`) {
		t.Fatalf("the remainder: %d %s", c, b)
	}
	if c, _ := refund(t, g, id, `{"refundId":"R4","amount":"0.01",`+pin+`}`); c != 400 {
		t.Fatalf("a refund after everything was returned: %d", c)
	}
}

func TestOnlyAPaidOrderOfTheShopCanBeRefundedWithAPIN(t *testing.T) {
	g := newGW(t, false, payReplies(okReply))
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"U1","amount":"10"}`)
	unpaid := orderID(b)
	pin := `"pin":"` + shopPIN + `"`
	if c, _ := refund(t, g, unpaid, `{"refundId":"R1",`+pin+`}`); c != 409 {
		t.Fatalf("an unpaid order: %d", c)
	}
	id, _ := payOrder(t, g, "A1")
	for name, body := range map[string]string{
		"no pin":        `{"refundId":"R1"}`,
		"a long pin":    `{"refundId":"R1","pin":"1234567890123"}`,
		"a bad id":      `{"refundId":"a b",` + pin + `}`,
		"a bad amount":  `{"refundId":"R1","amount":"-1",` + pin + `}`,
		"a long reason": `{"refundId":"R1","reason":"` + strings.Repeat("x", 101) + `",` + pin + `}`,
	} {
		if c, _ := refund(t, g, id, body); c != 400 {
			t.Errorf("%s: got %d, want 400", name, c)
		}
	}
	if c, _ := g.do(t, "POST", "/gw/v1/orders/"+id+"/refunds", "", `{"refundId":"R1",`+pin+`}`); c != 401 {
		t.Errorf("no key: %d", c)
	}
	other := app.Merchant{ID: "other", Name: "Other", VPA: "o@beta"}
	if _, err := g.a.Refund(context.Background(), other, id, app.RefundInput{RefundID: "R1", PIN: shopPIN}); err == nil {
		t.Error("another shop refunded this order")
	}
	g.sw.mu.Lock()
	n := len(g.sw.seen)
	g.sw.mu.Unlock()
	if n != 1 {
		t.Errorf("a refused refund sent money: %d requests", n)
	}
}

func TestAFailedRefundGivesItsRoomBackAndTheShopIsTold(t *testing.T) {
	calls := 0
	g := newGW(t, false, payReplies(func(*openupiv1.PayRequest) *openupiv1.PayResponse {
		calls++
		if calls == 1 {
			return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DECLINED, Code: openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN}
		}
		return ok(nil)
	}))
	id, _ := payOrder(t, g, "A1")
	pin := `"pin":"` + shopPIN + `"`
	if c, b := refund(t, g, id, `{"refundId":"R1","amount":"10.00",`+pin+`}`); c != 200 || !strings.Contains(b, `"status":"FAILED"`) {
		t.Fatalf("a declined refund is FAILED: %d %s", c, b)
	}
	if c, b := refund(t, g, id, `{"refundId":"R2","amount":"10.00",`+pin+`}`); c != 200 || !strings.Contains(b, `"status":"PROCESSED"`) {
		t.Fatalf("a failed refund must not use up the room: %d %s", c, b)
	}
	g.a.GatewayTick(context.Background())
	g.a.GatewayTick(context.Background())
	g.a.GatewayTick(context.Background())
	got := events(g)
	if len(got) != 3 || got[1] != "refund.failed" || got[2] != "refund.processed" {
		t.Fatalf("%v", got)
	}
}

func TestARefundInDoubtHoldsItsRoomAndResolvesFromTheSwitch(t *testing.T) {
	g := newGW(t, false, payReplies(func(*openupiv1.PayRequest) *openupiv1.PayResponse {
		return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DEEMED}
	}))
	id, _ := payOrder(t, g, "A1")
	pin := `"pin":"` + shopPIN + `"`
	if c, b := refund(t, g, id, `{"refundId":"R1","amount":"10.00",`+pin+`}`); c != 200 || !strings.Contains(b, `"status":"PENDING"`) {
		t.Fatalf("an unknown outcome is PENDING: %d %s", c, b)
	}
	if c, _ := refund(t, g, id, `{"refundId":"R2","amount":"1.00",`+pin+`}`); c != 400 {
		t.Fatalf("a pending refund must hold its amount, or two together return too much: %d", c)
	}
	g.a.GatewayTick(context.Background()) // asks the switch, which says SUCCESS
	_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	if !strings.Contains(gb, `"status":"PROCESSED"`) {
		t.Fatalf("the switch's answer must settle the refund: %s", gb)
	}
}

func TestARefundSurvivesARestartAndIsNotSentAgain(t *testing.T) {
	g, st := newDurable(t, false, payReplies(okReply))
	id, _ := payOrder(t, g, "A1")
	pin := `"pin":"` + shopPIN + `"`
	refund(t, g, id, `{"refundId":"R1","amount":"4.00",`+pin+`}`)
	recs, _ := st.Load(context.Background())
	raw, _ := json.Marshal(recs)
	if strings.Contains(string(raw), shopPIN) {
		t.Fatal("the shop's PIN was saved")
	}
	if !strings.Contains(string(raw), `"payer":"alice@alpha"`) {
		t.Fatal("the payer a refund goes back to was not saved")
	}
	g.restart(t)
	g.sw.mu.Lock()
	before := len(g.sw.seen)
	g.sw.mu.Unlock()
	if c, b := refund(t, g, id, `{"refundId":"R1","amount":"4.00",`+pin+`}`); c != 200 || !strings.Contains(b, `"status":"PROCESSED"`) {
		t.Fatalf("the same refund after a restart: %d %s", c, b)
	}
	g.sw.mu.Lock()
	after := len(g.sw.seen)
	g.sw.mu.Unlock()
	if after != before {
		t.Fatal("a refund was sent again after a restart")
	}
	if _, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, ""); !strings.Contains(gb, `"amountRefunded":"4.00"`) {
		t.Fatalf("%s", gb)
	}
}

func TestAShopListsItsOrdersAndTestsItsWebhook(t *testing.T) {
	g := newGW(t, false, payReplies(okReply))
	idA, _ := payOrder(t, g, "A1")
	g.advance(time.Second)
	g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"B1","amount":"5"}`)
	_, lb := g.do(t, "GET", "/gw/v1/orders", key, "")
	if strings.Count(lb, `"orderId"`) != 2 || strings.Index(lb, `"orderId":"B1"`) > strings.Index(lb, `"orderId":"A1"`) {
		t.Fatalf("newest first: %s", lb)
	}
	_, pb := g.do(t, "GET", "/gw/v1/orders?status=paid", key, "")
	if strings.Count(pb, `"orderId"`) != 1 || !strings.Contains(pb, idA) {
		t.Fatalf("filter: %s", pb)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders?status=bogus", key, ""); c != 400 {
		t.Fatalf("bad status: %d", c)
	}
	if _, one := g.do(t, "GET", "/gw/v1/orders?limit=1", key, ""); strings.Count(one, `"orderId"`) != 1 {
		t.Fatalf("limit: %s", one)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders", "", ""); c != 401 {
		t.Fatalf("no key: %d", c)
	}

	n := g.hook.n()
	c, tb := g.do(t, "POST", "/gw/v1/webhooks/test", key, "")
	if c != 200 || !strings.Contains(tb, `"delivered":true`) || g.hook.n() != n+1 {
		t.Fatalf("ping: %d %s", c, tb)
	}
	h := g.hook.got[n]
	v1, v2 := app.Sign("whsec", h.h.Get("X-Gateway-Timestamp"), []byte(h.body))
	if h.h.Get("X-Gateway-Event") != "ping" || h.h.Get("X-Gateway-Signature") != v1 || h.h.Get("X-Gateway-Signature-V2") != v2 {
		t.Fatalf("the ping must be signed like a real webhook: %v", h.h)
	}
	g.hook.mu.Lock()
	g.hook.code = 500
	g.hook.mu.Unlock()
	if _, tb = g.do(t, "POST", "/gw/v1/webhooks/test", key, ""); !strings.Contains(tb, `"delivered":false`) || !strings.Contains(tb, "HTTP 500") {
		t.Fatalf("a failing endpoint must say why: %s", tb)
	}
	if g.hook.n() != n+2 {
		t.Fatalf("a ping is sent once and never retried: %d", g.hook.n())
	}
	g.cfg.Gateway.Merchants[0].WebhookURL = ""
	g.start(t)
	if c, _ := g.do(t, "POST", "/gw/v1/webhooks/test", key, ""); c != 400 {
		t.Fatalf("a shop with no webhook address: %d", c)
	}
	_ = regexp.MustCompile
}
