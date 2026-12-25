package orchestrator_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/idle"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

type emptyOutbox struct{ asked atomic.Int64 }

func (o *emptyOutbox) Pending(context.Context, int) ([]orchestrator.OutboxEntry, error) {
	o.asked.Add(1)
	return nil, nil
}
func (o *emptyOutbox) MarkRelayed(context.Context, []int64) error { return nil }

// An idle switch must leave its database alone, and a write must bring the relay back at once.
func TestTheRelayRestsWhileNothingIsWritten(t *testing.T) {
	box := &emptyOutbox{}
	pace := idle.New(time.Hour, 100*time.Millisecond)
	r := &orchestrator.Relay{Outbox: box, Bus: eventbus.NewMemory(), Pace: pace}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx, time.Millisecond)
	time.Sleep(400 * time.Millisecond) // long past quiet
	before := box.asked.Load()
	if before == 0 {
		t.Fatal("after a start it must look, for what an earlier process left")
	}
	time.Sleep(200 * time.Millisecond)
	if n := box.asked.Load() - before; n != 0 {
		t.Fatalf("asked %d more times with nothing to do", n)
	}
	pace.Touch()
	for end := time.Now().Add(5 * time.Second); box.asked.Load() == before; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a write did not wake the relay")
		}
	}
}
