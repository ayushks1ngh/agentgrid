package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

func planID(t *testing.T, g *gw, body string) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/plans", key, body)
	if c != 200 {
		t.Fatalf("plan: %d %s", c, b)
	}
	return idOf(t, b, "plan_")
}

func subscribe(t *testing.T, g *gw, plan string) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/subscriptions", key, `{"planId":"`+plan+`","payer":"alice@alpha"}`)
	if c != 200 || !strings.Contains(b, `"status":"PENDING_APPROVAL"`) {
		t.Fatalf("subscribe: %d %s", c, b)
	}
	return idOf(t, b, "sub_")
}

func subStatus(t *testing.T, g *gw, id string) string {
	t.Helper()
	_, b := g.do(t, "GET", "/gw/v1/subscriptions", key, "")
	i := strings.Index(b, `"id":"`+id+`"`)
	rest := b[i:]
	j := strings.Index(rest, `"status":"`) + len(`"status":"`)
	return rest[j : j+strings.Index(rest[j:], `"`)]
}

func tick(g *gw) { g.a.SubscriptionsTick(context.Background()) }

func execs(g *gw) int { g.sw.mu.Lock(); defer g.sw.mu.Unlock(); return len(g.sw.execs) }

func TestASubscriptionChargesOncePerPeriodUnderItsMandate(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.sw.execute = charged
	p := planID(t, g, `{"name":"Pro","amount":"100.00","interval":"MONTHLY"}`)
	id := subscribe(t, g, p)
	g.sw.mu.Lock()
	m := g.sw.mandates[0]
	g.sw.mu.Unlock()
	if m.PayeeVpa != "shop@beta" || m.PayerVpa != "alice@alpha" || m.MaxAmount.MinorUnits != 20000 {
		t.Fatalf("mandate: %v", m)
	}
	tick(g) // the customer has approved: first charge now
	if s := subStatus(t, g, id); s != "ACTIVE" || execs(g) != 1 {
		t.Fatalf("after approval: %s, %d charges", s, execs(g))
	}
	tick(g)
	g.advance(10 * 24 * time.Hour)
	tick(g)
	if execs(g) != 1 {
		t.Fatalf("charged again inside the period: %d", execs(g))
	}
	g.advance(25 * 24 * time.Hour)
	tick(g)
	if execs(g) != 2 {
		t.Fatalf("not charged at the next period: %d", execs(g))
	}
}

func TestATrialDelaysTheFirstCharge(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.sw.execute = charged
	id := subscribe(t, g, planID(t, g, `{"name":"Trial","amount":"50.00","interval":"WEEKLY","trialDays":7}`))
	tick(g)
	if s := subStatus(t, g, id); s != "TRIALING" || execs(g) != 0 {
		t.Fatalf("trial: %s %d", s, execs(g))
	}
	g.advance(8 * 24 * time.Hour)
	tick(g)
	if s := subStatus(t, g, id); s != "ACTIVE" || execs(g) != 1 {
		t.Fatalf("after trial: %s %d", s, execs(g))
	}
}

func TestADeclinedChargeIsRetriedThenTheSubscriptionEnds(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.sw.execute = func(*openupiv1.ExecuteMandateRequest) *openupiv1.ExecuteMandateResponse {
		return &openupiv1.ExecuteMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS}
	}
	id := subscribe(t, g, planID(t, g, `{"name":"Pro","amount":"100.00","interval":"MONTHLY"}`))
	tick(g)
	if s := subStatus(t, g, id); s != "PAST_DUE" || execs(g) != 1 {
		t.Fatalf("first decline: %s %d", s, execs(g))
	}
	g.advance(12 * time.Hour)
	tick(g)
	if execs(g) != 1 {
		t.Fatal("retried before the wait")
	}
	for _, wait := range []time.Duration{13 * time.Hour, 3 * 24 * time.Hour, 5 * 24 * time.Hour} {
		g.advance(wait)
		tick(g)
	}
	if s := subStatus(t, g, id); s != "CANCELLED" || execs(g) != 4 {
		t.Fatalf("after four tries: %s %d", s, execs(g))
	}
	g.advance(40 * 24 * time.Hour)
	tick(g)
	if execs(g) != 4 {
		t.Fatal("charged after the end")
	}
}

