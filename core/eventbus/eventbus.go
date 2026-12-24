// Package eventbus is the port between services that publish events and
// services that consume them. Kafka implements it in production; Memory is for
// tests and the single-process skeleton.
package eventbus

import (
	"context"
	"errors"
	"sync"
)

// Topic names.
const (
	TopicTxnEvents       = "txn.events"
	TopicSettlementCycle = "settlement.cycle"
	TopicSettlementAdj   = "settlement.adjustment"
	TopicNotifyDLQ       = "notify.webhook.dlq"
	// TopicTxnAttention carries payments a person must look at (ADR-020).
	TopicTxnAttention = "txn.attention"
)

// HeaderTraceparent carries the W3C trace context of the work that caused a
// message, so a consumer's spans join the same trace (ADR-024).
const HeaderTraceparent = "traceparent"

// Message is one record. Value is a serialized protobuf. Headers are optional
// metadata (a trace context); they are never part of what a consumer decides on.
type Message struct {
	Topic   string
	Key     string
	Value   []byte
	Headers map[string]string
}

// Publisher sends messages. Publish returns after the bus has accepted the
// message; a nil error means it will not be lost.
type Publisher interface {
	Publish(ctx context.Context, m Message) error
}

// BatchPublisher is a Publisher that can wait for many messages at once. It
// returns one error per message, nil where the bus has accepted it.
type BatchPublisher interface {
	Publisher
	PublishBatch(ctx context.Context, ms []Message) []error
}

// PublishAll sends ms in order and returns one error per message. A bus that
// cannot send together is given one at a time, and nothing more after a
// failure: the rest report that same error.
func PublishAll(ctx context.Context, p Publisher, ms []Message) []error {
	if b, ok := p.(BatchPublisher); ok {
		return b.PublishBatch(ctx, ms)
	}
	errs := make([]error, len(ms))
	for i, m := range ms {
		if err := p.Publish(ctx, m); err != nil {
			for ; i < len(ms); i++ {
				errs[i] = err
			}
			break
		}
	}
	return errs
}

// Handler processes one message. Returning an error asks the bus to redeliver.
type Handler func(ctx context.Context, m Message) error

// Permanent marks a handler error that no retry will cure: the message itself
// is unprocessable (not a payment that is merely slow). The bus parks such a
// message on the topic's dead-letter topic and carries on, instead of retrying
// it for ever and holding up every message behind it on the partition. Any
// other error is retried, because dropping a message that failed only because a
// database was briefly down would lose an event.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanent{err}
}

type permanent struct{ err error }

func (p *permanent) Error() string { return "permanent: " + p.err.Error() }
func (p *permanent) Unwrap() error { return p.err }

// IsPermanent reports whether err was marked with Permanent.
func IsPermanent(err error) bool {
	var p *permanent
	return errors.As(err, &p)
}

// Headers a dead-lettered message carries, besides the original ones.
const (
	HeaderDLQSource = "dlq-source-topic"
	HeaderDLQGroup  = "dlq-group"
	HeaderDLQError  = "dlq-error"
)

// DLQTopic is where a topic's unprocessable messages are parked.
func DLQTopic(topic string) string { return topic + ".dlq" }

// DeadLetter is m as it is parked: same key and value, with where it came from,
// which consumer group could not process it, and why (the error text is cut
// short; it is for a person reading the dead-letter topic, never parsed).
func DeadLetter(m Message, group string, cause error) Message {
	h := make(map[string]string, len(m.Headers)+3)
	for k, v := range m.Headers {
		h[k] = v
	}
	why := cause.Error()
	if len(why) > 500 {
		why = why[:500]
	}
	h[HeaderDLQSource], h[HeaderDLQGroup], h[HeaderDLQError] = m.Topic, group, why
	return Message{Topic: DLQTopic(m.Topic), Key: m.Key, Value: m.Value, Headers: h}
}

// Subscriber delivers a topic's messages to a handler until ctx ends. Delivery
// is at least once and in order per key.
type Subscriber interface {
	Subscribe(ctx context.Context, topic, group string, h Handler) error
}

// Memory is an in-process bus. Each group sees every message on a topic; a
// handler error redelivers that message to that group up to maxAttempts times.
type Memory struct {
	mu   sync.Mutex
	subs map[string][]*memSub // topic → subscribers
	log  map[string][]Message // topic → everything published, for late subscribers
}

type memSub struct {
	group string
	ch    chan Message
}

const maxAttempts = 5

func NewMemory() *Memory {
	return &Memory{subs: map[string][]*memSub{}, log: map[string][]Message{}}
}

func (b *Memory) Publish(_ context.Context, m Message) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.log[m.Topic] = append(b.log[m.Topic], m)
	for _, s := range b.subs[m.Topic] {
		s.ch <- m
	}
	return nil
}

// Messages returns a copy of everything published to a topic.
func (b *Memory) Messages(topic string) []Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Message(nil), b.log[topic]...)
}

// Subscribe replays the topic from the start, then follows it. It blocks.
func (b *Memory) Subscribe(ctx context.Context, topic, group string, h Handler) error {
	s := &memSub{group: group, ch: make(chan Message, 1<<16)}
	b.mu.Lock()
	for _, m := range b.log[topic] {
		s.ch <- m
	}
	b.subs[topic] = append(b.subs[topic], s)
	b.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m := <-s.ch:
			for attempt := 1; attempt <= maxAttempts; attempt++ {
				err := h(ctx, m)
				if err == nil {
					break
				}
				if IsPermanent(err) {
					b.Publish(ctx, DeadLetter(m, group, err)) // an in-memory publish cannot fail
					break
				}
			}
		}
	}
}
