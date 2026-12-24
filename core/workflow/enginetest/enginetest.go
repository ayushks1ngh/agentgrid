// Package enginetest is the contract every workflow.Engine must meet. It runs
// against real time with short durations, so the same suite exercises the
// in-process engine and the Temporal adapter against a real server.
package enginetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/core/workflow"
)

// Fast is the retry policy for an engine that keeps time in the process.
var Fast = workflow.RecoveryPolicy{
	FirstRetry: 20 * time.Millisecond, MaxRetry: 80 * time.Millisecond,
	GiveUpAfter: 1500 * time.Millisecond, SlowRetry: 150 * time.Millisecond, MaxLife: time.Minute,
}

// Slow is the retry policy for an engine backed by a server. Temporal's timers
// have about a second of granularity and every step costs a round trip, so a
// delay of tens of milliseconds is not something it can honour; the suite checks
// the same behaviour on a time scale the engine can meet.
var Slow = workflow.RecoveryPolicy{
	FirstRetry: 100 * time.Millisecond, MaxRetry: 500 * time.Millisecond,
	GiveUpAfter: 6 * time.Second, SlowRetry: time.Second, MaxLife: 2 * time.Minute,
}

// New builds an engine with the given policy.
type New func(t *testing.T, p workflow.RecoveryPolicy) workflow.Engine

var counter atomic.Int64

// uid makes an id that cannot collide with another test's, because a real
// server remembers workflow ids.
func uid(base string) string {
	return fmt.Sprintf("%s-%d-%d", base, time.Now().UnixNano(), counter.Add(1))
}

func serve(t *testing.T, e workflow.Engine, h workflow.Handlers) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx, h) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after its context ended")
		}
	})
}

func eventually(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("within %s: %s", within, what)
}

