package e2e

import (
	"context"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// The switch process can die between any two steps of a payment. These tests
// leave a payment in each state it could be stranded in, with the banks holding
// exactly the facts that a real crash at that point would have left, and check
// where RecoverAbandoned sends it and that no money is created or lost.

const crashAmount = 10_000 // minor units

func (w *world) crashed(state txnstate.State, hold, credit, recordedHold bool) txnid.ID {
	return w.crashedFor(state, hold, credit, recordedHold, crashAmount)
}

func (w *world) crashedFor(state txnstate.State, hold, credit, recordedHold bool, amount int64) txnid.ID {
	w.t.Helper()
	id := w.newTxn()
	old := time.Now().Add(-time.Hour)
	tx := &orchestrator.Txn{
		ID: id, PayMsgID: "m1", State: state, PayerVPA: "alice@alpha", PayeeVPA: "bob@beta",
		Amount: &openupiv1.Amount{MinorUnits: amount, Currency: inr}, PSPID: "psp-alpha",
		Payer:     orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"},
		Payee:     orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"},
		CreatedAt: old, UpdatedAt: old,
	}
	if hold {
		ref, code := w.bankA.Ledger().Hold(id.String(), "acct-alice", amount)
		if code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
			w.t.Fatalf("hold: %v", code)
		}
		if recordedHold {
			tx.HoldRef = ref
		}
	}
	if credit {
		if _, code := w.bankB.Ledger().Credit(id.String(), "acct-bob", amount); code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
			w.t.Fatalf("credit: %v", code)
		}
	}
	if _, _, err := w.store.Create(context.Background(), tx); err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) recover(age time.Duration) int {
	w.t.Helper()
	n, err := w.orch.RecoverAbandoned(context.Background(), age, 100)
	if err != nil {
		w.t.Fatalf("RecoverAbandoned: %v", err)
	}
	return n
}

func (w *world) total() int64 {
	a, _, b := w.balances()
	return a + b
}

func TestAPaymentLeftInEachMidFlightStateIsResolvedAndNoMoneyMoves(t *testing.T) {
	const alice, bob = 100_000, 5_000
	cases := []struct {
		name                       string
		state                      txnstate.State
		hold, credit, recordedHold bool
		want                       txnstate.State
		aliceAfter, heldAfter, bob int64
	}{
		{"INITIATED, nothing happened", txnstate.Initiated, false, false, false, txnstate.Declined, alice, 0, bob},
		{"VALIDATED, died before the debit", txnstate.Validated, false, false, false, txnstate.Failed, alice, 0, bob},
		{"VALIDATED, the bank held but the reply was never recorded", txnstate.Validated, true, false, false, txnstate.Reversed, alice, 0, bob},
		{"DEBIT_HELD, died before sending the credit", txnstate.DebitHeld, true, false, true, txnstate.Reversed, alice, 0, bob},
		{"CREDIT_SENT, credit never posted", txnstate.CreditSent, true, false, true, txnstate.Reversed, alice, 0, bob},
		{"CREDIT_SENT, credit posted but not recorded", txnstate.CreditSent, true, true, true, txnstate.Success, alice - crashAmount, 0, bob + crashAmount},
		{"DEBIT_HELD, credit posted but never recorded", txnstate.DebitHeld, true, true, true, txnstate.Success, alice - crashAmount, 0, bob + crashAmount},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, bank.Profile{}, bank.Profile{})
			id := w.crashed(c.state, c.hold, c.credit, c.recordedHold)
			if c.hold {
				w.expectBalances(alice, crashAmount, bob+map[bool]int64{true: crashAmount, false: 0}[c.credit])
			}
			if n := w.recover(time.Minute); n != 1 {
				t.Fatalf("took over %d transactions, want 1", n)
			}
			if got := w.stateOf(id); got != c.want {
				t.Fatalf("ended %s, want %s", got, c.want)
			}
			w.expectBalances(c.aliceAfter, c.heldAfter, c.bob)
			if got := w.total(); got != alice+bob {
				t.Fatalf("money in the system is %d, was %d", got, alice+bob)
			}
			// Doing it again changes nothing.
			if n := w.recover(time.Minute); n != 0 {
				t.Fatalf("a second pass took over %d", n)
			}
			w.expectBalances(c.aliceAfter, c.heldAfter, c.bob)
		})
	}
}

