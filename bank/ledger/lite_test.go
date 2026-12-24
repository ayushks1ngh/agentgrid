package ledger

import (
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

const (
	ok      = openupiv1.ResponseCode_RESPONSE_CODE_OK
	limit   = openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
	noFunds = openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS
)

func liteLedger(t *testing.T) (*Ledger, *time.Time) {
	t.Helper()
	l := New("b")
	now := time.Date(2026, 11, 12, 10, 0, 0, 0, bankZone)
	l.SetClock(func() time.Time { return now })
	l.Open("acct-a", "Asha", 1_000_000) // ₹10,000
	return l, &now
}

func sum(l *Ledger) (total int64) {
	for _, e := range l.Entries() {
		total += e.Delta
	}
	return total
}

func TestATopUpMovesMoneyIntoLiteUpToItsCap(t *testing.T) {
	l, _ := liteLedger(t)
	if bal, code := l.LiteTopUp("t1", "acct-a", 150000); code != ok || bal != 150000 {
		t.Fatalf("top-up: %v %d", code, bal)
	}
	if bal, code := l.LiteTopUp("t1", "acct-a", 150000); code != ok || bal != 150000 {
		t.Fatalf("a repeat moves nothing more: %v %d", code, bal)
	}
	if _, code := l.LiteTopUp("t2", "acct-a", 50001); code != limit {
		t.Fatalf("over ₹2,000 in Lite: %v", code)
	}
	if bal, code := l.LiteTopUp("t3", "acct-a", 50000); code != ok || bal != LiteMaxBalance {
		t.Fatalf("exactly to the cap: %v %d", code, bal)
	}
	if b, _, _ := l.Balance("acct-a"); b != 1_000_000-LiteMaxBalance {
		t.Fatalf("the account gave %d", 1_000_000-b)
	}
	if s := sum(l); s != 0 {
		t.Fatalf("the journal must still sum to zero, got %d", s)
	}
	l.Open("poor", "P", 100)
	if _, code := l.LiteTopUp("t4", "poor", 500); code != noFunds {
		t.Fatalf("a top-up larger than the account: %v", code)
	}
}

func TestALitePaymentNeedsNoPINButKeepsEveryLimit(t *testing.T) {
	l, now := liteLedger(t)
	if _, code := l.HoldLite("p0", "acct-a", 100); code != noFunds {
		t.Fatalf("Lite never topped up: %v", code)
	}
	l.LiteTopUp("t1", "acct-a", LiteMaxBalance)
	if _, code := l.HoldLite("p1", "acct-a", LiteMaxPayment+1); code != limit {
		t.Fatalf("over ₹500 in one payment: %v", code)
	}
	ref, code := l.HoldLite("p2", "acct-a", LiteMaxPayment)
	if code != ok {
		t.Fatalf("₹500: %v", code)
	}
	if again, _ := l.HoldLite("p2", "acct-a", LiteMaxPayment); again != ref {
		t.Fatal("a repeated debit must return the same hold")
	}
	if l.Capture(ref) != ok {
		t.Fatal("capture")
	}
	if b, _, _ := l.Balance("acct-a"); b != 1_000_000-LiteMaxBalance {
		t.Fatalf("a Lite payment must not touch the account: %d", b)
	}
	if bal, spent, _ := l.LiteBalance("acct-a"); bal != LiteMaxBalance-LiteMaxPayment || spent != LiteMaxPayment {
		t.Fatalf("after one payment: balance %d spent %d", bal, spent)
	}
	// Spend the rest, top up, and reach the daily limit of ₹4,000.
	for i, amt := range []int64{50000, 50000, 50000} {
		r, c := l.HoldLite("q"+string(rune('a'+i)), "acct-a", amt)
		if c != ok || l.Capture(r) != ok {
			t.Fatalf("payment %d: %v", i, c)
		}
	}
	l.LiteTopUp("t2", "acct-a", LiteMaxBalance)
	for i := 0; i < 4; i++ {
		r, c := l.HoldLite("r"+string(rune('a'+i)), "acct-a", 50000)
		if c != ok || l.Capture(r) != ok {
			t.Fatalf("second round %d: %v", i, c)
		}
	}
	if _, code := l.HoldLite("over", "acct-a", 1); code != limit {
		t.Fatalf("past ₹4,000 in a day: %v", code)
	}
	*now = now.Add(24 * time.Hour) // a new bank day
	if _, code := l.HoldLite("tomorrow", "acct-a", 100); code != noFunds {
		t.Fatalf("a new day resets the limit, and the balance is now what decides: %v", code)
	}
	if s := sum(l); s != 0 {
		t.Fatalf("journal sum %d", s)
	}
}

func TestAReleasedLitePaymentGivesBackBalanceAndLimit(t *testing.T) {
	l, _ := liteLedger(t)
	l.LiteTopUp("t1", "acct-a", 100000)
	ref, _ := l.HoldLite("p1", "acct-a", 40000)
	if bal, spent, _ := l.LiteBalance("acct-a"); bal != 60000 || spent != 40000 {
		t.Fatalf("while held: %d %d", bal, spent)
	}
	l.Release(ref)
	if bal, spent, _ := l.LiteBalance("acct-a"); bal != 100000 || spent != 0 {
		t.Fatalf("after release: %d %d", bal, spent)
	}
}

func TestWithdrawingReturnsWhatIsNotOnHold(t *testing.T) {
	l, _ := liteLedger(t)
	l.LiteTopUp("t1", "acct-a", 100000)
	l.HoldLite("p1", "acct-a", 30000) // a payment still in flight
	moved, code := l.LiteWithdraw("w1", "acct-a")
	if code != ok || moved != 70000 {
		t.Fatalf("withdraw: %v %d", code, moved)
	}
	if again, _ := l.LiteWithdraw("w1", "acct-a"); again != 70000 {
		t.Fatal("a repeated withdrawal moves nothing more")
	}
	if b, _, _ := l.Balance("acct-a"); b != 1_000_000-30000 {
		t.Fatalf("the account has %d", b)
	}
	if s := sum(l); s != 0 {
		t.Fatalf("journal sum %d", s)
	}
}

func TestABlockedAccountCannotSpendThroughLite(t *testing.T) {
	l, _ := liteLedger(t)
	l.LiteTopUp("t1", "acct-a", 100000)
	for i := 0; i < MaxPINAttempts; i++ {
		l.RecordBadPIN("acct-a")
	}
	if _, code := l.HoldLite("p1", "acct-a", 100); code != openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED {
		t.Fatalf("blocked: %v", code)
	}
}