func TestAChargeInDoubtIsAskedAboutNeverSentAgain(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.sw.execute = func(*openupiv1.ExecuteMandateRequest) *openupiv1.ExecuteMandateResponse {
		return &openupiv1.ExecuteMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_DEEMED, State: openupiv1.TxnState_TXN_STATE_DEEMED}
	}
	answer := openupiv1.TxnState_TXN_STATE_DEEMED
	g.sw.status = func(string) (*openupiv1.GetTxnStatusResponse, error) {
		return &openupiv1.GetTxnStatusResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: answer}, nil
	}
	id := subscribe(t, g, planID(t, g, `{"name":"Pro","amount":"100.00","interval":"MONTHLY"}`))
	tick(g)
	for i := 0; i < 3; i++ {
		g.advance(2 * 24 * time.Hour)
		tick(g)
	}
	if execs(g) != 1 || subStatus(t, g, id) == "PAST_DUE" {
		t.Fatalf("a charge in doubt was repeated or called failed: %d %s", execs(g), subStatus(t, g, id))
	}
	answer = openupiv1.TxnState_TXN_STATE_SUCCESS
	tick(g)
	if s := subStatus(t, g, id); s != "ACTIVE" || execs(g) != 1 {
		t.Fatalf("after the bank answered: %s %d", s, execs(g))
	}
}

func TestPauseResumeAndCancelAtPeriodEnd(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.sw.execute = charged
	id := subscribe(t, g, planID(t, g, `{"name":"Pro","amount":"100.00","interval":"WEEKLY"}`))
	tick(g)
	g.do(t, "POST", "/gw/v1/subscriptions/"+id+"/pause", key, "")
	g.advance(20 * 24 * time.Hour)
	tick(g)
	if execs(g) != 1 || subStatus(t, g, id) != "PAUSED" {
		t.Fatalf("charged while paused: %d", execs(g))
	}
	g.do(t, "POST", "/gw/v1/subscriptions/"+id+"/resume", key, "")
	tick(g)
	if execs(g) != 2 {
		t.Fatalf("not charged on resume: %d", execs(g))
	}
	g.do(t, "POST", "/gw/v1/subscriptions/"+id+"/cancel_at_period_end", key, "")
	g.advance(8 * 24 * time.Hour)
	tick(g)
	if s := subStatus(t, g, id); s != "ENDED" || execs(g) != 2 {
		t.Fatalf("cancel at period end: %s %d", s, execs(g))
	}
	if c, _ := g.do(t, "POST", "/gw/v1/subscriptions/"+id+"/resume", key, ""); c != 409 {
		t.Fatalf("an ended subscription resumed: %d", c)
	}
}

func TestAChangeOfPlanIsProratedWithinTheMandate(t *testing.T) {
	g := newGW(t, false, paidReply)
	var amounts []int64
	g.sw.execute = func(r *openupiv1.ExecuteMandateRequest) *openupiv1.ExecuteMandateResponse {
		amounts = append(amounts, r.Amount.MinorUnits)
		return charged(r)
	}
	basic := planID(t, g, `{"name":"Basic","amount":"100.00","interval":"MONTHLY"}`)
	plus := planID(t, g, `{"name":"Plus","amount":"150.00","interval":"MONTHLY"}`)
	big := planID(t, g, `{"name":"Max","amount":"300.00","interval":"MONTHLY"}`)
	id := subscribe(t, g, basic)
	tick(g) // pays 100 for Oct 27 to Nov 27 (31 days)
	g.advance(31 * 12 * time.Hour)
	if c, b := g.do(t, "POST", "/gw/v1/subscriptions/"+id+"/plan", key, `{"planId":"`+plus+`"}`); c != 200 || !strings.Contains(b, `"adjustPaise":2500`) {
		t.Fatalf("change to plus: %d %s", c, b)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/subscriptions/"+id+"/plan", key, `{"planId":"`+big+`"}`); c != 400 {
		t.Fatalf("a change beyond the mandate was allowed: %d", c)
	}
	g.advance(31 * 12 * time.Hour)
	tick(g)
	if len(amounts) != 2 || amounts[0] != 10000 || amounts[1] != 17500 {
		t.Fatalf("charges: %v", amounts)
	}
}

func TestSubscriptionsAreNotInTestModeYet(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	_, b := g.do(t, "POST", "/gw/v1/plans", tk, `{"name":"x","amount":"10","interval":"MONTHLY"}`)
	p := idOf(t, b, "plan_")
	if c, _ := g.do(t, "POST", "/gw/v1/subscriptions", tk, `{"planId":"`+p+`","payer":"alice@alpha"}`); c != 400 {
		t.Fatalf("a test-mode subscription made a real mandate: %d", c)
	}
}
