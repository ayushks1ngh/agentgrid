package kafka

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/core/eventbus"
)

// Needs a broker: OPENUPI_TEST_KAFKA=localhost:19092 go test ./...
// `make test-kafka` starts one in Docker.
func brokers(t *testing.T) []string {
	t.Helper()
	b := os.Getenv("OPENUPI_TEST_KAFKA")
	if b == "" {
		t.Skip("OPENUPI_TEST_KAFKA is not set")
	}
	return strings.Split(b, ",")
}

func topic(t *testing.T) string {
	return fmt.Sprintf("test.%s.%d", strings.ToLower(strings.ReplaceAll(t.Name(), "/", "_")), time.Now().UnixNano())
}

type collector struct {
	mu   sync.Mutex
	got  []eventbus.Message
	fail map[string]int // key → times to fail before succeeding
}

func (c *collector) handle(_ context.Context, m eventbus.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail[m.Key] > 0 {
		c.fail[m.Key]--
		return fmt.Errorf("not yet")
	}
	c.got = append(c.got, m)
	return nil
}

func (c *collector) wait(t *testing.T, n int) []eventbus.Message {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		c.mu.Lock()
		if len(c.got) >= n {
			out := append([]eventbus.Message(nil), c.got...)
			c.mu.Unlock()
			return out
		}
		c.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d messages, have %d", n, len(c.got))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestPublishAndSubscribeKeepOrderPerKey(t *testing.T) {
	bus, err := New(brokers(t))
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	tp := topic(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i := 0; i < 20; i++ {
		key := fmt.Sprintf("txn-%d", i%3)
		if err := bus.Publish(ctx, eventbus.Message{Topic: tp, Key: key, Value: []byte(fmt.Sprintf("%s:%d", key, i))}); err != nil {
			t.Fatal(err)
		}
	}
	c := &collector{}
	go bus.Subscribe(ctx, tp, "g1", c.handle)
	got := c.wait(t, 20)

	// A late subscriber in a new group replays everything.
	late := &collector{}
	go bus.Subscribe(ctx, tp, "g2", late.handle)
	if len(late.wait(t, 20)) != 20 {
		t.Fatal("a new group must replay history")
	}

	last := map[string]int{}
	for _, m := range got {
		var key string
		var seq int
		fmt.Sscanf(strings.Replace(string(m.Value), ":", " ", 1), "%s %d", &key, &seq)
		if m.Key != key || seq < last[key] {
			t.Fatalf("order broken for %s: %d after %d", key, seq, last[key])
		}
		last[key] = seq
	}
}

func TestAFailingHandlerIsRetriedNotSkipped(t *testing.T) {
	bus, err := New(brokers(t))
	if err != nil {
		t.Fatal(err)
	}
	bus.RetryDelay = 20 * time.Millisecond
	defer bus.Close()
	tp := topic(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, k := range []string{"a", "a", "a"} { // same key, same partition
		bus.Publish(ctx, eventbus.Message{Topic: tp, Key: k, Value: []byte(k)})
	}
	c := &collector{fail: map[string]int{"a": 3}}
	go bus.Subscribe(ctx, tp, "g", c.handle)
	if got := c.wait(t, 3); len(got) != 3 {
		t.Fatalf("%d", len(got))
	}
}

func TestAConsumerGroupResumesWhereItStopped(t *testing.T) {
	bus, err := New(brokers(t))
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	tp := topic(t)
	for i := 0; i < 5; i++ {
		bus.Publish(context.Background(), eventbus.Message{Topic: tp, Key: "k", Value: []byte(fmt.Sprint(i))})
	}

	ctx1, stop1 := context.WithCancel(context.Background())
	c1 := &collector{}
	done := make(chan struct{})
	go func() { bus.Subscribe(ctx1, tp, "resume", c1.handle); close(done) }()
	c1.wait(t, 5)
	time.Sleep(300 * time.Millisecond) // let the commits land
	stop1()
	<-done

	for i := 5; i < 8; i++ {
		bus.Publish(context.Background(), eventbus.Message{Topic: tp, Key: "k", Value: []byte(fmt.Sprint(i))})
	}
	ctx2, stop2 := context.WithCancel(context.Background())
	defer stop2()
	c2 := &collector{}
	go bus.Subscribe(ctx2, tp, "resume", c2.handle)
	got := c2.wait(t, 3)
	time.Sleep(500 * time.Millisecond)
	c2.mu.Lock()
	defer c2.mu.Unlock()
	if len(c2.got) != 3 || string(got[0].Value) != "5" {
		var vals []string
		for _, m := range c2.got {
			vals = append(vals, string(m.Value))
		}
		t.Fatalf("a resumed group should see only new records, saw %v", vals)
	}
}

// A message nothing can process must not hold up the ones behind it on its
// partition. It is parked on the dead-letter topic with its reason, and the next
// message is delivered. Without this one bad record stops a partition for good.
func TestAPermanentFailureIsParkedAndDoesNotBlockThePartition(t *testing.T) {
	bus, err := New(brokers(t))
	if err != nil {
		t.Fatal(err)
	}
	bus.RetryDelay = 20 * time.Millisecond
	defer bus.Close()
	tp := topic(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, k := range []string{"a", "poison", "a"} { // one key: one partition, in order
		bus.Publish(ctx, eventbus.Message{Topic: tp, Key: "k", Value: []byte(k)})
	}
	var mu sync.Mutex
	var got []string
	go bus.Subscribe(ctx, tp, "g", func(_ context.Context, m eventbus.Message) error {
		mu.Lock()
		defer mu.Unlock()
		if string(m.Value) == "poison" {
			return eventbus.Permanent(fmt.Errorf("unreadable"))
		}
		got = append(got, string(m.Value))
		return nil
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the message behind the poison one was never delivered: %v", got)
		}
		time.Sleep(50 * time.Millisecond)
	}

	dlq := &collector{}
	go bus.Subscribe(ctx, eventbus.DLQTopic(tp), "reader", dlq.handle)
	parked := dlq.wait(t, 1)
	if string(parked[0].Value) != "poison" || parked[0].Headers[eventbus.HeaderDLQGroup] != "g" ||
		parked[0].Headers[eventbus.HeaderDLQSource] != tp || parked[0].Headers[eventbus.HeaderDLQError] == "" {
		t.Fatalf("the poison message was not parked with its reason: %+v", parked[0])
	}
}

// With MaxAttempts set, an ordinary error that never clears is parked too; the
// default (0) retries for ever, so a database outage loses nothing.
func TestMaxAttemptsParksAMessageThatKeepsFailing(t *testing.T) {
	bus, err := New(brokers(t))
	if err != nil {
		t.Fatal(err)
	}
	bus.RetryDelay, bus.MaxAttempts = 10*time.Millisecond, 3
	defer bus.Close()
	tp := topic(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Publish(ctx, eventbus.Message{Topic: tp, Key: "k", Value: []byte("stuck")})
	bus.Publish(ctx, eventbus.Message{Topic: tp, Key: "k", Value: []byte("fine")})

	var mu sync.Mutex
	tries := 0
	c := &collector{}
	go bus.Subscribe(ctx, tp, "g", func(cx context.Context, m eventbus.Message) error {
		if string(m.Value) == "stuck" {
			mu.Lock()
			tries++
			mu.Unlock()
			return fmt.Errorf("always")
		}
		return c.handle(cx, m)
	})
	c.wait(t, 1)
	mu.Lock()
	defer mu.Unlock()
	if tries != 3 {
		t.Fatalf("%d tries, want exactly MaxAttempts (3)", tries)
	}
}

func TestABatchKeepsOrderPerKeyAndReportsEachMessage(t *testing.T) {
	b, err := New(brokers(t))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	top := topic(t)
	var ms []eventbus.Message
	for i := 0; i < 300; i++ {
		ms = append(ms, eventbus.Message{Topic: top, Key: fmt.Sprintf("k%d", i%7), Value: []byte(fmt.Sprint(i))})
	}
	start := time.Now()
	for i, err := range eventbus.PublishAll(context.Background(), b, ms) {
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	t.Logf("300 messages in %s", time.Since(start))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &collector{}
	go b.Subscribe(ctx, top, "g", c.handle)
	last := map[string]int{}
	for _, m := range c.wait(t, 300) {
		var n int
		fmt.Sscan(string(m.Value), &n)
		if prev, seen := last[m.Key]; seen && n <= prev {
			t.Fatalf("key %s: %d after %d", m.Key, n, prev)
		}
		last[m.Key] = n
	}

	gone, stop := context.WithCancel(context.Background())
	stop()
	for _, err := range b.PublishBatch(gone, ms[:3]) {
		if err == nil {
			t.Fatal("a message that was never sent was reported as accepted")
		}
	}
}
