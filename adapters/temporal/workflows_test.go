package temporal

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corewf "github.com/ayushks1ngh/npci/core/workflow"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// These tests run the workflows in Temporal's test environment, where time is
// skipped: a 48-hour timer takes milliseconds, and the clock inside the
// workflow is exact.

var t0 = time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)

func newEnv(t *testing.T) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	env.SetStartTime(t0)
	env.RegisterWorkflowWithOptions(DisputeSLA, workflow.RegisterOptions{Name: DisputeSLAName})
	env.RegisterWorkflowWithOptions(TxnRecovery, workflow.RegisterOptions{Name: TxnRecoveryName})
	env.RegisterWorkflowWithOptions(RunJob, workflow.RegisterOptions{Name: RunJobName})
	// Registered with the real signatures: the test environment checks that a
	// mock's return function matches them.
	env.RegisterActivityWithOptions(func(context.Context, string) error { return nil }, activity.RegisterOptions{Name: actEscalate})
	env.RegisterActivityWithOptions(func(context.Context, string, string) error { return nil }, activity.RegisterOptions{Name: actGiveUp})
	env.RegisterActivityWithOptions(func(context.Context, string) error { return nil }, activity.RegisterOptions{Name: actJob})
	env.RegisterActivityWithOptions(func(context.Context, string) (ResumeResult, error) { return ResumeResult{}, nil }, activity.RegisterOptions{Name: actResume})
	return env
}

type calls struct {
	mu sync.Mutex
	at []time.Time
}

func (c *calls) add(t time.Time) { c.mu.Lock(); c.at = append(c.at, t); c.mu.Unlock() }
func (c *calls) n() int          { c.mu.Lock(); defer c.mu.Unlock(); return len(c.at) }

// escalations wires the escalate activity to record when it ran.
func escalations(env *testsuite.TestWorkflowEnvironment, fail int) *calls {
	c := &calls{}
	env.OnActivity(actEscalate, mock.Anything, mock.Anything).Return(func(_ context.Context, id string) error {
		c.add(env.Now())
		if c.n() <= fail {
			return errors.New("store unavailable")
		}
		return nil
	})
	return c
}

func at(env *testsuite.TestWorkflowEnvironment, d time.Duration, f func()) {
	env.RegisterDelayedCallback(f, d)
}

func TestDisputeSLAEscalatesOnceAtTheDueTime(t *testing.T) {
	env := newEnv(t)
	esc := escalations(env, 0)
	due := t0.Add(48 * time.Hour)
	at(env, 48*time.Hour-time.Minute, func() {
		if esc.n() != 0 {
			t.Error("escalated before the due time")
		}
	})
	at(env, 48*time.Hour+time.Minute, func() {
		if esc.n() != 1 {
			t.Errorf("%d escalations after the due time, want 1", esc.n())
		}
		env.SignalWorkflow(signalClose, nil)
	})
	env.ExecuteWorkflow(DisputeSLA, DisputeSLAInput{ID: "D1", Due: due})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("completed=%v err=%v", env.IsWorkflowCompleted(), env.GetWorkflowError())
	}
	if got := esc.at[0]; got.Before(due) || got.After(due.Add(time.Second)) {
		t.Fatalf("escalated at %s, due %s", got, due)
	}
}

func TestARearmSignalMovesTheTimer(t *testing.T) {
	env := newEnv(t)
	esc := escalations(env, 0)
	at(env, 10*time.Hour, func() { env.SignalWorkflow(signalRearm, t0.Add(96*time.Hour)) }) // a later stage
	at(env, 60*time.Hour, func() {
		if esc.n() != 0 {
			t.Error("escalated at the first due time after the timer was moved")
		}
	})
	at(env, 97*time.Hour, func() {
		if esc.n() != 1 {
			t.Errorf("%d escalations at the new due time, want 1", esc.n())
		}
		env.SignalWorkflow(signalClose, nil)
	})
	env.ExecuteWorkflow(DisputeSLA, DisputeSLAInput{ID: "D1", Due: t0.Add(48 * time.Hour)})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("completed=%v err=%v", env.IsWorkflowCompleted(), env.GetWorkflowError())
	}
}