func TestRecentTransactionsAreLeftAlone(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	id := w.crashed(txnstate.DebitHeld, true, false, true)
	// Make it recent: a payment that is still being processed looks like this.
	tx, _ := w.store.Get(context.Background(), id)
	tx.UpdatedAt = time.Now()
	if err := w.store.Save(context.Background(), tx, orchestrator.Event{TxnID: id, From: txnstate.DebitHeld, To: txnstate.DebitHeld}); err != nil {
		t.Skipf("cannot refresh the record in this store: %v", err)
	}
	if n := w.recover(time.Minute); n != 0 {
		t.Fatalf("took over %d recent transactions", n)
	}
}

// After recovery decides a payment did not happen, a credit that was delayed in
// the network must not slip in and create money.
func TestALateCreditAfterRecoveryIsRefused(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	id := w.crashed(txnstate.CreditSent, true, false, true)
	w.recover(time.Minute)
	if got := w.stateOf(id); got != txnstate.Reversed {
		t.Fatalf("ended %s", got)
	}
	_, code := w.bankB.Ledger().Credit(id.String(), "acct-bob", crashAmount)
	if code != openupiv1.ResponseCode_RESPONSE_CODE_TXN_CANCELLED {
		t.Fatalf("a late credit got %v; the fence should refuse it", code)
	}
	if w.total() != 105_000 {
		t.Fatalf("money in the system is %d", w.total())
	}
}

// Taking over a payment that is slow but alive must be safe: whichever side wins,
// the payment ends once, in one state, with the banks agreeing and no money made
// or lost. Repeated, because the interesting interleavings are rare.
func TestTakingOverAPaymentThatIsStillRunningIsSafe(t *testing.T) {
	var tookOver, ended = 0, map[txnstate.State]int{}
	for round := 0; round < 80; round++ {
		// Both banks are slow, so a payment takes about 100ms and the takeover
		// can land on any step of it.
		w := newWorld(t, bank.Profile{Delay: 25 * time.Millisecond}, bank.Profile{Delay: 25 * time.Millisecond})
		id := w.newTxn()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.orch.Pay(context.Background(), payReq(id, "m1", "alice@alpha", "bob@beta", crashAmount, pin))
		}()
		// Take over while the payment is part-way through its bank legs.
		time.Sleep(time.Duration(5+(round*17)%110) * time.Millisecond)
		if n, _ := w.orch.RecoverAbandoned(context.Background(), 0, 100); n > 0 {
			tookOver++
		}
		wg.Wait()
		// Let any follow-up (resolving a DEEMED transaction) finish.
		for i := 0; i < 5; i++ {
			w.orch.ResumeStuck(context.Background(), 0, 100)
			w.orch.RecoverAbandoned(context.Background(), 0, 100)
		}
		final := w.stateOf(id)
		ended[final]++
		a, held, b := w.balances()
		if !final.IsTerminal() {
			t.Fatalf("round %d: ended in %s", round, final)
		}
		if a+b != 105_000 {
			t.Fatalf("round %d: money is %d (alice %d held %d bob %d)", round, a+b, a, held, b)
		}
		if held != 0 {
			t.Fatalf("round %d: %d left on hold after %s", round, held, final)
		}
		switch final {
		case txnstate.Success:
			if a != 100_000-crashAmount || b != 5_000+crashAmount {
				t.Fatalf("round %d: SUCCESS but alice %d bob %d", round, a, b)
			}
		default:
			if a != 100_000 || b != 5_000 {
				t.Fatalf("round %d: %s but alice %d bob %d: money moved without a success", round, final, a, b)
			}
		}
	}
	t.Logf("80 rounds: %d took over a running payment; endings %v", tookOver, ended)
	if tookOver < 25 {
		t.Fatalf("only %d of 80 rounds took over a payment that was still running: the test is not exercising the race", tookOver)
	}
}
