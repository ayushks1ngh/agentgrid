package temporal

import (
	"fmt"
	"time"

	corewf "github.com/ayushks1ngh/npci/core/workflow"
	"go.temporal.io/sdk/temporal"
	wf "go.temporal.io/sdk/workflow"
)

// Names are the registered names of the workflows, activities and signals.
// They are part of what running executions refer to, so they never change.
const (
	DisputeSLAName  = "DisputeSLA"
	TxnRecoveryName = "TxnRecovery"
	RunJobName      = "RunJob"

	actEscalate = "EscalateDispute"
	actResume   = "ResumeTxn"
	actGiveUp   = "GiveUpTxn"
	actJob      = "RunJobActivity"

	signalRearm = "rearm"
	signalClose = "close"
)

// Workflow code must be deterministic: no clocks, randomness, goroutines or I/O
// except through the SDK, and all real work in activities. Executions that are
// running replay their history against this code, so any change to the steps of
// a workflow must be guarded with wf.GetVersion. The golden histories in
// testdata are replayed by the tests to catch an accidental break.

// DisputeSLAInput starts a dispute's timer.
type DisputeSLAInput struct {
	ID  string
	Due time.Time
}

// disputeLife bounds a dispute workflow that is never closed.
const disputeLife = 90 * 24 * time.Hour

// DisputeSLA waits for a dispute's due time and escalates it once, unless it is
// closed first. A rearm signal moves the due time (a new stage); a close signal
// ends the workflow. The escalation is idempotent in the service, so a signal
// racing the timer cannot escalate twice.
func DisputeSLA(ctx wf.Context, in DisputeSLAInput) error {
	rearm := wf.GetSignalChannel(ctx, signalRearm)
	closed := wf.GetSignalChannel(ctx, signalClose)
	due := in.Due
	escalated := false
	lifeEnds := wf.Now(ctx).Add(disputeLife)

	for {
		timerCtx, cancel := wf.WithCancel(ctx)
		sel := wf.NewSelector(ctx)
		var fired, end, moved bool

		if !escalated {
			wait := due.Sub(wf.Now(ctx))
			if wait < 0 {
				wait = 0
			}
			sel.AddFuture(wf.NewTimer(timerCtx, wait), func(f wf.Future) {
				if f.Get(timerCtx, nil) == nil {
					fired = true
				}
			})
		}
		sel.AddFuture(wf.NewTimer(timerCtx, lifeEnds.Sub(wf.Now(ctx))), func(f wf.Future) {
			if f.Get(timerCtx, nil) == nil {
				end = true
			}
		})
		sel.AddReceive(rearm, func(c wf.ReceiveChannel, _ bool) {
			var t time.Time
			c.Receive(ctx, &t)
			// WatchDispute starts a new workflow with a rearm signal for the very
			// due time it was started with. That must change nothing: if the timer
			// had already fired, resetting here would escalate a second time.
			if !t.Equal(due) {
				due, escalated, moved = t, false, true
			}
		})
		sel.AddReceive(closed, func(c wf.ReceiveChannel, _ bool) {
			c.Receive(ctx, nil)
			end = true
		})
		sel.Select(ctx)
		cancel()

		switch {
		case end:
			return nil
		case moved:
			continue
		case fired:
			actx := wf.WithActivityOptions(ctx, wf.ActivityOptions{
				StartToCloseTimeout: 30 * time.Second,
				RetryPolicy: &temporal.RetryPolicy{
					InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute, // retried until it works
				},
			})
			if err := wf.ExecuteActivity(actx, actEscalate, in.ID).Get(ctx, nil); err != nil {
				return fmt.Errorf("escalating dispute %s: %w", in.ID, err)
			}
			escalated = true
		}
	}
}

// RecoveryInput starts the resolution of one stuck payment.
type RecoveryInput struct {
	ID     string
	Policy corewf.RecoveryPolicy
}

// ResumeResult is what the resume activity reports. A failure to resolve is a
// result, not an activity error, so the workflow's own backoff decides when to
// try again instead of the activity retry machinery.
type ResumeResult struct {
	Done bool
	Err  string
}

// TxnRecovery retries a stuck payment with exponential backoff until it is
// final. Past the policy's give-up time it raises one exception and carries on
// slowly, so a payment that a person fixes still finishes.
func TxnRecovery(ctx wf.Context, in RecoveryInput) error {
	p := in.Policy.Normalised()
	start := wf.Now(ctx)
	gaveUp := false

	resumeCtx := wf.WithActivityOptions(ctx, wf.ActivityOptions{
		StartToCloseTimeout: 60 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	giveUpCtx := wf.WithActivityOptions(ctx, wf.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	})

	for attempt := 1; ; attempt++ {
		var res ResumeResult
		if err := wf.ExecuteActivity(resumeCtx, actResume, in.ID).Get(ctx, &res); err != nil {
			res = ResumeResult{Err: err.Error()}
		}
		if res.Done {
			return nil
		}
		elapsed := wf.Now(ctx).Sub(start)
		if elapsed >= p.MaxLife {
			return nil
		}
		if !gaveUp && elapsed >= p.GiveUpAfter {
			reason := fmt.Sprintf("not resolved after %s", p.GiveUpAfter)
			if res.Err != "" {
				reason += ": " + res.Err
			}
			if err := wf.ExecuteActivity(giveUpCtx, actGiveUp, in.ID, reason).Get(ctx, nil); err != nil {
				return fmt.Errorf("raising attention for %s: %w", in.ID, err)
			}
			gaveUp = true
		}
		wait := p.Next(attempt)
		if gaveUp {
			wait = p.SlowRetry
		}
		if err := wf.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// RunJob is the action of a schedule: one run of a named periodic job. It does
// not retry: the schedule starts the next run on time anyway.
func RunJob(ctx wf.Context, job string) error {
	actx := wf.WithActivityOptions(ctx, wf.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	return wf.ExecuteActivity(actx, actJob, job).Get(ctx, nil)
}
