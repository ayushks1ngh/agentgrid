package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var t0 = time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)

type fakeReporter struct {
	entries map[string][]BankEntry
	err     error
}

func (f *fakeReporter) Report(_ context.Context, bank string, from, to time.Time) ([]BankEntry, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []BankEntry
	for _, e := range f.entries[bank] {
		if !e.FirstSeen.Before(from) && e.FirstSeen.Before(to) {
			out = append(out, e)
		}
	}
	return out, nil
}

type fakeResumer struct{ called []string }

func (f *fakeResumer) Resume(_ context.Context, id string) error {
	f.called = append(f.called, id)
	return nil
}

type env struct {
	r    *Reconciler
	proj *Projection
	rep  *fakeReporter
	res  *fakeResumer
	st   *MemoryStore
	now  time.Time
}

func newEnv() *env {
	e := &env{proj: NewProjection(), rep: &fakeReporter{entries: map[string][]BankEntry{}}, res: &fakeResumer{}, st: NewMemoryStore(), now: t0.Add(3 * time.Hour)}
	e.r = New(Config{Grace: time.Hour, Banks: []string{"A", "B"}}, e.proj, e.rep, e.st, e.res, func() time.Time { return e.now })
	return e
}

func (e *env) event(id string, seq int64, to openupiv1.TxnState, amt int64, at time.Time) {
	b, _ := proto.Marshal(&openupiv1.TxnEvent{
		TxnId: id, Seq: seq, To: to, At: timestamppb.New(at), RemitterBank: "A", BeneficiaryBank: "B",
		Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"},
	})
	e.proj.Handle(context.Background(), eventbus.Message{Value: b})
}

func (e *env) bank(bank string, en BankEntry) {
	if en.FirstSeen.IsZero() {
		en.FirstSeen = t0
	}
	e.rep.entries[bank] = append(e.rep.entries[bank], en)
}

