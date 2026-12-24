package ledger

import (
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

const rsvInvalid = openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_INVALID

// The bank alone decides an agent's payment (ADR-087): the agent, the payee, the cap, the
// expiry and what is left. These are the checks an agent or a PSP must never be trusted with.
func TestAnAgentSpendsOnlyWhatItsReserveAllows(t *testing.T) {
	l, now := liteLedger(t)
	exp := now.Add(24 * time.Hour)
	if left, code := l.ReserveCreate("r1", "acct-a", "rsv1", "agt_a", 200000, 50000, exp, []string{"Shop@Beta"}); code != ok || left != 200000 {
		t.Fatalf("create: %v %d", code, left)
	}
	if _, code := l.ReserveCreate("r1", "acct-a", "rsv1", "agt_a", 200000, 50000, exp, nil); code != ok {
		t.Fatalf("a repeat of the same request answers the same: %v", code)
	}
	if _, code := l.ReserveCreate("r2", "acct-a", "rsv1", "agt_a", 1000, 1000, exp, nil); code != openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE {
		t.Fatalf("a second reserve with the same id: %v", code)
	}
	for name, c := range map[string]struct {
		agent, payee string
		amount       int64
		want         openupiv1.ResponseCode
	}{
		"another agent":     {"agt_b", "shop@beta", 100, rsvInvalid},
		"no agent":          {"", "shop@beta", 100, rsvInvalid},
		"another payee":     {"agt_a", "other@beta", 100, rsvInvalid},
		"over the cap":      {"agt_a", "shop@beta", 50001, limit},
		"within everything": {"agt_a", " SHOP@beta ", 50000, ok},
	} {
		if _, code := l.HoldReserve("p-"+name, "acct-a", "rsv1", c.agent, c.payee, c.amount); code != c.want {
			t.Errorf("%s: %v, want %v", name, code, c.want)
		}
	}
	for i := 0; i < 3; i++ { // 50,000 held above; three more of 50,000 use up 200,000
		if _, code := l.HoldReserve("q"+string(rune('0'+i)), "acct-a", "rsv1", "agt_a", "shop@beta", 50000); code != ok {
			t.Fatalf("payment %d: %v", i, code)
		}
	}
	if _, code := l.HoldReserve("q9", "acct-a", "rsv1", "agt_a", "shop@beta", 1); code != noFunds {
		t.Fatalf("past what was blocked: %v", code)
	}
	st, _ := l.ReserveStatus("acct-a", "rsv1")
	if st.Remaining != 0 || st.Spent != 200000 || st.Status != ReserveActive || len(st.Payees) != 1 || st.Payees[0] != "shop@beta" {
		t.Fatalf("status: %+v", st)
	}
	if sum(l) != 0 { // every move has its other side
		t.Fatalf("money was made or lost: %d", sum(l))
	}
}

func TestAReleasedOrExpiredReserveStopsPayingAndGivesTheMoneyBack(t *testing.T) {
	l, now := liteLedger(t)
	exp := now.Add(time.Hour)
	l.ReserveCreate("r1", "acct-a", "rsv1", "agt_a", 100000, 20000, exp, nil)
	if _, code := l.HoldReserve("p1", "acct-a", "rsv1", "agt_a", "any@beta", 20000); code != ok {
		t.Fatal(code)
	}
	moved, code := l.ReserveRelease("x1", "acct-a", "rsv1")
	if code != ok || moved != 80000 {
		t.Fatalf("release moves what is free, the payment in flight keeps its hold: %v %d", code, moved)
	}
	if _, code := l.HoldReserve("p2", "acct-a", "rsv1", "agt_a", "any@beta", 1); code != rsvInvalid {
		t.Fatalf("a released reserve paid: %v", code)
	}
	if st, _ := l.ReserveStatus("acct-a", "rsv1"); st.Status != ReserveReleased {
		t.Fatalf("status: %s", st.Status)
	}

	l.ReserveCreate("r2", "acct-a", "rsv2", "agt_a", 10000, 10000, exp, nil)
	*now = now.Add(2 * time.Hour)
	if _, code := l.HoldReserve("p3", "acct-a", "rsv2", "agt_a", "any@beta", 100); code != rsvInvalid {
		t.Fatalf("an expired reserve paid: %v", code)
	}
	if st, _ := l.ReserveStatus("acct-a", "rsv2"); st.Status != ReserveExpired || st.Remaining != 10000 {
		t.Fatalf("expired: %+v", st)
	}
	if moved, _ := l.ReserveRelease("x2", "acct-a", "rsv2"); moved != 10000 {
		t.Fatalf("an expired reserve is released in full: %d", moved)
	}
	if _, code := l.ReserveCreate("r3", "acct-a", "rsv3", "agt_a", ReserveMax+1, 100, now.Add(time.Hour), nil); code != limit {
		t.Fatalf("over the most one agent may hold: %v", code)
	}
	if sum(l) != 0 { // every move has its other side
		t.Fatalf("money was made or lost: %d", sum(l))
	}
}
