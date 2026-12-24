package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
)

// reasonDisputes opens a dispute with one reason on every transaction asked about.
type reasonDisputes struct {
	reason string
	posted int
}

func (f *reasonDisputes) Find(_ context.Context, txns []string) ([]app.ShopDispute, error) {
	out := []app.ShopDispute{{ID: "D-other", TxnID: "someone-elses-txn", Reason: f.reason}}
	for _, t := range txns {
		out = append(out, app.ShopDispute{ID: "D-" + t, TxnID: t, Status: "OPEN", Reason: f.reason})
	}
	return out, nil
}

func (f *reasonDisputes) AddEvidence(context.Context, string, string, string, string) (app.ShopDispute, error) {
	f.posted++
	return app.ShopDispute{}, nil
}

func disputeGW(t *testing.T, reason string) (*gw, *reasonDisputes) {
	g := newGW(t, false, paidReply)
	fd := &reasonDisputes{reason: reason}
	g.cfg.Gateway.Disputes = fd
	g.start(t)
	return g, fd
}

func draftFor(t *testing.T, g *gw, ref string) (int, app.DisputeDraft) {
	t.Helper()
	_, b := g.do(t, "GET", "/gw/v1/disputes", key, "")
	var l struct{ Disputes []app.ShopDispute }
	json.Unmarshal([]byte(b), &l)
	for _, d := range l.Disputes {
		if d.OrderID == ref {
			c, raw := g.do(t, "GET", "/gw/v1/disputes/"+d.ID+"/draft", key, "")
			var out app.DisputeDraft
			json.Unmarshal([]byte(raw), &out)
			return c, out
		}
	}
	t.Fatalf("no dispute for %s in %s", ref, b)
	return 0, app.DisputeDraft{}
}

func TestADisputeReplyIsDraftedFromTheShopsRecordsAndReason(t *testing.T) {
	g, fd := disputeGW(t, "GOODS_NOT_RECEIVED")
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"SHIP-1","amount":"499.00","note":"Two cotton tees","metadata":{"tracking":"DTDC 7781234"}}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(b)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	paidOrder(t, g, "NOSHIP", "40.00")
	c, d := draftFor(t, g, "SHIP-1")
	facts := strings.Join(d.Facts, " ")
	if c != 200 || !strings.Contains(d.Draft, "The goods were delivered: tracking: DTDC 7781234") || len(d.Missing) != 0 ||
		!strings.Contains(facts, "alice@alpha") || !strings.Contains(facts, "Two cotton tees") || !strings.Contains(facts, "499.00 INR") {
		t.Fatalf("with tracking: %d %+v", c, d)
	}
	_, d = draftFor(t, g, "NOSHIP")
	if !strings.Contains(d.Draft, "[Add proof of delivery") || len(d.Missing) != 1 {
		t.Fatalf("without tracking: %+v", d)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/disputes/D-other/draft", key, ""); c != 404 {
		t.Fatalf("a draft about another shop's dispute: %d", c)
	}
	if fd.posted != 0 {
		t.Fatal("a draft was posted as evidence by itself")
	}
}

func TestARefundedOrderOrAnUnauthorisedClaimIsAnsweredFromTheRecords(t *testing.T) {
	g, _ := disputeGW(t, "REFUND_NOT_RECEIVED")
	id := paidOrder(t, g, "R1", "40.00")
	g.do(t, "POST", "/gw/v1/orders/"+id+"/refunds", key, `{"refundId":"rf1","pin":"1234"}`)
	_, d := draftFor(t, g, "R1")
	if !strings.Contains(d.Draft, "already refunded") || !strings.Contains(strings.Join(d.Facts, " "), "Refund rf1 of 40.00 INR was paid back") {
		t.Fatalf("refunded: %+v", d)
	}
	g2, _ := disputeGW(t, "UNAUTHORISED")
	paidOrder(t, g2, "U1", "40.00")
	_, d = draftFor(t, g2, "U1")
	if !strings.Contains(d.Draft, "UPI PIN") || len(d.Missing) != 1 {
		t.Fatalf("unauthorised: %+v", d)
	}
}

