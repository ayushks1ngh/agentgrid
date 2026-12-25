package orchestrator

import (
	"context"
	"log/slog"
	"time"

	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/idle"
	"github.com/ayushks1ngh/npci/core/metrics"
	"google.golang.org/protobuf/proto"
)

// Relay moves outbox entries to the event bus in order, at least once.
type Relay struct {
	Outbox Outbox
	Bus    eventbus.Publisher
	Batch  int
	Log    *slog.Logger
	// Lock, when set, makes a flush run only while this process holds a lock
	// shared by every replica, so replicas do not all publish the same events.
	// It returns false when another replica holds it. Without it, replicas would
	// still be correct (delivery is at least once and consumers keep the highest
	// seq) but would publish every event several times.
	Lock func(ctx context.Context) (release func(), ok bool, err error)
	// Sent counts relayed events; it may be nil.
	Sent *metrics.Counter
	// Pace, when set, makes Run look rarely while nothing happens.
	Pace *idle.Pacer
}

// Flush publishes one batch of pending events together and marks those the bus
// accepted. After an event that failed, later events of the same transaction
// stay unmarked too, even if the bus took them: they are sent again behind it,
// so a transaction's events always end up in order. Consumers ignore repeats.
// It returns how many events were relayed.
func (r *Relay) Flush(ctx context.Context) (int, error) {
	if r.Lock != nil {
		release, ok, err := r.Lock(ctx)
		if err != nil || !ok {
			return 0, err
		}
		defer release()
	}
	batch := r.Batch
	if batch == 0 {
		batch = 500
	}
	entries, err := r.Outbox.Pending(ctx, batch)
	if err != nil || len(entries) == 0 {
		return 0, err
	}
	msgs := make([]eventbus.Message, len(entries))
	for i, e := range entries {
		val, err := proto.Marshal(e.Event.Proto())
		if err != nil {
			return 0, err
		}
		msgs[i] = eventbus.WithTraceparent(eventbus.Message{Topic: eventbus.TopicTxnEvents, Key: e.Event.TxnID.String(), Value: val}, e.Event.Traceparent)
	}
	var (
		done   []int64
		first  error
		behind = map[string]bool{} // transactions with an event the bus did not accept
	)
	for i, err := range eventbus.PublishAll(ctx, r.Bus, msgs) {
		if err != nil {
			behind[msgs[i].Key] = true
			if first == nil {
				first = err
			}
		}
		if !behind[msgs[i].Key] {
			done = append(done, entries[i].ID)
		}
	}
	if err := r.Outbox.MarkRelayed(ctx, done); err != nil && first == nil {
		first = err
	}
	r.Sent.Add(int64(len(done)))
	return len(done), first
}

// Run flushes every interval until ctx ends.
func (r *Relay) Run(ctx context.Context, interval time.Duration) {
	for r.Pace.Wait(ctx, interval) {
		for {
			n, err := r.Flush(ctx)
			if err != nil && r.Log != nil {
				r.Log.Warn("outbox relay", "err", err.Error())
			}
			if n > 0 || err != nil {
				r.Pace.Touch()
			}
			if n == 0 || err != nil {
				break
			}
		}
	}
}
