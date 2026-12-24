package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// slowClient answers each Pay after a delay, with at most `capacity` in service
// at once, like a server with a bounded number of workers.
type slowClient struct {
	delay time.Duration
	sem   chan struct{}
	calls atomic.Int64
}

func newSlow(delay time.Duration, capacity int) *slowClient {
	return &slowClient{delay: delay, sem: make(chan struct{}, capacity)}
}

func (s *slowClient) Pay(ctx context.Context, _ *connect.Request[openupiv1.PayRequest]) (*connect.Response[openupiv1.PayResponse], error) {
	s.calls.Add(1)
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.sem }()
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return connect.NewResponse(&openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS}), nil
}

func TestOpenLoopSendsAtTheRequestedRateWhateverTheSwitchDoes(t *testing.T) {
	// A switch that answers in 10ms, offered 200/s for one second.
	c := newSlow(10*time.Millisecond, 1000)
	r := runOpen(c, 1, 200, 10, 100, time.Second, 5*time.Second, 10_000)
	if r.sent < 190 || r.sent > 210 {
		t.Fatalf("sent %d requests, want about 200", r.sent)
	}
	if r.paid != r.sent || r.shed != 0 || r.errs != 0 {
		t.Fatalf("paid %d of %d, shed %d, errors %d", r.paid, r.sent, r.shed, r.errs)
	}
	if !r.keptUp(100 * time.Millisecond) {
		t.Fatalf("a healthy switch should have kept up: p50 %s", r.pct(0.5))
	}
}

// The reason for an open loop. A switch that can serve 20 a second, offered 100
// a second, must show latency that GROWS through the run, because the backlog
// grows. A closed loop would send only as fast as answers return and report a
// tidy 50ms.
func TestLatencyIsMeasuredFromWhenARequestWasDueSoABacklogShowsUp(t *testing.T) {
	c := newSlow(50*time.Millisecond, 1) // capacity 20 per second
	r := runOpen(c, 1, 100, 10, 100, 2*time.Second, 30*time.Second, 10_000)
	if r.pct(1) < 800*time.Millisecond {
		t.Fatalf("max latency %s; a growing backlog of about 1.5s was expected", r.pct(1))
	}
	if r.pct(0.5) < 300*time.Millisecond {
		t.Fatalf("median %s; most requests waited behind the backlog", r.pct(0.5))
	}
	if r.keptUp(100 * time.Millisecond) {
		t.Fatal("an overloaded switch was reported as having kept up")
	}
}

func TestArrivalsBeyondTheInflightCapAreShedAndCounted(t *testing.T) {
	c := newSlow(300*time.Millisecond, 1000)
	r := runOpen(c, 1, 200, 10, 100, time.Second, 5*time.Second, 20)
	if r.shed == 0 {
		t.Fatal("nothing was shed with a cap of 20 in flight and 200 arrivals a second")
	}
	if r.maxInflight > 20 {
		t.Fatalf("%d requests were in flight, cap is 20", r.maxInflight)
	}
	if r.sent+r.shed < 190 {
		t.Fatalf("sent %d + shed %d: arrivals went missing", r.sent, r.shed)
	}
	if r.keptUp(time.Hour) {
		t.Fatal("a run that shed arrivals was reported as having kept up")
	}
}

func TestATimeoutIsAnErrorNotALostRequest(t *testing.T) {
	c := newSlow(time.Second, 1000)
	r := runOpen(c, 1, 50, 10, 100, time.Second, 100*time.Millisecond, 10_000)
	if r.errs != r.sent || r.paid != 0 {
		t.Fatalf("errors %d, paid %d, sent %d", r.errs, r.paid, r.sent)
	}
}

func TestEveryArrivalIsAccountedFor(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	c := &recordingClient{inner: newSlow(5*time.Millisecond, 1000), mu: &mu, seen: seen}
	r := runOpen(c, 1, 300, 10, 100, time.Second, 5*time.Second, 10_000)
	if int64(len(seen)) != r.sent {
		t.Fatalf("%d distinct transaction ids for %d requests: ids must be unique", len(seen), r.sent)
	}
	if r.done()+r.errs != r.sent {
		t.Fatalf("done %d + errors %d != sent %d", r.done(), r.errs, r.sent)
	}
}

type recordingClient struct {
	inner *slowClient
	mu    *sync.Mutex
	seen  map[string]bool
}

func (c *recordingClient) Pay(ctx context.Context, r *connect.Request[openupiv1.PayRequest]) (*connect.Response[openupiv1.PayResponse], error) {
	c.mu.Lock()
	c.seen[r.Msg.Header.TxnId] = true
	c.mu.Unlock()
	return c.inner.Pay(ctx, r)
}

// If the generator itself falls behind (a busy machine, a slow scheduler) the
// arrivals it starts late were still due earlier, and a user would have waited
// from then. Timing from the send would call that perfect. An instant switch
// and a generator that oversleeps by 30ms before every arrival must show the lag.
func TestAGeneratorThatFallsBehindItsScheduleShowsTheLagInLatency(t *testing.T) {
	old := sleepFn
	sleepFn = func(d time.Duration) { time.Sleep(d + 30*time.Millisecond) }
	defer func() { sleepFn = old }()
	c := newSlow(0, 1000)
	r := runOpen(c, 1, 50, 10, 100, 2*time.Second, 5*time.Second, 10_000)
	// The generator catches up after each oversleep, so its lag stays near 30ms
	// instead of growing; an instant switch must still show that lag.
	if r.maxLag < 5*time.Millisecond {
		t.Fatalf("generator lag %s; the oversleeping should have put it behind schedule", r.maxLag)
	}
	if r.pct(0.95) < 15*time.Millisecond {
		t.Fatalf("p95 latency %s although every request was answered instantly: the lag was not counted", r.pct(0.95))
	}
}
