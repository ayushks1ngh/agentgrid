package e2e

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/proto"
)

type recorder struct {
	mu  sync.Mutex
	ids []string
}

func (r *recorder) RecoverTxn(_ context.Context, id string) error {
	r.mu.Lock()
	r.ids = append(r.ids, id)
	r.mu.Unlock()
	return nil
}

func (r *recorder) count(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, x := range r.ids {
		if x == id {
			n++
		}
	}
	return n
}

type noteSink struct {
	mu    sync.Mutex
	notes []orchestrator.AttentionNote
}

func (n *noteSink) Attention(_ context.Context, a orchestrator.AttentionNote) error {
	n.mu.Lock()
	n.notes = append(n.notes, a)
	n.mu.Unlock()
	return nil
}

func (n *noteSink) count() int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.notes) }

// stuck stores a payment in a state with the given hold reference and age, the
// way a stuck payment looks in the database.
func (w *world) stuck(state txnstate.State, holdRef string, age time.Duration) txnid.ID {
	w.t.Helper()
	id := w.newTxn()
	at := time.Now().Add(-age)
	_, _, err := w.store.Create(context.Background(), &orchestrator.Txn{
		ID: id, PayMsgID: "m1", State: state, PayerVPA: "alice@alpha", PayeeVPA: "bob@beta",
		Amount: &openupiv1.Amount{MinorUnits: crashAmount, Currency: inr}, PSPID: "psp-alpha", HoldRef: holdRef,
		Payer: orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice"}, Payee: orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob"},
		CreatedAt: at, UpdatedAt: at,
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func TestAnUncertainPaymentStartsBackgroundRecovery(t *testing.T) {
	// The beneficiary bank processes the credit but its reply is lost: DEEMED.
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	rec := &recorder{}
	w.orch.SetRecovery(rec)
	id := w.newTxn()
	w.expect(w.pay(id, 25_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
	if rec.count(id.String()) < 1 {
		t.Fatalf("recovery was not started for a DEEMED payment: %v", rec.ids)
	}
	// And a payment that simply succeeds never starts one.
	w2 := newWorld(t, bank.Profile{}, bank.Profile{})
	rec2 := &recorder{}
	w2.orch.SetRecovery(rec2)
	w2.pay(w2.newTxn(), 100)
	if len(rec2.ids) != 0 {
		t.Fatalf("recovery started for a payment that succeeded: %v", rec2.ids)
	}
}

func TestACaptureTheBankDoesNotAcknowledgeStartsBackgroundRecovery(t *testing.T) {
	w := newWorld(t, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCapture: bank.DropBefore}}, bank.Profile{})
	rec := &recorder{}
	w.orch.SetRecovery(rec)
	id := w.newTxn()
	w.pay(id, 25_000)
	if rec.count(id.String()) < 1 {
		t.Fatal("recovery was not started when the capture got no answer")
	}
}

func TestATrackingFailureNeverFailsThePayment(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	w.orch.SetRecovery(failingRecovery{})
	id := w.newTxn()
	w.expect(w.pay(id, 25_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
	w.heal()
	// The sweeper still resolves it: a workflow engine being down costs delay, not the payment.
	if _, err := w.orch.ResumeStuck(context.Background(), 0, 10); err != nil {
		t.Fatal(err)
	}
	if got := w.stateOf(id); got != txnstate.Success {
		t.Fatalf("ended %s", got)
	}
}

type failingRecovery struct{}

func (failingRecovery) RecoverTxn(context.Context, string) error { return errors.New("engine down") }

func TestResolveOnceReportsWhetherThePaymentIsFinal(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	id := w.newTxn()
	w.pay(id, 25_000) // DEEMED
	// Banks silent: not done, and an error saying try again.
	w.bankA.SetProfile(bank.Profile{Drop: map[string]bank.DropMode{bank.OpCheckTxn: bank.DropBefore}})
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	done, err := w.orch.ResolveOnce(ctx, id.String())
	cancel()
	if done || err == nil {
		t.Fatalf("with the banks silent: done=%v err=%v", done, err)
	}
	w.heal()
	done, err = w.orch.ResolveOnce(context.Background(), id.String())
	if !done || err != nil {
		t.Fatalf("after the banks came back: done=%v err=%v", done, err)
	}
	if got := w.stateOf(id); got != txnstate.Success {
		t.Fatalf("ended %s", got)
	}
	// A finished payment, and an id that is not ours, are done.
	if done, _ := w.orch.ResolveOnce(context.Background(), id.String()); !done {
		t.Fatal("a final payment should be done")
	}
	if done, err := w.orch.ResolveOnce(context.Background(), "not-an-id"); !done || err != nil {
		t.Fatalf("a bad id: %v %v", done, err)
	}
}

func TestBanksThatDisagreeAreReportedAtOnce(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	sink := &noteSink{}
	w.orch.SetAttention(sink)
	// A credit posted with no hold to pay for it: money that cannot be explained.
	id := w.stuck(txnstate.Deemed, "", time.Minute)
	if _, code := w.bankB.Ledger().Credit(id.String(), "acct-bob", crashAmount); code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		t.Fatal(code)
	}
	done, err := w.orch.ResolveOnce(context.Background(), id.String())
	if done || !errors.Is(err, orchestrator.ErrInconsistent) {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if sink.count() != 1 || sink.notes[0].TxnID != id || sink.notes[0].State != txnstate.Deemed {
		t.Fatalf("attention: %+v", sink.notes)
	}
	w.expectBalances(100_000, 0, 5_000+crashAmount) // nothing was guessed
}

// A bank that has lost a hold it granted can never acknowledge the capture. The
// switch cannot fix that, but it must tell someone, once, after the give-up time.
func TestAPaymentNoBankCanResolveIsGivenUpOnOnceAfterTheDeadline(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	sink := &noteSink{}
	w.orch.SetAttention(sink)
	old := w.stuck(txnstate.Captured, "A-H-forgotten", time.Hour)     // older than the 15 minute default
	fresh := w.stuck(txnstate.Captured, "A-H-forgotten", time.Minute) // recent: still being retried quietly
	for i := 0; i < 3; i++ {
		w.orch.ResumeStuck(context.Background(), 0, 100)
	}
	if sink.count() != 1 || sink.notes[0].TxnID != old {
		t.Fatalf("attention: %+v (want exactly the old payment)", sink.notes)
	}
	_ = fresh
	if got := w.stateOf(old); got != txnstate.Captured {
		t.Fatalf("the old payment moved to %s: nothing should have guessed", got)
	}
}

func TestAttentionForAFinishedPaymentIsNotRaised(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	sink := &noteSink{}
	w.orch.SetAttention(sink)
	id := w.newTxn()
	w.pay(id, 100)
	if err := w.orch.RaiseAttention(context.Background(), id.String(), "late alarm"); err != nil || sink.count() != 0 {
		t.Fatalf("err=%v notes=%v", err, sink.notes)
	}
}

func TestEventAttentionPublishesTheNoteOnItsTopic(t *testing.T) {
	bus := eventbus.NewMemory()
	got := make(chan eventbus.Message, 1)
	go bus.Subscribe(context.Background(), eventbus.TopicTxnAttention, "t", func(_ context.Context, m eventbus.Message) error { got <- m; return nil })
	time.Sleep(50 * time.Millisecond)
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	id := w.stuck(txnstate.Captured, "H", time.Hour)
	w.orch.SetAttention(orchestrator.EventAttention{Bus: bus})
	if err := w.orch.RaiseAttention(context.Background(), id.String(), "the bank has no record of this hold"); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		var a openupiv1.TxnAttention
		if err := proto.Unmarshal(m.Value, &a); err != nil {
			t.Fatal(err)
		}
		if m.Key != id.String() || a.TxnId != id.String() || a.State != openupiv1.TxnState_TXN_STATE_CAPTURED ||
			a.Reason != "the bank has no record of this hold" || uint32(cell) != a.Cell {
			t.Fatalf("%+v key %s", &a, m.Key)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nothing was published")
	}
}

// After an outage there can be thousands of payments to resolve. One at a time,
// behind slow banks, that takes minutes; they must be resolved concurrently.
func TestAStuckBacklogIsResolvedConcurrently(t *testing.T) {
	const n = 120
	w := newWorld(t, bank.Profile{Delay: 30 * time.Millisecond}, bank.Profile{Delay: 30 * time.Millisecond})
	ids := make([]txnid.ID, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, w.crashedDeemed())
	}
	start := time.Now()
	processed, moved, err := w.orch.ResumeStuckN(context.Background(), 0, 1000)
	took := time.Since(start)
	if err != nil || processed != n || moved != n {
		t.Fatalf("processed %d moved %d err %v", processed, moved, err)
	}
	// Sequentially: 120 payments x at least two bank calls x 30ms is over 7 seconds.
	if took > 3*time.Second {
		t.Fatalf("%d payments took %s: they are not being resolved concurrently", n, took)
	}
	for _, id := range ids {
		if got := w.stateOf(id); !got.IsTerminal() {
			t.Fatalf("%s ended %s", id, got)
		}
	}
	t.Logf("%d stuck payments resolved in %s", n, took.Round(time.Millisecond))
}

// crashedDeemed is a DEEMED payment with a hold at the remitter and no credit,
// which resolution reverses.
func (w *world) crashedDeemed() txnid.ID {
	return w.crashedFor(txnstate.Deemed, true, false, true, 100)
}
