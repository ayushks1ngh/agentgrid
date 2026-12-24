package orchestrator_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/proto"
)

// batchBus records accepted events as "transaction/seq" and refuses those in refuse, once.
type batchBus struct {
	calls  int
	got    []string
	refuse map[string]bool
}

func (b *batchBus) Publish(ctx context.Context, m eventbus.Message) error {
	return b.PublishBatch(ctx, []eventbus.Message{m})[0]
}

func (b *batchBus) PublishBatch(_ context.Context, ms []eventbus.Message) []error {
	b.calls++
	errs := make([]error, len(ms))
	for i, m := range ms {
		var ev openupiv1.TxnEvent
		if err := proto.Unmarshal(m.Value, &ev); err != nil {
			panic(err)
		}
		k := fmt.Sprintf("%s/%d", m.Key, ev.Seq)
		if b.refuse[k] {
			delete(b.refuse, k)
			errs[i] = errors.New("broker said no")
			continue
		}
		b.got = append(b.got, k)
	}
	return errs
}

func twoTxnsOfThree(t *testing.T) (*memstore.Store, string, string) {
	t.Helper()
	s, ctx := memstore.New(), context.Background()
	var ids []string
	for i := 0; i < 2; i++ {
		id, err := txnid.New(1, time.Now(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tx := &orchestrator.Txn{ID: id, State: txnstate.Initiated, Amount: &openupiv1.Amount{MinorUnits: 1, Currency: "INR"}}
		s.Create(ctx, tx)
		for n := 0; n < 3; n++ {
			if err := s.Save(ctx, tx, orchestrator.Event{TxnID: id, Amount: tx.Amount}); err != nil {
				t.Fatal(err)
			}
		}
		ids = append(ids, id.String())
	}
	return s, ids[0], ids[1]
}

func TestTheRelaySendsABatchTogether(t *testing.T) {
	s, _, _ := twoTxnsOfThree(t)
	bus := &batchBus{}
	r := &orchestrator.Relay{Outbox: s, Bus: bus}
	if n, err := r.Flush(context.Background()); err != nil || n != 6 || bus.calls != 1 {
		t.Fatalf("relayed %d in %d calls, %v", n, bus.calls, err)
	}
}

// One event refused in the middle: the other transaction is unaffected, and
// this one's later events go again behind it, so the last thing a consumer
// hears about each transaction is its newest event.
func TestAfterARefusedEventTheRestOfThatTransactionIsSentAgainInOrder(t *testing.T) {
	s, one, two := twoTxnsOfThree(t)
	bus := &batchBus{refuse: map[string]bool{one + "/2": true}}
	r := &orchestrator.Relay{Outbox: s, Bus: bus}
	if n, err := r.Flush(context.Background()); err == nil || n != 4 {
		t.Fatalf("relayed %d, %v; want 4 and the bus's error", n, err)
	}
	if n, err := r.Flush(context.Background()); err != nil || n != 2 {
		t.Fatalf("second flush: %d, %v", n, err)
	}
	want := []string{one + "/1", one + "/3", two + "/1", two + "/2", two + "/3", one + "/2", one + "/3"}
	if fmt.Sprint(bus.got) != fmt.Sprint(want) {
		t.Fatalf("got  %v\nwant %v", bus.got, want)
	}
	if left, _ := s.Pending(context.Background(), 0); len(left) != 0 {
		t.Fatalf("%d left", len(left))
	}
}
