package notify

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var t0 = time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)

type fakePSP struct {
	mu   sync.Mutex
	fail int // fail this many calls first
	got  []*openupiv1.NotifyStatusRequest
	psps []string
}

func (f *fakePSP) Deliver(_ context.Context, psp string, n *openupiv1.NotifyStatusRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail > 0 {
		f.fail--
		return errors.New("psp down")
	}
	f.got = append(f.got, n)
	f.psps = append(f.psps, psp)
	return nil
}

type env struct {
	hub *Hub
	psp *fakePSP
	bus *eventbus.Memory
	now time.Time
}

func newEnv(cfg Config) *env {
	e := &env{psp: &fakePSP{}, bus: eventbus.NewMemory(), now: t0}
	e.hub = New(cfg, e.psp, e.bus, func() time.Time { return e.now })
	return e
}

func msg(txn string, seq int64, to openupiv1.TxnState, psp string) eventbus.Message {
	b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: txn, Seq: seq, To: to, PspId: psp, At: timestamppb.New(t0),
		Code: openupiv1.ResponseCode_RESPONSE_CODE_OK})
	return eventbus.Message{Value: b}
}

const (
	ok   = openupiv1.TxnState_TXN_STATE_SUCCESS
	held = openupiv1.TxnState_TXN_STATE_DEBIT_HELD
	dem  = openupiv1.TxnState_TXN_STATE_DEEMED
)

func TestOutcomesAreDeliveredAndProgressIsNot(t *testing.T) {
	e := newEnv(Config{})
	ctx := context.Background()
	e.hub.HandleTxnEvent(ctx, msg("t1", 2, held, "psp-alpha")) // intermediate: not worth a call
	e.hub.HandleTxnEvent(ctx, msg("t1", 5, ok, "psp-alpha"))
	if len(e.psp.got) != 1 || e.psp.got[0].State != ok || e.psp.got[0].Seq != 5 || e.psp.psps[0] != "psp-alpha" {
		t.Fatalf("%+v", e.psp.got)
	}
	if e.psp.got[0].Header.TxnId != "t1" || e.psp.got[0].Header.MsgId != "notify-5" {
		t.Fatalf("%+v", e.psp.got[0].Header)
	}
}

func TestEventsWithoutAPSPAreSkipped(t *testing.T) {
	e := newEnv(Config{})
	e.hub.HandleTxnEvent(context.Background(), msg("t1", 5, ok, ""))
	if len(e.psp.got) != 0 || e.hub.Pending() != 0 {
		t.Fatal("nobody to tell")
	}
}

func TestRedeliveredEventsDoNotNotifyAgain(t *testing.T) {
	e := newEnv(Config{})
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		e.hub.HandleTxnEvent(ctx, msg("t1", 5, ok, "psp-alpha"))
	}
	if len(e.psp.got) != 1 {
		t.Fatalf("notified %d times", len(e.psp.got))
	}
	// An older state arriving late is not worth sending after a newer one.
	e.hub.HandleTxnEvent(ctx, msg("t1", 3, dem, "psp-alpha"))
	if len(e.psp.got) != 1 {
		t.Fatal("an older state was sent after a newer one")
	}
}

