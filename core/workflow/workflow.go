// Package workflow is the Workflow port (ADR-005, ADR-020): the long-running
// work that must outlive a request and, with the right engine, a process.
//
// The port carries no engine types. Services supply the real work as Handlers;
// an Engine decides when, how often and how durably those handlers run. There
// are two engines: Local, in this package, keeps timers in the process (they
// are lost on restart and the services' sweepers catch up); the Temporal
// adapter keeps them in a Temporal server.
//
// Nothing here is in the authorisation path. Handlers are only ever called for
// work that is already late or uncertain.
package workflow

import (
	"context"
	"time"
)

// Handlers is the work the engine runs. Every handler must be idempotent:
// engines retry, and a process can be restarted between a handler finishing and
// the engine recording that it did.
type Handlers struct {
	// EscalateDispute is called when a watched dispute passes its due time.
	EscalateDispute func(ctx context.Context, id string) error
	// ResumeTxn tries once to move a stuck payment forward. It reports done
	// when there is nothing more to do (the payment is final). An error means
	// try again later.
	ResumeTxn func(ctx context.Context, id string) (done bool, err error)
	// GiveUpTxn raises a human-visible exception for a payment that has stayed
	// unresolved past the policy's GiveUpAfter. The engine keeps retrying
	// afterwards, slowly, so a payment fixed by a person still finishes.
	GiveUpTxn func(ctx context.Context, id, reason string) error
	// Job runs a named periodic job.
	Job func(ctx context.Context, name string) error
}

// RecoveryPolicy shapes how a stuck payment is retried.
type RecoveryPolicy struct {
	FirstRetry  time.Duration // wait before the second attempt; doubles each time
	MaxRetry    time.Duration // the longest wait between attempts before giving up
	GiveUpAfter time.Duration // raise an exception after this long unresolved
	SlowRetry   time.Duration // the wait between attempts after giving up
	MaxLife     time.Duration // stop trying altogether after this long
}

// Normalised fills in defaults.
func (p RecoveryPolicy) Normalised() RecoveryPolicy {
	if p.FirstRetry <= 0 {
		p.FirstRetry = 2 * time.Second
	}
	if p.MaxRetry <= 0 {
		p.MaxRetry = 5 * time.Minute
	}
	if p.GiveUpAfter <= 0 {
		p.GiveUpAfter = 15 * time.Minute
	}
	if p.SlowRetry <= 0 {
		p.SlowRetry = 15 * time.Minute
	}
	if p.MaxLife <= 0 {
		p.MaxLife = 7 * 24 * time.Hour
	}
	return p
}

// Next is the wait after attempt n (1 for the first failure), before giving up.
func (p RecoveryPolicy) Next(attempt int) time.Duration {
	d := p.FirstRetry
	for i := 1; i < attempt && d < p.MaxRetry; i++ {
		d *= 2
	}
	if d > p.MaxRetry {
		d = p.MaxRetry
	}
	return d
}

// Engine runs durable processes.
type Engine interface {
	// WatchDispute arms a timer that escalates the dispute at due. Calling it
	// again for the same dispute moves the timer (a new stage has a new due
	// time). A due time in the past escalates at once.
	WatchDispute(ctx context.Context, id string, due time.Time) error
	// UnwatchDispute cancels the timer. A dispute that is not watched is not an error.
	UnwatchDispute(ctx context.Context, id string) error
	// RecoverTxn starts background resolution of a stuck payment. Starting it
	// again while it is running starts nothing; after it has finished, a payment
	// that is stuck again is picked up again.
	RecoverTxn(ctx context.Context, id string) error
	// Every makes the named job run every interval. Calling it again replaces the interval.
	Every(ctx context.Context, job string, every time.Duration) error
	// Run serves the handlers until ctx ends.
	Run(ctx context.Context, h Handlers) error
}
