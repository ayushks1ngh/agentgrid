package e2e

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
)

func (w *world) heal() {
	w.bankA.SetProfile(bank.Profile{})
	w.bankB.SetProfile(bank.Profile{})
}

func (w *world) resume(id txnid.ID) {
	w.t.Helper()
	if err := w.orch.Resume(context.Background(), id); err != nil {
		w.t.Fatalf("Resume: %v", err)
	}
}

func (w *world) stateOf(id txnid.ID) txnstate.State {
	w.t.Helper()
	st, err := w.orch.GetTxnStatus(context.Background(), &openupiv1.GetTxnStatusRequest{Header: &openupiv1.Header{TxnId: id.String(), MsgId: "s"}})
	if err != nil {
		w.t.Fatal(err)
	}
	return txnstate.State(st.State)
}

// The remitter placed the hold but its reply was lost. Nothing was credited.
// Resolution must release the hold, using the hold reference the switch never saw.
func TestResumeLostDebitReplyReversesTheHold(t *testing.T) {
	w := newWorld(t, bank.Profile{Drop: map[string]bank.DropMode{bank.OpDebit: bank.DropAfter}}, bank.Profile{})
	id := w.newTxn()
	w.expect(w.pay(id, 25_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
	w.expectBalances(100_000, 25_000, 5_000)

	w.heal()
	w.resume(id)

	if got := w.stateOf(id); got != txnstate.Reversed {
		t.Fatalf("got %s, want REVERSED", got)
	}
	w.expectBalances(100_000, 0, 5_000) // hold released, nobody paid
	w.expectJournalsBalance()
}

// The credit posted but its reply was lost. The payment actually succeeded.
func TestResumeLostCreditReplyCompletesThePayment(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	id := w.newTxn()
	w.expect(w.pay(id, 25_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)

	w.heal()
	w.resume(id)

	if got := w.stateOf(id); got != txnstate.Success {
		t.Fatalf("got %s, want SUCCESS", got)
	}
	w.expectBalances(75_000, 0, 30_000)
	w.expectJournalsBalance()
}

// The debit request never reached the remitter. Resolution fails the payment,
// and the fence refuses the debit if it turns up late.
func TestResumeFencesALateDebit(t *testing.T) {
	w := newWorld(t, bank.Profile{Drop: map[string]bank.DropMode{bank.OpDebit: bank.DropBefore}}, bank.Profile{})
	id := w.newTxn()
	w.expect(w.pay(id, 25_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)

	w.heal()
	w.resume(id)
	if got := w.stateOf(id); got != txnstate.Failed {
		t.Fatalf("got %s, want FAILED", got)
	}

	// The delayed Debit finally arrives.
	late, err := w.bankA.Debit(context.Background(), &openupiv1.DebitRequest{
		Header:     &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: "debit"},
		AccountRef: "acct-alice", Amount: &openupiv1.Amount{MinorUnits: 25_000, Currency: inr}, EncryptedPinBlock: []byte(pin),
	})
	if err != nil || late.Code != openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED {
		t.Fatalf("late debit: %v %v", late, err)
	}
	w.expectBalances(100_000, 0, 5_000)
}

// The credit request never reached the beneficiary. Resolution reverses the
// hold, and the fence stops the credit if it turns up late, which would
// otherwise create money.
func TestResumeFencesALateCredit(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropBefore}})
	id := w.newTxn()
	w.expect(w.pay(id, 25_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)

	w.heal()
	w.resume(id)
	if got := w.stateOf(id); got != txnstate.Reversed {
		t.Fatalf("got %s, want REVERSED", got)
	}

	late, err := w.bankB.Credit(context.Background(), &openupiv1.CreditRequest{
		Header:     &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: "credit"},
		AccountRef: "acct-bob", Amount: &openupiv1.Amount{MinorUnits: 25_000, Currency: inr},
	})
	if err != nil || late.Code != openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED {
		t.Fatalf("late credit: %v %v", late, err)
	}
	w.expectBalances(100_000, 0, 5_000)
	w.expectJournalsBalance()
}

