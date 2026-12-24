package app_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// byAmount makes the switch decline 80.00 and leave 77.00 unanswered; everything else is paid.
func byAmount(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
	switch r.Amount.MinorUnits {
	case 8000:
		return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DECLINED, Code: openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN}, nil
	case 7700:
		return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DEEMED}, nil
	}
	return ok(nil), nil
}

func orderPaidBy(t *testing.T, g *gw, ref, amount string) string {
	t.Helper()
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"`+ref+`","amount":"`+amount+`"}`)
	id := orderID(b)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"bob@beta","pin":"1234"}`)
	return id
}

type digestJSON struct {
	Day       string
	Taken     string
	Paid      int
	Failed    int
	Pending   int
	Change    *int `json:"changePercent"`
	FollowUps int
	Lines     []string
}

func digest(t *testing.T, g *gw, day string) digestJSON {
	t.Helper()
	c, b := g.do(t, "GET", "/gw/v1/digest?day="+day, key, "")
	var d digestJSON
	if c != 200 || json.Unmarshal([]byte(b), &d) != nil {
		t.Fatalf("digest: %d %s", c, b)
	}
	return d
}

func TestTheDailySummaryCountsOneDayAndComparesItWithTheDayBefore(t *testing.T) {
	g := newGW(t, false, byAmount) // the clock starts on 27 Oct, 15:30 in India
	orderPaidBy(t, g, "A", "100.00")
	g.advance(24 * time.Hour)
	orderPaidBy(t, g, "B", "100.00")
	orderPaidBy(t, g, "C", "50.00")
	orderPaidBy(t, g, "D", "80.00") // declined
	orderPaidBy(t, g, "E", "77.00") // no answer: pending, not failed
	d := digest(t, g, "2026-10-28")
	if d.Taken != "150.00 INR" || d.Paid != 2 || d.Failed != 1 || d.Pending != 1 || d.Change == nil || *d.Change != 50 {
		t.Fatalf("28 Oct: %+v", d)
	}
	text := strings.Join(d.Lines, " ")
	if !strings.Contains(text, "50% more") || !strings.Contains(text, "do not ask for them again") || !strings.Contains(text, "1 follow-up") {
		t.Fatalf("lines: %v", d.Lines)
	}
	if first := digest(t, g, "2026-10-27"); first.Taken != "100.00 INR" || first.Paid != 1 || first.Change != nil {
		t.Fatalf("27 Oct: %+v", first)
	}
	if empty := digest(t, g, "2026-10-20"); empty.Taken != "nothing" || empty.Paid != 0 {
		t.Fatalf("a quiet day: %+v", empty)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/digest?day=yesterday", key, ""); c != 400 {
		t.Fatalf("a bad day: %d", c)
	}
}

func TestFollowUpsAreDraftsForFailedPaymentsAndOverdueInvoicesUntilDismissed(t *testing.T) {
	g, _ := newDurable(t, false, byAmount)
	failed := orderPaidBy(t, g, "D", "80.00")
	orderPaidBy(t, g, "E", "77.00") // pending: no follow-up, nobody should be asked to pay again
	_, b := g.do(t, "GET", "/gw/v1/followups", key, "")
	if strings.Count(b, `"kind":"payment_failed"`) != 1 || !strings.Contains(b, "https://pay.example/checkout/"+failed) || !strings.Contains(b, "nothing was taken") || !strings.Contains(b, `"to":"bob@beta"`) || !strings.Contains(b, "https://wa.me/?text=") {
		t.Fatalf("follow-ups: %s", b)
	}
	g.advance(10 * time.Minute) // the order's checkout has closed
	if _, b := g.do(t, "GET", "/gw/v1/followups", key, ""); strings.Contains(b, "/checkout/") || !strings.Contains(b, "new payment link") {
		t.Fatalf("after the order expired: %s", b)
	}
	cust, prod := setupBilling(t, g, "29")
	_, ib := g.do(t, "POST", "/gw/v1/invoices", key, `{"customerId":"`+cust+`","lines":[{"productId":"`+prod+`","qty":1}]}`)
	id := inv(t, ib).ID
	g.do(t, "POST", "/gw/v1/invoices/"+id+"/issue", key, "")
	if _, b := g.do(t, "GET", "/gw/v1/followups", key, ""); strings.Contains(b, "invoice_overdue") {
		t.Fatalf("an invoice that is not yet due: %s", b)
	}
	g.advance(40 * 24 * time.Hour)
	_, b = g.do(t, "GET", "/gw/v1/followups", key, "")
	if !strings.Contains(b, `"kind":"invoice_overdue"`) || !strings.Contains(b, `"action":"remind_invoice"`) || !strings.Contains(b, "/invoice/"+id) || strings.Contains(b, "payment_failed") {
		t.Fatalf("an overdue invoice (and the old failed order out of the 7 days): %s", b)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/followups/dismiss", key, `{"key":"invoice:`+id+`"}`); c != 200 {
		t.Fatalf("dismiss: %d", c)
	}
	g.start(t) // dismissals survive a restart
	if _, b := g.do(t, "GET", "/gw/v1/followups", key, ""); strings.Contains(b, id) {
		t.Fatalf("a dismissed follow-up came back: %s", b)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/followups/dismiss", key, `{"key":"anything"}`); c != 400 {
		t.Fatalf("an unknown key: %d", c)
	}
	if len(g.sw.seen) == 0 {
		t.Fatal("setup paid nothing")
	}
}

func TestAnOrderPaidAfterMidnightCountsOnTheDayItWasPaid(t *testing.T) {
	g := newGW(t, false, byAmount)          // 27 Oct, 15:30 in India
	g.advance(8*time.Hour + 20*time.Minute) // 23:50
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"LATE","amount":"300.00","ttlSeconds":3600}`)
	g.advance(15 * time.Minute) // 00:05 on 28 Oct
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(b)+"/pay", "", `{"from":"bob@beta","pin":"1234"}`)
	if d := digest(t, g, "2026-10-27"); d.Paid != 0 || d.Taken != "nothing" {
		t.Fatalf("27 Oct counted a payment made on the 28th: %+v", d)
	}
	if d := digest(t, g, "2026-10-28"); d.Paid != 1 || d.Taken != "300.00 INR" {
		t.Fatalf("28 Oct: %+v", d)
	}
}

func TestADraftsLinkIsWhereTheShopIsServedWhenNoPublicAddressIsSet(t *testing.T) {
	g := newGW(t, false, byAmount)
	g.cfg.Gateway.PublicURL = ""
	g.start(t)
	failed := orderPaidBy(t, g, "D", "80.00")
	_, b := g.do(t, "GET", "/gw/v1/followups", key, "")
	if !strings.Contains(b, g.ts.URL+"/checkout/"+failed) {
		t.Fatalf("a relative link in a message to a customer: %s", b)
	}
}

// The console's bell reads what is waiting on a person (ADR-098); with nothing waiting it says so
// with an empty list, never null.
func TestNotificationsAreAnEmptyListWhenNothingWaits(t *testing.T) {
	g := newGW(t, false, paidReply)
	c, b := g.do(t, "GET", "/gw/v1/notifications", key, "")
	if c != 200 || !strings.Contains(b, `"items":[]`) {
		t.Fatalf("%d %s", c, b)
	}
}