func (e *env) run(t *testing.T) Summary {
	t.Helper()
	s, err := e.r.Run(context.Background(), t0.Add(-time.Hour), t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) kinds(t *testing.T) []string {
	t.Helper()
	open, _ := e.st.List(context.Background(), StatusOpen)
	var out []string
	for _, x := range open {
		out = append(out, string(x.Kind)+"@"+x.Bank)
	}
	sort.Strings(out)
	return out
}

func eq(t *testing.T, got []string, want ...string) {
	t.Helper()
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

const (
	sOK   = openupiv1.TxnState_TXN_STATE_SUCCESS
	sFail = openupiv1.TxnState_TXN_STATE_FAILED
	sRev  = openupiv1.TxnState_TXN_STATE_REVERSED
	sDeem = openupiv1.TxnState_TXN_STATE_DEEMED
)

func TestEverythingMatches(t *testing.T) {
	e := newEnv()
	e.event("t1", 5, sOK, 100, t0)
	e.bank("A", BankEntry{TxnID: "t1", HoldPlaced: true, Captured: true, HoldMinor: 100})
	e.bank("B", BankEntry{TxnID: "t1", CreditPosted: true, CreditMinor: 100})
	e.event("t2", 3, sRev, 50, t0)
	e.bank("A", BankEntry{TxnID: "t2", HoldPlaced: true, Reversed: true, HoldMinor: 50})
	e.event("t3", 1, openupiv1.TxnState_TXN_STATE_DECLINED, 70, t0)

	s := e.run(t)
	if s.Checked != 3 || s.Matched != 3 || s.Exceptions != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestSuccessWithoutCapture(t *testing.T) {
	e := newEnv()
	e.event("t1", 5, sOK, 100, t0)
	e.bank("A", BankEntry{TxnID: "t1", HoldPlaced: true, HoldMinor: 100}) // never captured
	e.bank("B", BankEntry{TxnID: "t1", CreditPosted: true, CreditMinor: 100})
	e.run(t)
	eq(t, e.kinds(t), "MISSING_CAPTURE@A")
}

func TestSuccessWithoutCredit(t *testing.T) {
	e := newEnv()
	e.event("t1", 5, sOK, 100, t0)
	e.bank("A", BankEntry{TxnID: "t1", HoldPlaced: true, Captured: true, HoldMinor: 100})
	e.run(t)
	eq(t, e.kinds(t), "MISSING_CREDIT@B")
}

func TestAmountMismatch(t *testing.T) {
	e := newEnv()
	e.event("t1", 5, sOK, 100, t0)
	e.bank("A", BankEntry{TxnID: "t1", HoldPlaced: true, Captured: true, HoldMinor: 100})
	e.bank("B", BankEntry{TxnID: "t1", CreditPosted: true, CreditMinor: 110})
	e.run(t)
	eq(t, e.kinds(t), "AMOUNT_MISMATCH@B")
}

func TestFailedButMoneyMoved(t *testing.T) {
	e := newEnv()
	e.event("credit", 4, sRev, 100, t0)
	e.bank("A", BankEntry{TxnID: "credit", HoldPlaced: true, Reversed: true, HoldMinor: 100})
	e.bank("B", BankEntry{TxnID: "credit", CreditPosted: true, CreditMinor: 100})

	e.event("hold", 4, sFail, 100, t0)
	e.bank("A", BankEntry{TxnID: "hold", HoldPlaced: true, HoldMinor: 100})

	e.event("debit", 4, sFail, 100, t0)
	e.bank("A", BankEntry{TxnID: "debit", HoldPlaced: true, Captured: true, HoldMinor: 100})

	e.run(t)
	eq(t, e.kinds(t), "CREDIT_ON_FAILED@B", "HOLD_LEFT_OPEN@A", "DEBIT_ON_FAILED@A")

	by := map[Kind]Action{}
	open, _ := e.st.List(context.Background(), StatusOpen)
	for _, x := range open {
		by[x.Kind] = x.Action
	}
	if by[KindCreditOnFailed] != ActionReverseCredit || by[KindHoldLeftOpen] != ActionReleaseHold || by[KindDebitOnFailed] != ActionRefundPayer {
		t.Fatalf("actions: %v", by)
	}
}

func TestUnfinishedTransactionsWaitForTheGracePeriod(t *testing.T) {
	e := newEnv()
	e.event("t1", 3, sDeem, 100, t0)
	e.now = t0.Add(30 * time.Minute) // inside the grace period
	e.run(t)
	eq(t, e.kinds(t))

	e.now = t0.Add(2 * time.Hour)
	e.run(t)
	eq(t, e.kinds(t), "DEEMED_UNRESOLVED@A")

	e.event("t2", 3, openupiv1.TxnState_TXN_STATE_CAPTURED, 100, t0)
	e.run(t)
	eq(t, e.kinds(t), "DEEMED_UNRESOLVED@A", "STUCK@A")
}

func TestOrphanAtBank(t *testing.T) {
	e := newEnv()
	e.bank("B", BankEntry{TxnID: "mystery", CreditPosted: true, CreditMinor: 999})
	e.run(t)
	eq(t, e.kinds(t), "ORPHAN_AT_BANK@B")
	open, _ := e.st.List(context.Background(), StatusOpen)
	if open[0].Amount != 999 || open[0].Action != ActionInvestigate {
		t.Fatalf("%+v", open[0])
	}
}

func TestRerunUpdatesInsteadOfDuplicatingAndClearsWhatIsFixed(t *testing.T) {
	e := newEnv()
	e.event("t1", 3, sDeem, 100, t0)
	e.now = t0.Add(2 * time.Hour)
	e.run(t)
	first, _ := e.st.List(context.Background(), StatusOpen)

	e.now = e.now.Add(time.Hour)
	e.run(t)
	again, _ := e.st.List(context.Background(), StatusOpen)
	if len(again) != 1 || !again[0].OpenedAt.Equal(first[0].OpenedAt) {
		t.Fatalf("a re-run must update the same exception: %+v", again)
	}

	// The switch finishes the payment.
	e.event("t1", 7, sOK, 100, t0.Add(10*time.Minute))
	e.bank("A", BankEntry{TxnID: "t1", HoldPlaced: true, Captured: true, HoldMinor: 100})
	e.bank("B", BankEntry{TxnID: "t1", CreditPosted: true, CreditMinor: 100})
	s := e.run(t)
	if s.Cleared != 1 || s.Exceptions != 0 {
		t.Fatalf("%+v", s)
	}
	cleared, _, _ := e.st.Get(context.Background(), first[0].ID)
	if cleared.Status != StatusResolved || cleared.Note == "" {
		t.Fatalf("%+v", cleared)
	}
}

func TestAProjectionIgnoresOldAndDuplicateEvents(t *testing.T) {
	e := newEnv()
	e.event("t1", 5, sOK, 100, t0)
	e.event("t1", 3, sDeem, 100, t0) // arrives late
	e.event("t1", 5, sFail, 100, t0) // duplicate seq
	if v, _ := e.proj.Get("t1"); v.State != sOK {
		t.Fatalf("got %s", v.State)
	}
}

func TestAutoResolveResumesOnlyWhatTheSwitchCanFinish(t *testing.T) {
	e := newEnv()
	e.event("deemed", 3, sDeem, 100, t0)
	e.event("credit", 4, sRev, 100, t0)
	e.bank("B", BankEntry{TxnID: "credit", CreditPosted: true, CreditMinor: 100})
	e.now = t0.Add(2 * time.Hour)
	e.run(t)

	n, err := e.r.AutoResolve(context.Background())
	if err != nil || n != 1 || len(e.res.called) != 1 || e.res.called[0] != "deemed" {
		t.Fatalf("attempted %d, called %v, err %v", n, e.res.called, err)
	}
}

func TestAReportFailureStopsTheRun(t *testing.T) {
	e := newEnv()
	e.event("t1", 5, sOK, 100, t0)
	e.rep.err = errors.New("bank unreachable")
	if _, err := e.r.Run(context.Background(), t0.Add(-time.Hour), t0.Add(time.Hour)); err == nil {
		t.Fatal("a run without a bank's report must not pretend everything matched")
	}
	eq(t, e.kinds(t))
}
