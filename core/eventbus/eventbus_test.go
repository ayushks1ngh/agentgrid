package eventbus

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestPermanentIsRecognisedThroughWrapping(t *testing.T) {
	base := errors.New("cannot parse")
	if IsPermanent(base) || IsPermanent(nil) || Permanent(nil) != nil {
		t.Fatal("an ordinary error or nil is not permanent")
	}
	p := Permanent(base)
	if !IsPermanent(p) || !errors.Is(p, base) {
		t.Fatalf("permanent must be recognised and keep its cause: %v", p)
	}
	if !IsPermanent(errors.Join(errors.New("context"), p)) {
		t.Fatal("a wrapped permanent error must still be permanent")
	}
}

func TestDeadLetterKeepsTheMessageAndSaysWhy(t *testing.T) {
	m := Message{Topic: TopicTxnEvents, Key: "k", Value: []byte("v"), Headers: map[string]string{HeaderTraceparent: "tp"}}
	d := DeadLetter(m, "settlement", errors.New(string(make([]byte, 900))))
	if d.Topic != "txn.events.dlq" || d.Key != "k" || string(d.Value) != "v" {
		t.Fatalf("%+v", d)
	}
	if d.Headers[HeaderDLQSource] != TopicTxnEvents || d.Headers[HeaderDLQGroup] != "settlement" || len(d.Headers[HeaderDLQError]) != 500 || d.Headers[HeaderTraceparent] != "tp" {
		t.Fatalf("headers: %v", d.Headers)
	}
	if m.Headers[HeaderDLQSource] != "" {
		t.Fatal("the original message's headers were changed")
	}
}

// A message that can never be processed must not hold up the ones behind it,
// and must not vanish: it is parked on the dead-letter topic with its reason.
func TestAPermanentFailureIsParkedAndTheNextMessageIsStillDelivered(t *testing.T) {
	b := NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var got []string
	attempts := map[string]int{}
	go b.Subscribe(ctx, "t", "g", func(_ context.Context, m Message) error {
		mu.Lock()
		defer mu.Unlock()
		attempts[m.Key]++
		if m.Key == "poison" {
			return Permanent(errors.New("unreadable"))
		}
		got = append(got, m.Key)
		return nil
	})
	for _, k := range []string{"a", "poison", "b"} {
		b.Publish(ctx, Message{Topic: "t", Key: k, Value: []byte(k)})
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the message behind the poison one was not delivered: %v", got)
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts["poison"] != 1 {
		t.Fatalf("a permanent failure must not be retried: %d attempts", attempts["poison"])
	}
	dl := b.Messages("t.dlq")
	if len(dl) != 1 || dl[0].Key != "poison" || dl[0].Headers[HeaderDLQGroup] != "g" || dl[0].Headers[HeaderDLQError] == "" {
		t.Fatalf("the poison message was not parked with its reason: %+v", dl)
	}
}

// An ordinary error is a retry, not a dead letter: an event that failed while a
// dependency was down must not be thrown away.
func TestAnOrdinaryFailureIsRetriedNotParked(t *testing.T) {
	b := NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	n := 0
	done := make(chan struct{})
	go b.Subscribe(ctx, "t", "g", func(context.Context, Message) error {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n < 3 {
			return errors.New("database is down")
		}
		close(done)
		return nil
	})
	b.Publish(ctx, Message{Topic: "t", Key: "k"})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("not retried")
	}
	if len(b.Messages("t.dlq")) != 0 {
		t.Fatal("an ordinary failure was parked")
	}
}
