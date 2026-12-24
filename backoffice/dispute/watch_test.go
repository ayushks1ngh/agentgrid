package dispute

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
)

// fakeWatcher records the timers the service arms and cancels.
type fakeWatcher struct {
	mu      sync.Mutex
	due     map[string]time.Time
	armed   int
	cancels []string
	fail    error
}

func newWatcher() *fakeWatcher { return &fakeWatcher{due: map[string]time.Time{}} }

func (w *fakeWatcher) WatchDispute(_ context.Context, id string, due time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail != nil {
		return w.fail
	}
	w.due[id] = due
	w.armed++
	return nil
}

func (w *fakeWatcher) UnwatchDispute(_ context.Context, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail != nil {
		return w.fail
	}
	delete(w.due, id)
	w.cancels = append(w.cancels, id)
	return nil
}

func (w *fakeWatcher) watching(id string) (time.Time, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	d, ok := w.due[id]
	return d, ok
}

func watched(t *testing.T) (*env, *fakeWatcher) {
	t.Helper()
	e := newEnv()
	w := newWatcher()
	e.svc.SetWatcher(w, nil)
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	return e, w
}

func TestRaisingADisputeArmsItsTimerForTheStageDueTime(t *testing.T) {
	e, w := watched(t)
	d := e.raise(t, "t1", ReasonDebitedNotCredited)
	if due, ok := w.watching(d.ID); !ok || !due.Equal(t0.Add(48*time.Hour)) {
		t.Fatalf("armed for %v, %v", due, ok)
	}
	// Raising the same complaint again returns the open one and arms nothing new.
	armed := w.armed
	e.raise(t, "t1", ReasonDebitedNotCredited)
	if w.armed != armed {
		t.Fatalf("a repeat complaint armed %d more timers", w.armed-armed)
	}
}

func TestEveryWayADisputeEndsCancelsItsTimer(t *testing.T) {
	// Rejected.
	e, w := watched(t)
	d := e.raise(t, "t1", ReasonOther)
	e.svc.Triage(context.Background(), d.ID)
	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeReject, By: "checker"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.watching(d.ID); ok {
		t.Fatal("a rejected dispute still has a timer")
	}
	// Upheld with a settlement refund: complete at once.
	e, w = watched(t)
	e.exception("t1", reconciliation.KindMissingCredit)
	d = e.raise(t, "t1", ReasonDebitedNotCredited)
	e.svc.Triage(context.Background(), d.ID)
	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, Remedy: RemedySettlement, By: "checker"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.watching(d.ID); ok {
		t.Fatal("a refunded dispute still has a timer")
	}
}

func TestUpholdingForARemitterRefundMovesTheTimerToTheRefundDeadlineAndConfirmingEndsIt(t *testing.T) {
	e, w := watched(t)
	d := e.raise(t, "t1", ReasonWrongAmount)
	e.svc.Triage(context.Background(), d.ID)
	e.now = t0.Add(time.Hour)
	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, Remedy: RemedyRemitter, By: "checker"}); err != nil {
		t.Fatal(err)
	}
	if due, ok := w.watching(d.ID); !ok || !due.Equal(e.now.Add(24*time.Hour)) {
		t.Fatalf("timer %v %v; want the refund deadline %v", due, ok, e.now.Add(24*time.Hour))
	}
	if _, err := e.svc.ConfirmRefund(context.Background(), d.ID, "bank"); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.watching(d.ID); ok {
		t.Fatal("a refunded dispute still has a timer")
	}
}

