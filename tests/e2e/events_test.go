package e2e

import (
	"context"
	"errors"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/proto"
)

func decode(t *testing.T, msgs []eventbus.Message) []*openupiv1.TxnEvent {
	t.Helper()
	var out []*openupiv1.TxnEvent
	for _, m := range msgs {
		ev := &openupiv1.TxnEvent{}
		if err := proto.Unmarshal(m.Value, ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func TestOutboxRelaysEveryTransitionInOrder(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	id := w.newTxn()
	w.pay(id, 12_345)

	bus := eventbus.NewMemory()
	r := &orchestrator.Relay{Outbox: w.store, Bus: bus}
	n, err := r.Flush(context.Background())
	if err != nil || n != 5 {
		t.Fatalf("relayed %d, %v", n, err)
	}
	evs := decode(t, bus.Messages(eventbus.TopicTxnEvents))

	wantTo := []openupiv1.TxnState{
		openupiv1.TxnState_TXN_STATE_VALIDATED, openupiv1.TxnState_TXN_STATE_DEBIT_HELD,
		openupiv1.TxnState_TXN_STATE_CREDIT_SENT, openupiv1.TxnState_TXN_STATE_CAPTURED, openupiv1.TxnState_TXN_STATE_SUCCESS,
	}
	for i, ev := range evs {
		if ev.Seq != int64(i+1) || ev.To != wantTo[i] || ev.TxnId != id.String() {
			t.Fatalf("event %d: %+v", i, ev)
		}
		if ev.Amount.GetMinorUnits() != 12_345 || ev.RemitterBank != "bank-a" || ev.BeneficiaryBank != "bank-b" || ev.PspId != "psp-alpha" {
			t.Fatalf("event %d payload: %+v", i, ev)
		}
	}
	if keys := bus.Messages(eventbus.TopicTxnEvents); keys[0].Key != id.String() {
		t.Fatalf("messages are keyed by txn id, got %q", keys[0].Key)
	}

	// Acknowledged events are not sent again.
	if n, _ := r.Flush(context.Background()); n != 0 {
		t.Fatalf("second flush relayed %d", n)
	}
}

// A bus that fails partway. The relay keeps what went out, and resends only the rest.
type flakyBus struct {
	*eventbus.Memory
	failAfter int
}

func (b *flakyBus) Publish(ctx context.Context, m eventbus.Message) error {
	if b.failAfter == 0 {
		return errors.New("bus down")
	}
	b.failAfter--
	return b.Memory.Publish(ctx, m)
}

func TestRelayResumesAfterABusFailure(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	w.pay(w.newTxn(), 100)

	bus := &flakyBus{Memory: eventbus.NewMemory(), failAfter: 2}
	r := &orchestrator.Relay{Outbox: w.store, Bus: bus}
	if n, err := r.Flush(context.Background()); err == nil || n != 2 {
		t.Fatalf("first flush: %d, %v", n, err)
	}
	bus.failAfter = 100
	if n, err := r.Flush(context.Background()); err != nil || n != 3 {
		t.Fatalf("second flush: %d, %v", n, err)
	}
	evs := decode(t, bus.Messages(eventbus.TopicTxnEvents))
	for i, ev := range evs {
		if ev.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d: duplicated or reordered", i, ev.Seq)
		}
	}
	if len(evs) != 5 {
		t.Fatalf("got %d events, want 5", len(evs))
	}
}