func TestRulesAreSuggestedFromHistoryWithTheirBacktestAndNeverMade(t *testing.T) {
	g, _ := disputeGW(t, "GOODS_NOT_RECEIVED")
	if _, b := g.do(t, "GET", "/gw/v1/rules/suggestions", key, ""); !strings.Contains(b, `"suggestions":[]`) {
		t.Fatalf("suggestions from no history: %s", b)
	}
	for i := 1; i <= 20; i++ {
		paidOrder(t, g, fmt.Sprintf("P%d", i), fmt.Sprintf("%d.00", i*10))
	}
	_, b := g.do(t, "GET", "/gw/v1/rules/suggestions", key, "")
	var s struct {
		Suggestions []struct {
			Why      string
			Rule     app.ShopRule
			Backtest map[string]any
		}
	}
	json.Unmarshal([]byte(b), &s)
	var large, handle *app.ShopRule
	for i := range s.Suggestions {
		r := &s.Suggestions[i].Rule
		switch {
		case r.When.AmountOver != "":
			large = r
			if s.Suggestions[i].Backtest["matched"] != float64(1) {
				t.Errorf("the large-order backtest: %v", s.Suggestions[i].Backtest)
			}
		case r.When.PayerLike == "*@alpha":
			handle = r
		}
	}
	if large == nil || large.When.AmountOver != "190.00" || !large.Then.Notify {
		t.Fatalf("no large-order suggestion: %s", b)
	}
	if handle == nil || !handle.Then.Hold || !strings.Contains(b, "20 of your disputes are from payers at @alpha") {
		t.Fatalf("no suggestion for disputes clustering at one handle: %s", b)
	}
	if _, l := g.do(t, "GET", "/gw/v1/rules", key, ""); strings.Contains(l, "rule_") {
		t.Fatal("a suggestion made a rule")
	}
	// Once the shop has such a rule, it is not suggested again.
	rb, _ := json.Marshal(large)
	g.do(t, "POST", "/gw/v1/rules", key, string(rb))
	if _, b := g.do(t, "GET", "/gw/v1/rules/suggestions", key, ""); strings.Contains(b, `"amountOver":"190.00"`) {
		t.Fatalf("a rule the shop has was suggested again: %s", b)
	}
}

func TestLittleHistorySuggestsNothingAndAFailedRefundIsNotARefund(t *testing.T) {
	g, _ := disputeGW(t, "REFUND_NOT_RECEIVED")
	paidOrder(t, g, "ONE", "40.00") // one dispute at @alpha, one paid order
	if _, b := g.do(t, "GET", "/gw/v1/rules/suggestions", key, ""); !strings.Contains(b, `"suggestions":[]`) {
		t.Fatalf("one order and one dispute suggested a rule: %s", b)
	}
	for i := 0; i < 5; i++ {
		paidOrder(t, g, fmt.Sprintf("F%d", i), "40.00")
	}
	if _, b := g.do(t, "GET", "/gw/v1/rules/suggestions", key, ""); strings.Contains(b, "amountOver") {
		t.Fatalf("six paid orders gave a large-order suggestion: %s", b)
	}
	// A refund the bank declined is not money back.
	g2 := newGW(t, false, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if r.PayerVpa == "shop@beta" {
			return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DECLINED, Code: openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS}, nil
		}
		return ok(nil), nil
	})
	g2.cfg.Gateway.Disputes = &reasonDisputes{reason: "REFUND_NOT_RECEIVED"}
	g2.start(t)
	id := paidOrder(t, g2, "R2", "40.00")
	g2.do(t, "POST", "/gw/v1/orders/"+id+"/refunds", key, `{"refundId":"rf2","pin":"1234"}`)
	_, d := draftFor(t, g2, "R2")
	if strings.Contains(d.Draft, "already refunded") || strings.Contains(strings.Join(d.Facts, " "), "paid back") || !strings.Contains(d.Draft, "No refund has been made") {
		t.Fatalf("a declined refund was counted: %+v", d)
	}
}
