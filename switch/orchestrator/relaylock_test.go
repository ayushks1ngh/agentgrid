package orchestrator_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

type countingBus struct{ n atomic.Int32 }

func (b *countingBus) Publish(context.Context, eventbus.Message) error { b.n.Add(1); return nil }

type oneEntryOutbox struct {
	mu     sync.Mutex
	marked int
	tp     string
}

func (o *oneEntryOutbox) Pending(context.Context, int) ([]orchestrator.OutboxEntry, error) {
	return []orchestrator.OutboxEntry{{ID: 1, Event: orchestrator.Event{Traceparent: o.tp}}}, nil
}

func (o *oneEntryOutbox) MarkRelayed(_ context.Context, ids []int64) error {
	o.mu.Lock()
	o.marked += len(ids)
	o.mu.Unlock()
	return nil
}

func TestARelayThatDoesNotHoldTheLockPublishesNothing(t *testing.T) {
	bus := &countingBus{}
	var asked atomic.Int32
	r := &orchestrator.Relay{Outbox: &oneEntryOutbox{}, Bus: bus,
		Lock: func(context.Context) (func(), bool, error) { asked.Add(1); return nil, false, nil }}
	n, err := r.Flush(context.Background())
	if err != nil || n != 0 || bus.n.Load() != 0 || asked.Load() != 1 {
		t.Fatalf("n=%d err=%v published=%d asked=%d", n, err, bus.n.Load(), asked.Load())
	}
}

func TestARelayThatHoldsTheLockPublishesAndThenReleasesIt(t *testing.T) {
	bus := &countingBus{}
	var released atomic.Int32
	r := &orchestrator.Relay{Outbox: &oneEntryOutbox{}, Bus: bus,
		Lock: func(context.Context) (func(), bool, error) { return func() { released.Add(1) }, true, nil }}
	if n, err := r.Flush(context.Background()); err != nil || n != 1 || bus.n.Load() != 1 {
		t.Fatalf("n=%d err=%v published=%d", n, err, bus.n.Load())
	}
	if released.Load() != 1 {
		t.Fatalf("the lock was released %d times, want 1", released.Load())
	}
}

func TestALockErrorStopsTheFlushAndIsReported(t *testing.T) {
	bus := &countingBus{}
	r := &orchestrator.Relay{Outbox: &oneEntryOutbox{}, Bus: bus,
		Lock: func(context.Context) (func(), bool, error) { return nil, false, context.DeadlineExceeded }}
	if _, err := r.Flush(context.Background()); err == nil || bus.n.Load() != 0 {
		t.Fatalf("err=%v published=%d", err, bus.n.Load())
	}
}

func TestRelaySendsTheStoredTraceparentAsAHeader(t *testing.T) {
	const tp = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	bus := eventbus.NewMemory()
	r := &orchestrator.Relay{Outbox: &oneEntryOutbox{tp: tp}, Bus: bus}
	if n, err := r.Flush(context.Background()); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if got := bus.Messages(eventbus.TopicTxnEvents); len(got) != 1 || got[0].Headers[eventbus.HeaderTraceparent] != tp {
		t.Fatalf("messages %+v", got)
	}
}
