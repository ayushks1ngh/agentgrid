package pgstore_test

import (
	"context"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The back office's view of transactions is the same after a restart, with nothing replayed.
func TestTheProjectionSurvivesARestart(t *testing.T) {
	ctx, db := context.Background(), open(t)
	msg := func(seq int64, to openupiv1.TxnState) eventbus.Message {
		b, err := proto.Marshal(&openupiv1.TxnEvent{TxnId: "t1", Seq: seq, To: to, Amount: &openupiv1.Amount{MinorUnits: 500, Currency: "INR"},
			RemitterBank: "a", BeneficiaryBank: "b", PspId: "p", AgentId: "ag", At: timestamppb.New(ts(int(seq)))})
		if err != nil {
			t.Fatal(err)
		}
		return eventbus.Message{Value: b}
	}
	p := reconciliation.NewProjection()
	if err := p.Restore(ctx, db.TxnEvents()); err != nil {
		t.Fatal(err)
	}
	for _, m := range []eventbus.Message{msg(1, openupiv1.TxnState_TXN_STATE_VALIDATED), msg(3, openupiv1.TxnState_TXN_STATE_SUCCESS), msg(2, openupiv1.TxnState_TXN_STATE_DEBIT_HELD), msg(3, openupiv1.TxnState_TXN_STATE_SUCCESS)} {
		if err := p.Handle(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	again := reconciliation.NewProjection()
	if err := again.Restore(ctx, db.TxnEvents()); err != nil {
		t.Fatal(err)
	}
	want, _ := p.Get("t1")
	got, ok := again.Get("t1")
	if !ok || got != want || got.State != openupiv1.TxnState_TXN_STATE_SUCCESS || len(again.Steps("t1")) != 3 {
		t.Fatalf("after a restart: %+v with %d steps, want %+v with 3", got, len(again.Steps("t1")), want)
	}
	// An event that cannot be stored is not taken in, so Kafka delivers it again.
	dead, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if err := again.Handle(dead, msg(4, openupiv1.TxnState_TXN_STATE_REVERSED)); err == nil {
		t.Fatal("an event was accepted without being stored")
	}
	if v, _ := again.Get("t1"); v.Seq != 3 {
		t.Fatal("the view moved ahead of the store")
	}
}