// The credit posted, then the capture failed. It must be retried, not reversed.
func TestResumeRetriesAFailedCapture(t *testing.T) {
	w := newWorld(t, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCapture: bank.DropBefore}}, bank.Profile{})
	id := w.newTxn()
	w.expect(w.pay(id, 25_000), openupiv1.TxnState_TXN_STATE_CAPTURED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
	w.expectBalances(100_000, 25_000, 30_000) // credited, still held

	w.heal()
	w.resume(id)

	if got := w.stateOf(id); got != txnstate.Success {
		t.Fatalf("got %s, want SUCCESS", got)
	}
	w.expectBalances(75_000, 0, 30_000)
	w.expectJournalsBalance()
}

// The credit was refused and the reversal itself failed. Keep trying.
func TestResumeRetriesAFailedReversal(t *testing.T) {
	w := newWorld(t,
		bank.Profile{Drop: map[string]bank.DropMode{bank.OpReversal: bank.DropBefore}},
		bank.Profile{RejectCredit: openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED})
	id := w.newTxn()
	w.pay(id, 25_000)
	if got := w.stateOf(id); got != txnstate.Reversing {
		t.Fatalf("got %s, want REVERSING", got)
	}
	w.expectBalances(100_000, 25_000, 5_000)

	w.heal()
	w.resume(id)

	if got := w.stateOf(id); got != txnstate.Reversed {
		t.Fatalf("got %s, want REVERSED", got)
	}
	w.expectBalances(100_000, 0, 5_000)
}

// If the banks cannot be reached, the transaction stays DEEMED. It is never guessed.
func TestResumeStaysDeemedWhileBanksAreSilent(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	id := w.newTxn()
	w.pay(id, 25_000)

	w.bankA.SetProfile(bank.Profile{Drop: map[string]bank.DropMode{bank.OpCheckTxn: bank.DropBefore}})
	if err := w.orch.Resume(context.Background(), id); err == nil {
		t.Fatal("want an error while CheckTxn gets no answer")
	}
	if got := w.stateOf(id); got != txnstate.Deemed {
		t.Fatalf("got %s, want DEEMED", got)
	}
}

func TestResumeIgnoresTerminalTransactions(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	id := w.newTxn()
	w.pay(id, 100)
	before := len(w.store.Events())
	w.resume(id)
	if len(w.store.Events()) != before || w.stateOf(id) != txnstate.Success {
		t.Fatal("a finished transaction must be left alone")
	}
}

func TestResumeStuckSweepsEverything(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	var ids []txnid.ID
	for i := 0; i < 5; i++ {
		id := w.newTxn()
		ids = append(ids, id)
		w.pay(id, 1_000)
	}
	w.heal()

	moved, err := w.orch.ResumeStuck(context.Background(), 0, 100)
	if err != nil || moved != 5 {
		t.Fatalf("moved %d, err %v", moved, err)
	}
	for _, id := range ids {
		if got := w.stateOf(id); got != txnstate.Success {
			t.Fatalf("%s: %s", id, got)
		}
	}
	if moved, _ := w.orch.ResumeStuck(context.Background(), 0, 100); moved != 0 {
		t.Fatalf("second sweep moved %d", moved)
	}
	w.expectBalances(100_000-5_000, 0, 5_000+5_000)
}

func TestBackgroundResumerFixesStuckPayments(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	id := w.newTxn()
	w.pay(id, 5_000)
	w.heal()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.orch.RunResumer(ctx, 10*time.Millisecond, 0, time.Hour, 100, slog.New(slog.NewTextHandler(io.Discard, nil)))

	deadline := time.Now().Add(2 * time.Second)
	for w.stateOf(id) != txnstate.Success {
		if time.Now().After(deadline) {
			t.Fatalf("still %s after 2s", w.stateOf(id))
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.expectBalances(95_000, 0, 10_000)
}
