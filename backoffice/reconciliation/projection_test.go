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

func TestProjectionKeepsStepsInOrderWithoutDuplicates(t *testing.T) {
	p := NewProjection()
	at := time.Unix(100, 0)
	ev := func(seq int64, from, to openupiv1.TxnState, trig string) eventbus.Message {
		b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: "T", Seq: seq, From: from, To: to, Trigger: trig, At: timestamppb.New(at)})
		return eventbus.Message{Value: b}
	}
	// Out of order, and seq 2 twice.
	for _, m := range []eventbus.Message{
		ev(2, openupiv1.TxnState_TXN_STATE_VALIDATED, openupiv1.TxnState_TXN_STATE_DEBIT_HELD, "DEBIT_OK"),
		ev(1, openupiv1.TxnState_TXN_STATE_INITIATED, openupiv1.TxnState_TXN_STATE_VALIDATED, "VALIDATED"),
		ev(2, openupiv1.TxnState_TXN_STATE_VALIDATED, openupiv1.TxnState_TXN_STATE_DEBIT_HELD, "DEBIT_OK"),
	} {
		p.Handle(context.Background(), m)
	}
	s := p.Steps("T")
	if len(s) != 2 || s[0].Seq != 1 || s[1].Seq != 2 || s[1].Trigger != "DEBIT_OK" || s[1].To != "TXN_STATE_DEBIT_HELD" {
		t.Fatalf("%+v", s)
	}
	if v, _ := p.Get("T"); v.Seq != 2 {
		t.Fatalf("%+v", v)
	}
	if len(p.Steps("none")) != 0 {
		t.Fatal("unknown id")
	}
}

func TestProjectionBoundsStepsPerTransaction(t *testing.T) {
	p := NewProjection()
	for i := int64(1); i <= 200; i++ {
		b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: "T", Seq: i, At: timestamppb.Now()})
		p.Handle(context.Background(), eventbus.Message{Value: b})
	}
	if n := len(p.Steps("T")); n != maxSteps {
		t.Fatal(n)
	}
}