func TestEscalateIsIdempotentAndAcceptsEarlyAndLateCalls(t *testing.T) {
	e, w := watched(t)
	d := e.raise(t, "t1", ReasonOther)
	ctx := context.Background()

	// Early: not due yet, so nothing happens and the timer is re-armed for the due time.
	e.now = t0.Add(time.Hour)
	armed := w.armed
	if esc, err := e.svc.Escalate(ctx, d.ID); err != nil || esc {
		t.Fatalf("early: %v %v", esc, err)
	}
	if w.armed != armed+1 {
		t.Fatal("an early call should re-arm the timer")
	}
	// On time.
	e.now = t0.Add(49 * time.Hour)
	if esc, err := e.svc.Escalate(ctx, d.ID); err != nil || !esc {
		t.Fatalf("due: %v %v", esc, err)
	}
	// Twice, and much later: still escalated exactly once.
	e.now = t0.Add(90 * time.Hour)
	if esc, _ := e.svc.Escalate(ctx, d.ID); esc {
		t.Fatal("escalated a second time")
	}
	got, _ := e.svc.Get(ctx, d.ID)
	n := 0
	for _, h := range got.History {
		if h.By == "sla" {
			n++
		}
	}
	if !got.Escalated || n != 1 {
		t.Fatalf("escalated=%v, %d SLA entries in the history", got.Escalated, n)
	}
	// An unknown dispute is not an error: it may have been removed.
	if esc, err := e.svc.Escalate(ctx, "D-nope"); esc || err != nil {
		t.Fatalf("unknown: %v %v", esc, err)
	}
}

func TestADisputeThatEndedIsNotEscalatedByAStaleTimer(t *testing.T) {
	e, _ := watched(t)
	d := e.raise(t, "t1", ReasonOther)
	e.svc.Triage(context.Background(), d.ID)
	e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeReject, By: "checker"})
	e.now = t0.Add(100 * time.Hour)
	if esc, _ := e.svc.Escalate(context.Background(), d.ID); esc {
		t.Fatal("a rejected dispute was escalated")
	}
}

func TestAFailingTimerNeverFailsTheDisputeAndIsReported(t *testing.T) {
	e, w := watched(t)
	w.fail = errors.New("engine down")
	var reported []string
	e.svc.SetWatcher(w, func(id string, err error) { reported = append(reported, id+": "+err.Error()) })
	d := e.raise(t, "t1", ReasonOther)
	if d.ID == "" || d.Status != StatusOpen {
		t.Fatalf("the dispute was not created: %+v", d)
	}
	if len(reported) != 1 {
		t.Fatalf("reported %v", reported)
	}
	// The periodic sweep is the safety net for the timer that was never armed.
	e.now = t0.Add(49 * time.Hour)
	done, err := e.svc.CheckSLAs(context.Background())
	if err != nil || len(done) != 1 || done[0].ID != d.ID {
		t.Fatalf("sweep: %v %v", done, err)
	}
}

func TestTheSweepDoesNotReArmTimers(t *testing.T) {
	e, w := watched(t)
	e.raise(t, "t1", ReasonOther)
	armed := w.armed
	for i := 0; i < 5; i++ {
		e.svc.CheckSLAs(context.Background())
	}
	if w.armed != armed {
		t.Fatalf("the sweep armed %d timers; it should only escalate", w.armed-armed)
	}
}

func TestRearmArmsEveryUnfinishedDisputeAndNoOthers(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	e.txn("t2", openupiv1.TxnState_TXN_STATE_SUCCESS, 600)
	e.txn("t3", openupiv1.TxnState_TXN_STATE_SUCCESS, 700)
	open := e.raise(t, "t1", ReasonOther)
	rejected := e.raise(t, "t2", ReasonOther)
	e.svc.Triage(context.Background(), rejected.ID)
	e.svc.Decide(context.Background(), rejected.ID, Decision{Outcome: OutcomeReject, By: "checker"})
	investigating := e.raise(t, "t3", ReasonOther)
	e.svc.Triage(context.Background(), investigating.ID)

	// A process starts with an engine that knows nothing: its timers were lost.
	w := newWatcher()
	e.svc.SetWatcher(w, nil)
	n, err := e.svc.Rearm(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("armed %d, err %v; want the two unfinished disputes", n, err)
	}
	for _, d := range []Dispute{open, investigating} {
		if due, ok := w.watching(d.ID); !ok || !due.Equal(d.DueAt) {
			t.Fatalf("%s armed for %v, %v; want its due time %v", d.ID, due, ok, d.DueAt)
		}
	}
	if _, ok := w.watching(rejected.ID); ok {
		t.Fatal("a finished dispute was armed")
	}
	// Without a watcher it does nothing and does not fail.
	e2 := newEnv()
	if n, err := e2.svc.Rearm(context.Background()); n != 0 || err != nil {
		t.Fatalf("no watcher: %d %v", n, err)
	}
}
