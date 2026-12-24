// Package kafka implements the event bus ports (core/eventbus) on Apache Kafka
// using franz-go. Delivery is at least once and ordered per key: a record is
// committed only after its handler succeeds, and a failing handler is retried
// in place so nothing after it on the partition is skipped.
package kafka

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Bus is a Publisher and Subscriber on Kafka.
type Bus struct {
	brokers []string
	prod    *kgo.Client
	// RetryDelay is the pause before a failed handler is tried again.
	RetryDelay time.Duration
	// MaxAttempts, when above zero, parks a message on its dead-letter topic after that many
	// failed tries even if the handler never called it permanent. Zero (the default) retries an
	// ordinary error for ever, because dropping an event that failed only while a database was
	// down would lose it; set it where a stuck partition is worse than a parked message.
	MaxAttempts int
}

// New connects a producer. Consumers are created per Subscribe call.
func New(brokers []string) (*Bus, error) {
	prod, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()), // a nil error means the record will not be lost
		kgo.AllowAutoTopicCreation(),
		kgo.RecordPartitioner(kgo.UniformBytesPartitioner(1<<20, true, true, nil)),
	)
	if err != nil {
		return nil, err
	}
	return &Bus{brokers: brokers, prod: prod, RetryDelay: time.Second}, nil
}

func (b *Bus) Close() { b.prod.Close() }

// Publish sends one record and waits for the brokers to acknowledge it.
func (b *Bus) Publish(ctx context.Context, m eventbus.Message) error {
	return b.PublishBatch(ctx, []eventbus.Message{m})[0]
}

// PublishBatch sends records together and waits for all of them. The producer
// keeps the order of records with the same key.
func (b *Bus) PublishBatch(ctx context.Context, ms []eventbus.Message) []error {
	errs := make([]error, len(ms))
	var wg sync.WaitGroup
	wg.Add(len(ms))
	for i, m := range ms {
		r := &kgo.Record{Topic: m.Topic, Key: []byte(m.Key), Value: m.Value}
		for k, v := range m.Headers {
			r.Headers = append(r.Headers, kgo.RecordHeader{Key: k, Value: []byte(v)})
		}
		b.prod.Produce(ctx, r, func(_ *kgo.Record, err error) {
			if err != nil {
				errs[i] = fmt.Errorf("kafka: publish to %s: %w", m.Topic, err)
			}
			wg.Done()
		})
	}
	wg.Wait()
	return errs
}

// Subscribe consumes a topic as a member of a consumer group until ctx ends. A
// group with no committed offset starts from the beginning of the topic, so a
// new service can rebuild its state by replaying history.
func (b *Bus) Subscribe(ctx context.Context, topic, group string, h eventbus.Handler) error {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(b.brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
		kgo.AllowAutoTopicCreation(),
	)
	if err != nil {
		return err
	}
	defer cl.Close()

	for {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if fetches.IsClientClosed() {
			return errors.New("kafka: client closed")
		}
		// Per-partition errors are transient (leader moves, topic not yet
		// created); the next poll retries.
		fetches.EachRecord(func(rec *kgo.Record) {
			msg := eventbus.Message{Topic: rec.Topic, Key: string(rec.Key), Value: rec.Value, Headers: headers(rec)}
			delay := b.RetryDelay
			for attempt := 1; ; attempt++ {
				err := h(ctx, msg)
				if err == nil {
					break
				}
				// A message nothing can ever process is parked and skipped, so it does not
				// hold up everything behind it. It is committed only after the dead-letter
				// topic has it: if parking fails the record is retried, never lost.
				if eventbus.IsPermanent(err) || (b.MaxAttempts > 0 && attempt >= b.MaxAttempts) {
					if perr := b.Publish(ctx, eventbus.DeadLetter(msg, group, err)); perr == nil {
						break
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				if delay < 30*time.Second { // back off while a dependency is down
					delay *= 2
				}
			}
			if ctx.Err() == nil {
				if err := cl.CommitRecords(ctx, rec); err != nil && ctx.Err() == nil {
					// Not committing means the record may be redelivered, which
					// consumers already tolerate.
					_ = err
				}
			}
		})
	}
}

var (
	_ eventbus.Publisher  = (*Bus)(nil)
	_ eventbus.Subscriber = (*Bus)(nil)
)

func headers(rec *kgo.Record) map[string]string {
	if len(rec.Headers) == 0 {
		return nil
	}
	h := make(map[string]string, len(rec.Headers))
	for _, kv := range rec.Headers {
		h[kv.Key] = string(kv.Value)
	}
	return h
}
