// Package idle paces work that has to look for something to do. While things happen a loop looks
// often; once nothing has happened for a while it looks rarely, so that a service nobody uses does
// not keep its database awake (ADR-111).
package idle

import (
	"context"
	"sync"
	"time"
)

// Pacer is shared by the loops of one process. A nil Pacer never slows down.
type Pacer struct {
	rest  time.Duration // how often a loop looks once all is quiet
	quiet time.Duration // how long nothing must have happened before that

	mu     sync.Mutex
	last   time.Time
	asleep bool
	woken  chan struct{} // closed when something happens while asleep
}

// New makes a Pacer that is awake, as after any start: what an earlier process left undone must be
// found soon. quiet must be longer than the longest a loop waits before it takes something up,
// or work could fall due when the loops have already slowed down.
func New(rest, quiet time.Duration) *Pacer {
	return &Pacer{rest: rest, quiet: quiet, last: time.Now(), woken: make(chan struct{})}
}

// Touch says that something happened: a write, or a loop that found work.
func (p *Pacer) Touch() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = time.Now()
	if p.asleep {
		p.asleep = false
		close(p.woken)
		p.woken = make(chan struct{})
	}
}

// Wait returns when a loop that looks every `every` should look again, and false when ctx has ended.
// It never waits less than every, so a busy loop looks no more often than without a Pacer.
func (p *Pacer) Wait(ctx context.Context, every time.Duration) bool {
	for {
		d := every
		var woken chan struct{} // nil, which never fires, while awake
		if p != nil && p.rest > every {
			p.mu.Lock()
			if time.Since(p.last) >= p.quiet {
				p.asleep = true
				d, woken = p.rest, p.woken
			}
			p.mu.Unlock()
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
			return true
		case <-woken:
			t.Stop() // awake again: wait the ordinary time
		}
	}
}