func never(t *testing.T, during time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(during)
	for time.Now().Before(deadline) {
		if cond() {
			t.Fatalf("%s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type seen struct {
	mu  sync.Mutex
	ids []string
}

func (s *seen) add(id string) { s.mu.Lock(); s.ids = append(s.ids, id); s.mu.Unlock() }
func (s *seen) count(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, x := range s.ids {
		if x == id {
			n++
		}
	}
	return n
}

// Run runs the contract with the given retry policy.
func Run(t *testing.T, newEngine New, policy workflow.RecoveryPolicy) {
	ctx := context.Background()
	// Waits are scaled to the policy, so a slower engine is given proportionate time.
	settle := 4*policy.GiveUpAfter + 5*time.Second

	t.Run("a watched dispute is escalated once, at its due time", func(t *testing.T) {
		e := newEngine(t, policy)
		var esc seen
		serve(t, e, workflow.Handlers{EscalateDispute: func(_ context.Context, id string) error { esc.add(id); return nil }})
		id := uid("d")
		start := time.Now()
		if err := e.WatchDispute(ctx, id, start.Add(600*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		never(t, 400*time.Millisecond, "escalated before its due time", func() bool { return esc.count(id) > 0 })
		eventually(t, 5*time.Second, "never escalated", func() bool { return esc.count(id) == 1 })
		never(t, 700*time.Millisecond, "escalated more than once", func() bool { return esc.count(id) > 1 })
	})

	t.Run("watching again moves the timer", func(t *testing.T) {
		e := newEngine(t, policy)
		var esc seen
		serve(t, e, workflow.Handlers{EscalateDispute: func(_ context.Context, id string) error { esc.add(id); return nil }})
		id := uid("d")
		e.WatchDispute(ctx, id, time.Now().Add(700*time.Millisecond))
		time.Sleep(150 * time.Millisecond)
		e.WatchDispute(ctx, id, time.Now().Add(2500*time.Millisecond)) // a later stage
		never(t, 1500*time.Millisecond, "escalated at the first due time after it was moved", func() bool { return esc.count(id) > 0 })
		eventually(t, 6*time.Second, "never escalated at the new due time", func() bool { return esc.count(id) == 1 })
	})

	t.Run("an unwatched dispute is never escalated", func(t *testing.T) {
		e := newEngine(t, policy)
		var esc seen
		serve(t, e, workflow.Handlers{EscalateDispute: func(_ context.Context, id string) error { esc.add(id); return nil }})
		id := uid("d")
		e.WatchDispute(ctx, id, time.Now().Add(700*time.Millisecond))
		time.Sleep(100 * time.Millisecond)
		if err := e.UnwatchDispute(ctx, id); err != nil {
			t.Fatal(err)
		}
		never(t, 1500*time.Millisecond, "escalated after being unwatched", func() bool { return esc.count(id) > 0 })
		if err := e.UnwatchDispute(ctx, uid("nobody")); err != nil {
			t.Fatalf("unwatching a dispute that is not watched: %v", err)
		}
	})

	t.Run("a due time in the past escalates promptly", func(t *testing.T) {
		e := newEngine(t, policy)
		var esc seen
		serve(t, e, workflow.Handlers{EscalateDispute: func(_ context.Context, id string) error { esc.add(id); return nil }})
		id := uid("d")
		e.WatchDispute(ctx, id, time.Now().Add(-time.Hour))
		eventually(t, 5*time.Second, "an overdue dispute was not escalated", func() bool { return esc.count(id) == 1 })
	})

	t.Run("a failing escalation is retried until it works, and counts once", func(t *testing.T) {
		e := newEngine(t, policy)
		var calls, ok atomic.Int32
		serve(t, e, workflow.Handlers{EscalateDispute: func(context.Context, string) error {
			if calls.Add(1) < 3 {
				return errors.New("store unavailable")
			}
			ok.Add(1)
			return nil
		}})
		e.WatchDispute(ctx, uid("d"), time.Now())
		eventually(t, 10*time.Second, "never succeeded", func() bool { return ok.Load() == 1 })
		never(t, 600*time.Millisecond, "ran again after it succeeded", func() bool { return ok.Load() > 1 })
	})

	t.Run("a stuck payment is retried until it resolves, then left alone", func(t *testing.T) {
		e := newEngine(t, policy)
		var calls atomic.Int32
		var gaveUp atomic.Int32
		serve(t, e, workflow.Handlers{
			ResumeTxn: func(context.Context, string) (bool, error) {
				if calls.Add(1) <= 3 {
					return false, errors.New("bank not answering")
				}
				return true, nil
			},
			GiveUpTxn: func(context.Context, string, string) error { gaveUp.Add(1); return nil },
		})
		if err := e.RecoverTxn(ctx, uid("t")); err != nil {
			t.Fatal(err)
		}
		eventually(t, settle, "never resolved", func() bool { return calls.Load() >= 4 })
		time.Sleep(3 * policy.MaxRetry)
		if n := calls.Load(); n != 4 {
			t.Fatalf("%d attempts; it should stop at the 4th, which resolved", n)
		}
		if gaveUp.Load() != 0 {
			t.Fatal("gave up on a payment that resolved quickly")
		}
	})

	t.Run("recovering the same payment twice runs one loop", func(t *testing.T) {
		e := newEngine(t, policy)
		var inflight, maxInflight, calls atomic.Int32
		serve(t, e, workflow.Handlers{ResumeTxn: func(context.Context, string) (bool, error) {
			n := inflight.Add(1)
			for {
				m := maxInflight.Load()
				if n <= m || maxInflight.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(60 * time.Millisecond)
			inflight.Add(-1)
			return calls.Add(1) >= 3, nil
		}})
		id := uid("t")
		e.RecoverTxn(ctx, id)
		e.RecoverTxn(ctx, id)
		e.RecoverTxn(ctx, id)
		eventually(t, settle, "never resolved", func() bool { return calls.Load() >= 3 })
		time.Sleep(3 * policy.MaxRetry)
		if maxInflight.Load() != 1 {
			t.Fatalf("%d attempts ran at once for one payment", maxInflight.Load())
		}
		if calls.Load() != 3 {
			t.Fatalf("%d attempts; three duplicate starts must behave as one", calls.Load())
		}
	})

	t.Run("a payment that stays unresolved raises one exception and keeps being retried", func(t *testing.T) {
		e := newEngine(t, policy)
		var calls, gaveUp atomic.Int32
		var reason atomic.Value
		var resolve atomic.Bool
		serve(t, e, workflow.Handlers{
			ResumeTxn: func(context.Context, string) (bool, error) {
				calls.Add(1)
				if resolve.Load() {
					return true, nil
				}
				return false, errors.New("the bank has no record of this hold")
			},
			GiveUpTxn: func(_ context.Context, _ string, r string) error { gaveUp.Add(1); reason.Store(r); return nil },
		})
		e.RecoverTxn(ctx, uid("t"))
		eventually(t, settle, "never gave up", func() bool { return gaveUp.Load() == 1 })
		if r, _ := reason.Load().(string); !strings.Contains(r, "no record of this hold") {
			t.Fatalf("the exception does not say why: %q", r)
		}
		at := calls.Load()
		eventually(t, settle, "stopped retrying after giving up", func() bool { return calls.Load() > at+1 })
		never(t, 2*policy.SlowRetry+600*time.Millisecond, "raised the exception more than once", func() bool { return gaveUp.Load() > 1 })
		// A person fixes the bank; the payment still finishes.
		resolve.Store(true)
		now := calls.Load()
		eventually(t, settle, "kept retrying but never saw the fix", func() bool { return calls.Load() > now })
		time.Sleep(2*policy.SlowRetry + 600*time.Millisecond)
		after := calls.Load()
		time.Sleep(2*policy.SlowRetry + 600*time.Millisecond)
		if calls.Load() != after {
			t.Fatal("still retrying after the payment resolved")
		}
	})

	t.Run("many stuck payments resolve concurrently", func(t *testing.T) {
		e := newEngine(t, policy)
		const n = 150
		var done atomic.Int32
		serve(t, e, workflow.Handlers{ResumeTxn: func(context.Context, string) (bool, error) {
			time.Sleep(40 * time.Millisecond) // sequentially this would take 6s
			done.Add(1)
			return true, nil
		}})
		start := time.Now()
		for i := 0; i < n; i++ {
			if err := e.RecoverTxn(ctx, uid("t")); err != nil {
				t.Fatal(err)
			}
		}
		eventually(t, 20*time.Second, "not all resolved", func() bool { return done.Load() == n })
		t.Logf("%d payments resolved in %s", n, time.Since(start).Round(time.Millisecond))
	})

	t.Run("a periodic job runs repeatedly and stops when the engine stops", func(t *testing.T) {
		e := newEngine(t, policy)
		var runs atomic.Int32
		name := uid("job")
		ctxRun, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.Run(ctxRun, workflow.Handlers{Job: func(_ context.Context, n string) error {
				if n == name {
					runs.Add(1)
				}
				return nil
			}})
		}()
		// One second: a real server refuses a shorter schedule interval.
		if err := e.Every(ctx, name, time.Second); err != nil {
			t.Fatal(err)
		}
		eventually(t, 20*time.Second, "the job did not run three times", func() bool { return runs.Load() >= 3 })
		cancel()
		<-done
	})
}
