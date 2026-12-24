package reconciliation

import (
	"context"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (e *env) attention(t *testing.T, id string, st openupiv1.TxnState, reason string) {
	t.Helper()
	b, _ := proto.Marshal(&openupiv1.TxnAttention{TxnId: id, State: st, Reason: reason, At: timestamppb.New(t0), Cell: 1})
	if err := e.r.HandleAttention(context.Background(), eventbus.Message{Topic: eventbus.TopicTxnAttention, Key: id, Value: b}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) open(t *testing.T) []Exception {
	t.Helper()
	out, err := e.st.List(context.Background(), StatusOpen)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnAttentionNoteBecomesAnExceptionForAPerson(t *testing.T) {
	e := newEnv()
	e.event("t1", 3, openupiv1.TxnState_TXN_STATE_CAPTURED, 25_000, t0)
	e.attention(t, "t1", openupiv1.TxnState_TXN_STATE_CAPTURED, "CAPTURED for 20m0s: the bank has no record of this hold")
	got := e.open(t)
	if len(got) != 1 {
		t.Fatalf("%d exceptions", len(got))
	}
	x := got[0]
	if x.Kind != KindNeedsAttention || x.TxnID != "t1" || x.Action != ActionInvestigate || x.Amount != 25_000 ||
		x.Status != StatusOpen || !contains(x.Detail, "no record of this hold") || !contains(x.Detail, "CAPTURED") {
		t.Fatalf("%+v", x)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestTheSwitchRepeatingTheNoteRefreshesOneExceptionNotManyAndKeepsItOpen(t *testing.T) {
	e := newEnv()
	e.event("t1", 3, openupiv1.TxnState_TXN_STATE_CAPTURED, 100, t0)
	for i := 0; i < 5; i++ {
		e.attention(t, "t1", openupiv1.TxnState_TXN_STATE_CAPTURED, "still stuck")
	}
	if n := len(e.open(t)); n != 1 {
		t.Fatalf("%d exceptions for one payment", n)
	}
}

// A reconciliation run cannot see why a payment is stuck, so it must not clear
// the exception just because it did not re-find it.
func TestAReconciliationRunDoesNotClearAnAttentionExceptionWhileThePaymentIsStillStuck(t *testing.T) {
	e := newEnv()
	e.event("t1", 3, openupiv1.TxnState_TXN_STATE_CAPTURED, 100, t0)
	e.attention(t, "t1", openupiv1.TxnState_TXN_STATE_CAPTURED, "stuck")
	e.run(t)
	e.run(t)
	if !hasAttention(e.open(t)) {
		t.Fatalf("a run cleared it while the payment is still stuck: %+v", e.open(t))
	}
}

func TestItClearsOnceThePaymentReachesAFinalState(t *testing.T) {
	for _, final := range []openupiv1.TxnState{
		openupiv1.TxnState_TXN_STATE_SUCCESS, openupiv1.TxnState_TXN_STATE_REVERSED,
		openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.TxnState_TXN_STATE_DECLINED,
	} {
		e := newEnv()
		e.event("t1", 3, openupiv1.TxnState_TXN_STATE_CAPTURED, 100, t0)
		e.attention(t, "t1", openupiv1.TxnState_TXN_STATE_CAPTURED, "stuck")
		e.event("t1", 4, final, 100, t0.Add(time.Minute)) // a person fixed it, or the bank came back
		sum := e.run(t)
		if hasAttention(e.open(t)) {
			t.Fatalf("%s: still open: %+v", final, e.open(t))
		}
		if sum.Cleared < 1 {
			t.Fatalf("%s: the run did not report clearing it: %+v", final, sum)
		}
	}
}

func TestANoteForAPaymentThatAlreadyFinishedIsIgnored(t *testing.T) {
	e := newEnv()
	e.event("t1", 6, openupiv1.TxnState_TXN_STATE_SUCCESS, 100, t0)
	e.attention(t, "t1", openupiv1.TxnState_TXN_STATE_CAPTURED, "a late note")
	if n := len(e.open(t)); n != 0 {
		t.Fatalf("%d exceptions for a payment that finished", n)
	}
}

func TestAMalformedNoteIsParkedNotRetriedForever(t *testing.T) {
	e := newEnv()
	if err := e.r.HandleAttention(context.Background(), eventbus.Message{Value: []byte("not a protobuf \xff\xff")}); !eventbus.IsPermanent(err) {
		t.Fatalf("a bad message must be marked permanent so the bus parks it: %v", err)
	}
}

func hasAttention(xs []Exception) bool {
	for _, x := range xs {
		if x.Kind == KindNeedsAttention {
			return true
		}
	}
	return false
}
