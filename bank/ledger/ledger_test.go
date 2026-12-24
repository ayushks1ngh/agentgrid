package ledger

import (
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

const (
	okc   = openupiv1.ResponseCode_RESPONSE_CODE_OK
	noMon = openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS
	gone  = openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED
)

func newLedger() *Ledger {
	l := New("T")
	l.Open("a", "Alice", 1000)
	l.Open("b", "Bob", 0)
	return l
}

func bal(t *testing.T, l *Ledger, ref string) (int64, int64) {
	t.Helper()
	b, h, err := l.Balance(ref)
	if err != nil {
		t.Fatal(err)
	}
	return b, h
}

func journalSum(l *Ledger) (sum int64) {
	for _, e := range l.Entries() {
		sum += e.Delta
	}
	return
}

func TestHoldThenCapture(t *testing.T) {
	l := newLedger()
	h, c := l.Hold("t1", "a", 400)
	if c != okc {
		t.Fatalf("hold: %s", c)
	}
	if b, held := bal(t, l, "a"); b != 1000 || held != 400 {
		t.Fatalf("after hold: %d/%d", b, held)
	}
	if l.Capture(h) != okc || l.Capture(h) != okc { // twice is harmless
		t.Fatal("capture")
	}
	if b, held := bal(t, l, "a"); b != 600 || held != 0 {
		t.Fatalf("after capture: %d/%d", b, held)
	}
	if journalSum(l) != 0 {
		t.Fatal("journal must sum to zero")
	}
}

func TestHoldIsIdempotentPerTxn(t *testing.T) {
	l := newLedger()
	h1, _ := l.Hold("t1", "a", 400)
	h2, c := l.Hold("t1", "a", 400)
	if c != okc || h1 != h2 {
		t.Fatalf("second hold: %s %s %s", h1, h2, c)
	}
	if _, held := bal(t, l, "a"); held != 400 {
		t.Fatalf("held twice: %d", held)
	}
}

func TestHoldsReduceWhatIsAvailable(t *testing.T) {
	l := newLedger()
	l.Hold("t1", "a", 700)
	if _, c := l.Hold("t2", "a", 400); c != noMon {
		t.Fatalf("got %s, want INSUFFICIENT_FUNDS", c)
	}
}

func TestReleaseFreesAHoldAndRefundsACapture(t *testing.T) {
	l := newLedger()
	h, _ := l.Hold("t1", "a", 400)
	if l.Release(h) != okc || l.Release(h) != okc {
		t.Fatal("release")
	}
	if b, held := bal(t, l, "a"); b != 1000 || held != 0 {
		t.Fatalf("after release: %d/%d", b, held)
	}

	h2, _ := l.Hold("t2", "a", 300)
	l.Capture(h2)
	if l.Release(h2) != okc {
		t.Fatal("refund")
	}
	if b, _ := bal(t, l, "a"); b != 1000 {
		t.Fatalf("after refund: %d", b)
	}
	if journalSum(l) != 0 {
		t.Fatal("journal must sum to zero")
	}
}

func TestCreditIsIdempotentPerTxn(t *testing.T) {
	l := newLedger()
	l.Credit("t1", "b", 250)
	if _, c := l.Credit("t1", "b", 250); c != okc {
		t.Fatal("second credit")
	}
	if b, _ := bal(t, l, "b"); b != 250 {
		t.Fatalf("credited twice: %d", b)
	}
}

func TestFenceRefusesLaterRequestsButKeepsEarlierOnes(t *testing.T) {
	l := newLedger()
	h, _ := l.Hold("held", "a", 100)
	l.Credit("credited", "b", 50)

	// Fencing a transaction that already progressed changes nothing.
	if st := l.Fence("held"); !st.HoldPlaced {
		t.Fatalf("existing hold must still show: %+v", st)
	}
	if st := l.Fence("credited"); !st.CreditPosted {
		t.Fatalf("existing credit must still show: %+v", st)
	}
	if l.Capture(h) != okc {
		t.Fatal("a fenced txn can still be captured")
	}

	// Fencing a transaction that has done nothing blocks it for good.
	if st := l.Fence("late"); st.HoldPlaced || st.CreditPosted {
		t.Fatalf("nothing happened yet: %+v", st)
	}
	if _, c := l.Hold("late", "a", 100); c != gone {
		t.Fatalf("late hold: %s", c)
	}
	if _, c := l.Credit("late", "b", 100); c != gone {
		t.Fatalf("late credit: %s", c)
	}
	if b, held := bal(t, l, "a"); held != 0 || b != 900 {
		t.Fatalf("a: %d/%d", b, held)
	}
}

func TestPINLockout(t *testing.T) {
	l := newLedger()
	for i := 1; i < MaxPINAttempts; i++ {
		if l.RecordBadPIN("a") {
			t.Fatalf("locked after %d", i)
		}
	}
	if !l.RecordBadPIN("a") {
		t.Fatal("must lock at the limit")
	}
	if _, c := l.Hold("t", "a", 1); c != openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED {
		t.Fatalf("got %s", c)
	}
}

func TestReportListsTransactionsInTheWindow(t *testing.T) {
	l := newLedger()
	clock := time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)
	l.SetClock(func() time.Time { return clock })

	h, _ := l.Hold("early", "a", 400)
	l.Capture(h)
	clock = clock.Add(time.Hour)
	l.Credit("late", "b", 90)
	l.Fence("only-fenced") // a fence is not a transaction
	l.Hold("held", "a", 100)

	all := l.Report(clock.Add(-2*time.Hour), clock.Add(time.Hour))
	if len(all) != 3 {
		t.Fatalf("got %d entries: %+v", len(all), all)
	}
	byID := map[string]ReportEntry{}
	for _, e := range all {
		byID[e.TxnID] = e
	}
	if e := byID["early"]; !e.HoldPlaced || !e.Captured || e.HoldMinor != 400 || e.CreditPosted {
		t.Fatalf("early: %+v", e)
	}
	if e := byID["late"]; !e.CreditPosted || e.CreditMinor != 90 || e.HoldPlaced {
		t.Fatalf("late: %+v", e)
	}
	// Half-open window: only what was first seen in [10:00, 11:00).
	first := l.Report(clock.Add(-time.Hour), clock)
	if len(first) != 1 || first[0].TxnID != "early" {
		t.Fatalf("window: %+v", first)
	}
}
