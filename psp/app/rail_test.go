package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

func eurOrder(t *testing.T, g *gw, tk, ref string) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/orders", tk, `{"orderId":"`+ref+`","amount":"12.50","currency":"EUR"}`)
	if c != 200 || !strings.Contains(b, `"currency":"EUR"`) || !strings.Contains(b, `"amount":"12.50"`) {
		t.Fatalf("EUR test order: %d %s", c, b)
	}
	return orderID(b)
}

func payIBAN(t *testing.T, g *gw, id, iban string) (int, string) {
	t.Helper()
	return g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"`+iban+`"}`)
}

func TestAEuroOrderIsPaidOnTheSEPASandboxInTestModeOnly(t *testing.T) {
	g := newGW(t, false, paidReply)
	if c, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"L1","amount":"12.50","currency":"EUR"}`); c != 400 || !strings.Contains(b, "CURRENCY_NOT_SUPPORTED") || !strings.Contains(b, "live mode") {
		t.Fatalf("a live EUR order: %d %s", c, b)
	}
	tk := testKey(t, g)
	id := eurOrder(t, g, tk, "E1")
	_, pub := g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")
	if !strings.Contains(pub, `"form":"iban"`) || strings.Contains(pub, "upiLink") || !strings.Contains(pub, `"currency":"EUR"`) {
		t.Fatalf("checkout for a EUR order: %s", pub)
	}
	if c, _ := payIBAN(t, g, id, "DE89370400440532013001"); c != 400 {
		t.Fatalf("a bad IBAN checksum was taken: %d", c)
	}
	if c, b := payIBAN(t, g, id, "de89 3704 0044 0532 0130 00"); c != 200 || !strings.Contains(b, `"status":"PAID"`) {
		t.Fatalf("pay: %d %s", c, b)
	}
	if c, _ := payIBAN(t, g, id, "DE89370400440532013000"); c != 409 {
		t.Fatalf("a paid order was paid again: %d", c)
	}
	g.a.GatewayTick(context.Background())
	var paid string
	for _, h := range g.hook.got {
		if strings.Contains(h.body, `"event":"order.paid"`) {
			paid = h.body
		}
	}
	if !strings.Contains(paid, `"currency":"EUR"`) || !strings.Contains(paid, `"amount":"12.50"`) {
		t.Fatalf("the paid webhook: %q", paid)
	}
	if len(g.sw.seen) != 0 {
		t.Fatal("a SEPA payment reached the UPI switch")
	}
	if c, b := g.do(t, "POST", "/gw/v1/orders/"+id+"/refunds", tk, `{"refundId":"r1","pin":"1234"}`); c != 400 || !strings.Contains(b, "another rail") {
		t.Fatalf("a refund of a SEPA order over UPI: %d %s", c, b)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/orders/order_nope/refunds", tk, `{"refundId":"r1","pin":"1234"}`); c != 404 {
		t.Fatalf("a refund of no order: %d", c)
	}
}

func TestADeclineCanBeRetriedAndASlowPaymentIsNeverPaidTwice(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	id := eurOrder(t, g, tk, "E1")
	if _, b := payIBAN(t, g, id, "DE02120300000000202051"); !strings.Contains(b, `"status":"FAILED"`) || !strings.Contains(b, "did not go through") {
		t.Fatalf("decline: %s", b)
	}
	if _, b := payIBAN(t, g, id, "DE89370400440532013000"); !strings.Contains(b, `"status":"PAID"`) {
		t.Fatalf("retry after a decline: %s", b)
	}
	slow := eurOrder(t, g, tk, "E2")
	if _, b := payIBAN(t, g, slow, "NL91ABNA0417164300"); !strings.Contains(b, `"status":"PROCESSING"`) {
		t.Fatalf("slow starts as processing: %s", b)
	}
	if c, _ := payIBAN(t, g, slow, "DE89370400440532013000"); c != 409 {
		t.Fatalf("a second payment while one is pending: %d", c)
	}
	g.a.GatewayTick(context.Background())
	if s := orderStatus(t, g, slow); s != "PROCESSING" {
		t.Fatalf("paid before the bank answered: %s", s)
	}
	g.advance(11 * time.Second)
	g.a.GatewayTick(context.Background())
	if s := orderStatus(t, g, slow); s != "PAID" {
		t.Fatalf("after the wait: %s", s)
	}
}

