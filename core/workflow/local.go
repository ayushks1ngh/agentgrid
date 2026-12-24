package workflow

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Local is an Engine whose timers and loops live in this process. It is what
// the system did before Temporal and remains the default: nothing to run, but
// timers are lost on restart, so the services' sweepers cover that.
type Local struct {
	policy      RecoveryPolicy
	concurrency int

	mu         sync.Mutex
	h          Handlers
	ctx        context.Context
	ready      chan struct{}
	disputes   map[string]*time.Timer
	recovering map[string]bool
	jobs       map[string]chan struct{}
	sem        chan struct{}
}

var _ Engine = (*Local)(nil)

// NewLocal builds a Local engine. concurrency bounds how many recovery attempts
// run at once (default 16).
func NewLocal(p RecoveryPolicy, concurrency int) *Local {
	if concurrency <= 0 {
		concurrency = 16
	}
	return &Local{policy: p.Normalised(), concurrency: concurrency, ready: make(chan struct{}),
		disputes: map[string]*time.Timer{}, recovering: map[string]bool{}, jobs: map[string]chan struct{}{},
		sem: make(chan struct{}, concurrency)}
}

// Run serves until ctx ends, then stops every timer and loop.
func (l *Local) Run(ctx context.Context, h Handlers) error {
	l.mu.Lock()
	l.h, l.ctx = h, ctx
	close(l.ready)
	l.mu.Unlock()
	<-ctx.Done()
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, t := range l.disputes {
		t.Stop()
		delete(l.disputes, id)
	}
	for name, stop := range l.jobs {
		close(stop)
		delete(l.jobs, name)
	}
	return nil
}

// wait blocks until Run has supplied the handlers, then returns them with the
// engine's context. It returns false if the caller's context ends first.
func (l *Local) wait(ctx context.Context) (Handlers, context.Context, bool) {
	select {
	case <-l.ready:
	case <-ctx.Done():
		return Handlers{}, nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.h, l.ctx, true
}

func (l *Local) WatchDispute(_ context.Context, id string, due time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if old, ok := l.disputes[id]; ok {
		old.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(max(0, time.Until(due)), func() {
		h, ctx, ok := l.wait(context.Background())
		if !ok {
			return
		}
		l.mu.Lock()
		if l.disputes[id] != t { // moved or cancelled while waiting for Run
			l.mu.Unlock()
			return
		}
		delete(l.disputes, id)
		l.mu.Unlock()
		retry(ctx, func() error { return h.EscalateDispute(ctx, id) })
	})
	l.disputes[id] = t
	return nil
}

func (l *Local) UnwatchDispute(_ context.Context, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.disputes[id]; ok {
		t.Stop()
		delete(l.disputes, id)
	}
	return nil
}

// retry calls f until it succeeds or ctx ends, backing off from 100ms to 30s.
func retry(ctx context.Context, f func() error) {
	for d := 100 * time.Millisecond; ; d = min(d*2, 30*time.Second) {
		if f() == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
}

func (l *Local) RecoverTxn(_ context.Context, id string) error {
	l.mu.Lock()
	if l.recovering[id] {
		l.mu.Unlock()
		return nil
	}
	l.recovering[id] = true
	l.mu.Unlock()
	go func() {
		defer func() {
			l.mu.Lock()
			delete(l.recovering, id)
			l.mu.Unlock()
		}()
		h, ctx, ok := l.wait(context.Background())
		if !ok {
			return
		}
		l.recoverLoop(ctx, h, id)
	}()
	return nil
}

func (l *Local) recoverLoop(ctx context.Context, h Handlers, id string) {
	p := l.policy
	start := time.Now()
	gaveUp := false
	var lastErr error
	for attempt := 1; ; attempt++ {
		l.sem <- struct{}{}
		done, err := h.ResumeTxn(ctx, id)
		<-l.sem
		if done {
			return
		}
		lastErr = err
		if time.Since(start) >= p.MaxLife {
			return
		}
		if !gaveUp && time.Since(start) >= p.GiveUpAfter {
			reason := fmt.Sprintf("not resolved after %s", p.GiveUpAfter)
			if lastErr != nil {
				reason += ": " + lastErr.Error()
			}
			retry(ctx, func() error { return h.GiveUpTxn(ctx, id, reason) })
			gaveUp = true
		}
		wait := p.Next(attempt)
		if gaveUp {
			wait = p.SlowRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (l *Local) Every(_ context.Context, job string, every time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if old, ok := l.jobs[job]; ok {
		close(old)
	}
	stop := make(chan struct{})
	l.jobs[job] = stop
	go func() {
		h, ctx, ok := l.wait(context.Background())
		if !ok {
			return
		}
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				h.Job(ctx, job)
			}
		}
	}()
	return nil
}