func TestClosingBeforeTheDueTimeMeansNoEscalation(t *testing.T) {
	env := newEnv(t)
	esc := escalations(env, 0)
	at(env, time.Hour, func() { env.SignalWorkflow(signalClose, nil) })
	env.ExecuteWorkflow(DisputeSLA, DisputeSLAInput{ID: "D1", Due: t0.Add(48 * time.Hour)})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil || esc.n() != 0 {
		t.Fatalf("completed=%v err=%v escalations=%d", env.IsWorkflowCompleted(), env.GetWorkflowError(), esc.n())
	}
}

func TestADueTimeInThePastEscalatesAtOnce(t *testing.T) {
	env := newEnv(t)
	esc := escalations(env, 0)
	at(env, time.Minute, func() { env.SignalWorkflow(signalClose, nil) })
	env.ExecuteWorkflow(DisputeSLA, DisputeSLAInput{ID: "D1", Due: t0.Add(-time.Hour)})
	if esc.n() != 1 || esc.at[0].Sub(t0) > time.Second {
		t.Fatalf("escalations %v", esc.at)
	}
}

func TestAFailingEscalationIsRetriedUntilItWorks(t *testing.T) {
	env := newEnv(t)
	esc := escalations(env, 2)
	at(env, 5*time.Minute, func() { env.SignalWorkflow(signalClose, nil) })
	env.ExecuteWorkflow(DisputeSLA, DisputeSLAInput{ID: "D1", Due: t0})
	if esc.n() != 3 || env.GetWorkflowError() != nil {
		t.Fatalf("attempts %d, err %v", esc.n(), env.GetWorkflowError())
	}
}

func TestANewStageAfterAnEscalationCanEscalateAgain(t *testing.T) {
	env := newEnv(t)
	esc := escalations(env, 0)
	at(env, 3*time.Hour, func() { env.SignalWorkflow(signalRearm, t0.Add(10*time.Hour)) })
	at(env, 11*time.Hour, func() { env.SignalWorkflow(signalClose, nil) })
	env.ExecuteWorkflow(DisputeSLA, DisputeSLAInput{ID: "D1", Due: t0.Add(time.Hour)})
	if esc.n() != 2 {
		t.Fatalf("%d escalations: one for each stage was expected (the service makes a repeat harmless)", esc.n())
	}
}

func TestADisputeNeverClosedStillEndsAfterItsLifetime(t *testing.T) {
	env := newEnv(t)
	escalations(env, 0)
	env.ExecuteWorkflow(DisputeSLA, DisputeSLAInput{ID: "D1", Due: t0.Add(time.Hour)})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("completed=%v err=%v", env.IsWorkflowCompleted(), env.GetWorkflowError())
	}
	if elapsed := env.Now().Sub(t0); elapsed < disputeLife {
		t.Fatalf("ended after %s, before its %s lifetime", elapsed, disputeLife)
	}
}

// resumes wires the resume activity to a script and records when it ran.
func resumes(env *testsuite.TestWorkflowEnvironment, script func(n int) (ResumeResult, error)) *calls {
	c := &calls{}
	env.OnActivity(actResume, mock.Anything, mock.Anything).Return(func(_ context.Context, id string) (ResumeResult, error) {
		c.add(env.Now())
		return script(c.n())
	})
	return c
}

func TestRecoveryRetriesWithDoublingBackoffUntilResolved(t *testing.T) {
	env := newEnv(t)
	r := resumes(env, func(n int) (ResumeResult, error) {
		if n <= 3 {
			return ResumeResult{Err: "bank not answering"}, nil
		}
		return ResumeResult{Done: true}, nil
	})
	gave := &calls{}
	env.OnActivity(actGiveUp, mock.Anything, mock.Anything, mock.Anything).Return(func(_ context.Context, _, _ string) error { gave.add(env.Now()); return nil })
	env.ExecuteWorkflow(TxnRecovery, RecoveryInput{ID: "t1"})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("completed=%v err=%v", env.IsWorkflowCompleted(), env.GetWorkflowError())
	}
	if r.n() != 4 {
		t.Fatalf("%d attempts, want 4", r.n())
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}
	for i, w := range want {
		if gap := r.at[i+1].Sub(r.at[i]); gap != w {
			t.Fatalf("wait %d was %s, want %s", i+1, gap, w)
		}
	}
	if gave.n() != 0 {
		t.Fatal("gave up on a payment that resolved in seconds")
	}
}