func TestFailureRetriesWithExponentialBackoff(t *testing.T) {
	e := newEnv(Config{MaxAttempts: 6, BaseDelay: 2 * time.Second, MaxDelay: time.Minute})
	e.psp.fail = 3
	ctx := context.Background()
	e.hub.HandleTxnEvent(ctx, msg("t1", 5, ok, "psp-alpha"))
	if e.hub.Pending() != 1 {
		t.Fatal("should be queued after the first failure")
	}

	// Not due yet: nothing happens.
	e.now = t0.Add(time.Second)
	if d, r, x := e.hub.RunDue(ctx); d+r+x != 0 {
		t.Fatalf("%d %d %d", d, r, x)
	}
	// After 2s: second attempt fails, next wait is 4s.
	e.now = t0.Add(2 * time.Second)
	if d, r, _ := e.hub.RunDue(ctx); d != 0 || r != 1 {
		t.Fatalf("%d %d", d, r)
	}
	e.now = t0.Add(5 * time.Second) // only 3s later: not due
	if d, r, x := e.hub.RunDue(ctx); d+r+x != 0 {
		t.Fatalf("retried too soon: %d %d %d", d, r, x)
	}
	e.now = t0.Add(6 * time.Second) // third attempt fails (psp.fail was 3), next wait 8s
	if _, r, _ := e.hub.RunDue(ctx); r != 1 {
		t.Fatal("expected a third failure")
	}
	e.now = t0.Add(14 * time.Second)
	if d, _, _ := e.hub.RunDue(ctx); d != 1 {
		t.Fatal("the fourth attempt should succeed")
	}
	if e.hub.Pending() != 0 || len(e.psp.got) != 1 {
		t.Fatalf("%d pending, %d delivered", e.hub.Pending(), len(e.psp.got))
	}
}

func TestExhaustedNotificationsGoToTheDeadLetterTopic(t *testing.T) {
	e := newEnv(Config{MaxAttempts: 3, BaseDelay: time.Second})
	e.psp.fail = 100
	ctx := context.Background()
	e.hub.HandleTxnEvent(ctx, msg("t1", 5, ok, "psp-alpha"))
	for i := 0; i < 5; i++ {
		e.now = e.now.Add(time.Minute)
		e.hub.RunDue(ctx)
	}
	dead := e.hub.DeadLetters()
	if len(dead) != 1 || dead[0].TxnID != "t1" || dead[0].Attempts != 3 || dead[0].LastErr != "psp down" {
		t.Fatalf("%+v", dead)
	}
	if e.hub.Pending() != 0 {
		t.Fatal("a dead notification must leave the queue")
	}
	msgs := e.bus.Messages(eventbus.TopicNotifyDLQ)
	if len(msgs) != 1 || msgs[0].Key != "t1" {
		t.Fatalf("%+v", msgs)
	}
	var n openupiv1.NotifyStatusRequest
	proto.Unmarshal(msgs[0].Value, &n)
	if n.Seq != 5 || n.State != ok {
		t.Fatalf("%+v", &n)
	}
}

// DEEMED fails to deliver, then the payment resolves to SUCCESS. The PSP must
// get SUCCESS, not DEEMED, once it is reachable again.
func TestANewerStateReplacesAPendingOne(t *testing.T) {
	e := newEnv(Config{BaseDelay: time.Second})
	ctx := context.Background()
	e.psp.fail = 1
	e.hub.HandleTxnEvent(ctx, msg("t1", 3, dem, "psp-alpha")) // fails, queued
	e.hub.HandleTxnEvent(ctx, msg("t1", 7, ok, "psp-alpha"))  // PSP is back: delivered at once
	e.now = e.now.Add(time.Minute)
	e.hub.RunDue(ctx)
	if len(e.psp.got) != 1 || e.psp.got[0].State != ok || e.psp.got[0].Seq != 7 {
		t.Fatalf("%+v", e.psp.got)
	}
	if e.hub.Pending() != 0 {
		t.Fatal("the stale DEEMED notification was kept")
	}
}

func TestPendingNotificationsForDifferentTransactionsAreIndependent(t *testing.T) {
	e := newEnv(Config{BaseDelay: time.Second})
	e.psp.fail = 2
	ctx := context.Background()
	e.hub.HandleTxnEvent(ctx, msg("a", 5, ok, "psp-alpha"))
	e.hub.HandleTxnEvent(ctx, msg("b", 5, ok, "psp-beta"))
	if e.hub.Pending() != 2 {
		t.Fatal("both should be waiting")
	}
	e.now = e.now.Add(time.Minute)
	if d, _, _ := e.hub.RunDue(ctx); d != 2 {
		t.Fatalf("delivered %d", d)
	}
}