func TestTheSameOrderIdInAnotherCurrencyIsAnotherOrder(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	eurOrder(t, g, tk, "SAME")
	if c, b := g.do(t, "POST", "/gw/v1/orders", tk, `{"orderId":"SAME","amount":"12.50"}`); c != 409 || !strings.Contains(b, "ORDER_AMOUNT_MISMATCH") {
		t.Fatalf("12.50 EUR then 12.50 INR under one orderId: %d %s", c, b)
	}
}

func TestIBANsAreCheckedByTheirCheckDigits(t *testing.T) {
	for _, ok := range []string{"DE89370400440532013000", "GB82WEST12345698765432", "NL91ABNA0417164300", "FR1420041010050500013M02606"} {
		if !app.ValidIBAN(ok) {
			t.Errorf("%s should be valid", ok)
		}
	}
	for _, bad := range []string{"DE89370400440532013001", "GB82WEST1234569876543", "1289370400440532013000", "DEAB370400440532013000", "DE89-3704", ""} {
		if app.ValidIBAN(bad) {
			t.Errorf("%s should be invalid", bad)
		}
	}
}

// flakyRail loses its first answer and then reports success: a lost answer must leave the
// order waiting, never failed (ADR-069, as DEEMED for UPI).
type flakyRail struct{ asked int }

func (r *flakyRail) Name() string                     { return "flaky" }
func (r *flakyRail) Form() string                     { return "iban" }
func (r *flakyRail) Takes(cur string, test bool) bool { return test && cur == "GBP" }
func (r *flakyRail) Pay(context.Context, app.RailPayment) (app.RailState, error) {
	return app.RailState{}, context.DeadlineExceeded
}
func (r *flakyRail) Status(context.Context, string) (app.RailState, error) {
	r.asked++
	return app.RailState{State: "SUCCESS"}, nil
}

func TestALostAnswerFromARailIsWaitingNotFailed(t *testing.T) {
	g := newGW(t, false, paidReply)
	fr := &flakyRail{}
	g.cfg.Gateway.Rails = []app.Rail{fr}
	g.start(t)
	tk := testKey(t, g)
	_, b := g.do(t, "POST", "/gw/v1/orders", tk, `{"orderId":"G1","amount":"3.00","currency":"GBP"}`)
	id := orderID(b)
	if _, b := payIBAN(t, g, id, "GB82WEST12345698765432"); !strings.Contains(b, `"status":"PROCESSING"`) {
		t.Fatalf("a lost answer: %s", b)
	}
	g.a.GatewayTick(context.Background())
	if s := orderStatus(t, g, id); s != "PAID" || fr.asked == 0 {
		t.Fatalf("after asking the rail: %s (asked %d)", s, fr.asked)
	}
}

func TestTheSEPASandboxIsIdempotentAndHonestAboutWhatItDoesNotKnow(t *testing.T) {
	now := time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)
	s := &app.SEPASandbox{Now: func() time.Time { return now }}
	first, _ := s.Pay(context.Background(), app.RailPayment{Ref: "r1", From: "DE02120300000000202051", Currency: "EUR", Amount: 100})
	again, _ := s.Pay(context.Background(), app.RailPayment{Ref: "r1", From: "DE89370400440532013000", Currency: "EUR", Amount: 100})
	if first.State != "FAILED" || again != first {
		t.Fatalf("the same ref must be the same payment: %+v then %+v", first, again)
	}
	if st, _ := s.Status(context.Background(), "never-seen"); st.State != "PENDING" {
		t.Fatalf("an unknown payment (after a restart) is not a failure: %+v", st)
	}
	if s.Takes("EUR", false) || !s.Takes("EUR", true) || s.Takes("INR", true) {
		t.Fatal("the sandbox takes EUR in test mode only")
	}
}