func TestRecoveryGivesUpOnceThenKeepsTryingSlowlyAndStillFinishes(t *testing.T) {
	env := newEnv(t)
	fixedAfter := t0.Add(3 * time.Hour) // a person repairs the bank
	r := resumes(env, func(int) (ResumeResult, error) {
		if !env.Now().Before(fixedAfter) {
			return ResumeResult{Done: true}, nil
		}
		return ResumeResult{Err: "the bank has no record of this hold"}, nil
	})
	var reasons []string
	gave := &calls{}
	env.OnActivity(actGiveUp, mock.Anything, mock.Anything, mock.Anything).Return(func(_ context.Context, id, reason string) error {
		gave.add(env.Now())
		reasons = append(reasons, reason)
		return nil
	})
	env.ExecuteWorkflow(TxnRecovery, RecoveryInput{ID: "t1"})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("completed=%v err=%v", env.IsWorkflowCompleted(), env.GetWorkflowError())
	}
	if gave.n() != 1 {
		t.Fatalf("gave up %d times, want once", gave.n())
	}
	if d := gave.at[0].Sub(t0); d < 15*time.Minute || d > 25*time.Minute {
		t.Fatalf("gave up after %s, want about the 15 minute deadline", d)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "no record of this hold") {
		t.Fatalf("the exception does not say why: %v", reasons)
	}
	// After giving up it retried every 15 minutes until the fix, then stopped.
	last := r.at[len(r.at)-1]
	if last.Before(fixedAfter) {
		t.Fatalf("stopped retrying at %s, before the fix at %s", last, fixedAfter)
	}
	if last.Sub(fixedAfter) > 16*time.Minute {
		t.Fatalf("noticed the fix %s late", last.Sub(fixedAfter))
	}
}

func TestRecoveryGivesUpForGoodAfterItsLifetime(t *testing.T) {
	env := newEnv(t)
	resumes(env, func(int) (ResumeResult, error) { return ResumeResult{Err: "still stuck"}, nil })
	env.OnActivity(actGiveUp, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	env.ExecuteWorkflow(TxnRecovery, RecoveryInput{ID: "t1"})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("completed=%v err=%v", env.IsWorkflowCompleted(), env.GetWorkflowError())
	}
	if env.Now().Sub(t0) < 7*24*time.Hour {
		t.Fatalf("stopped after %s, before the 7 day lifetime", env.Now().Sub(t0))
	}
}

func TestAnActivityErrorIsTreatedAsNotResolvedYet(t *testing.T) {
	env := newEnv(t)
	r := resumes(env, func(n int) (ResumeResult, error) {
		if n == 1 {
			return ResumeResult{}, errors.New("worker crashed")
		}
		return ResumeResult{Done: true}, nil
	})
	env.ExecuteWorkflow(TxnRecovery, RecoveryInput{ID: "t1"})
	if r.n() != 2 || env.GetWorkflowError() != nil {
		t.Fatalf("attempts %d err %v", r.n(), env.GetWorkflowError())
	}
}

func TestRunJobRunsTheNamedJobOnce(t *testing.T) {
	env := newEnv(t)
	var got []string
	env.OnActivity(actJob, mock.Anything, mock.Anything).Return(func(_ context.Context, name string) error { got = append(got, name); return nil })
	env.ExecuteWorkflow(RunJob, "close-cycles")
	if env.GetWorkflowError() != nil || len(got) != 1 || got[0] != "close-cycles" {
		t.Fatalf("ran %v, err %v", got, env.GetWorkflowError())
	}
	env2 := newEnv(t)
	env2.OnActivity(actJob, mock.Anything, mock.Anything).Return(errors.New("boom"))
	env2.ExecuteWorkflow(RunJob, "close-cycles")
	if env2.GetWorkflowError() == nil {
		t.Fatal("a failed job did not fail its run")
	}
}

func TestTheRecoveryPolicyTravelsWithTheWorkflowInput(t *testing.T) {
	env := newEnv(t)
	r := resumes(env, func(n int) (ResumeResult, error) {
		if n < 3 {
			return ResumeResult{Err: "x"}, nil
		}
		return ResumeResult{Done: true}, nil
	})
	env.ExecuteWorkflow(TxnRecovery, RecoveryInput{ID: "t1", Policy: corewf.RecoveryPolicy{FirstRetry: 10 * time.Second}})
	if gap := r.at[1].Sub(r.at[0]); gap != 10*time.Second {
		t.Fatalf("first wait %s, want the policy's 10s", gap)
	}
}
