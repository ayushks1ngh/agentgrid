package e2e

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

func TestHappyPath(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	id := w.newTxn()

	resp := w.pay(id, 25_000)

	w.expect(resp, openupiv1.TxnState_TXN_STATE_SUCCESS, ok)
	w.expectBalances(75_000, 0, 30_000)
	w.expectJournalsBalance()

	// Every step went through the outbox, in order.
	var got []txnstate.State
	for _, e := range w.store.Events() {
		got = append(got, e.To)
	}
	want := []txnstate.State{txnstate.Validated, txnstate.DebitHeld, txnstate.CreditSent, txnstate.Captured, txnstate.Success}
	if len(got) != len(want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events %v, want %v", got, want)
		}
	}

	st, err := w.orch.GetTxnStatus(context.Background(), &openupiv1.GetTxnStatusRequest{Header: resp.Header})
	if err != nil || st.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("status: %v, %v", st, err)
	}
}

func TestRetryIsIdempotent(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	id := w.newTxn()

	first := w.pay(id, 10_000)
	again := w.pay(id, 10_000) // same txn_id and msg_id

	w.expect(again, first.State, first.Code)
	w.expectBalances(90_000, 0, 15_000) // moved once, not twice
	if n := len(w.store.Events()); n != 5 {
		t.Fatalf("a retry must not add events, have %d", n)
	}
}

func TestSameTxnDifferentMessageIsDuplicate(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	id := w.newTxn()
	w.pay(id, 10_000)

	resp, err := w.orch.Pay(context.Background(), payReq(id, "m2", "alice@alpha", "bob@beta", 10_000, pin))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Code != openupiv1.ResponseCode_RESPONSE_CODE_DUPLICATE {
		t.Fatalf("got %s, want DUPLICATE", resp.Code)
	}
	w.expectBalances(90_000, 0, 15_000)
}

func TestDeclines(t *testing.T) {
	cases := []struct {
		name     string
		from, to string
		amount   int64
		want     openupiv1.ResponseCode
	}{
		{"unknown payee", "alice@alpha", "nobody@beta", 100, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA},
		{"unknown payer", "ghost@alpha", "bob@beta", 100, openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA},
		{"over the per-transaction limit", "alice@alpha", "bob@beta", 200_001, openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED},
		{"zero amount", "alice@alpha", "bob@beta", 0, openupiv1.ResponseCode_RESPONSE_CODE_RISK_DECLINED},
		{"negative amount", "alice@alpha", "bob@beta", -5, openupiv1.ResponseCode_RESPONSE_CODE_RISK_DECLINED},
		{"paying yourself", "alice@alpha", "alice@alpha", 100, openupiv1.ResponseCode_RESPONSE_CODE_RISK_DECLINED},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, bank.Profile{}, bank.Profile{})
			resp, err := w.orch.Pay(context.Background(), payReq(w.newTxn(), "m1", c.from, c.to, c.amount, pin))
			if err != nil {
				t.Fatal(err)
			}
			w.expect(resp, openupiv1.TxnState_TXN_STATE_DECLINED, c.want)
			w.expectBalances(100_000, 0, 5_000)
		})
	}
}

func TestBankRefusesTheDebit(t *testing.T) {
	t.Run("insufficient funds", func(t *testing.T) {
		w := newWorld(t, bank.Profile{}, bank.Profile{})
		w.expect(w.pay(w.newTxn(), 150_000), openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS)
		w.expectBalances(100_000, 0, 5_000)
	})
	t.Run("wrong pin, then locked", func(t *testing.T) {
		w := newWorld(t, bank.Profile{}, bank.Profile{})
		try := func() *openupiv1.PayResponse {
			r, err := w.orch.Pay(context.Background(), payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 100, "0000"))
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		w.expect(try(), openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN)
		w.expect(try(), openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN)
		w.expect(try(), openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.ResponseCode_RESPONSE_CODE_PIN_ATTEMPTS_EXCEEDED)
		// Even the right PIN is refused once the account is locked.
		w.expect(w.pay(w.newTxn(), 100), openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED)
		w.expectBalances(100_000, 0, 5_000)
	})
}

func TestFailedCreditReleasesTheHold(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{RejectCredit: openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED})
	id := w.newTxn()

	resp := w.pay(id, 25_000)

	w.expect(resp, openupiv1.TxnState_TXN_STATE_REVERSED, openupiv1.ResponseCode_RESPONSE_CODE_ACCOUNT_BLOCKED)
	w.expectBalances(100_000, 0, 5_000) // the customer sees no debit
	if c := w.check(w.bankA, id); !c.HoldPlaced || !c.Reversed || c.Captured {
		t.Fatalf("remitter check: %+v", c)
	}
	w.expectJournalsBalance()
}

// The dangerous case: the bank did the work and the reply was lost.
func TestLostDebitReplyIsDeemedNotFailed(t *testing.T) {
	w := newWorld(t, bank.Profile{Drop: map[string]bank.DropMode{bank.OpDebit: bank.DropAfter}}, bank.Profile{})
	id := w.newTxn()

	resp := w.pay(id, 25_000)

	w.expect(resp, openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
	if c := w.check(w.bankA, id); !c.HoldPlaced || c.Captured {
		t.Fatalf("the hold must exist at the bank: %+v", c)
	}
	w.expectBalances(100_000, 25_000, 5_000) // held, not taken, nothing credited
}

func TestLostCreditReplyIsDeemedAndCheckTxnShowsTheTruth(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{Drop: map[string]bank.DropMode{bank.OpCredit: bank.DropAfter}})
	id := w.newTxn()

	resp := w.pay(id, 25_000)

	w.expect(resp, openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
	if c := w.check(w.bankB, id); !c.CreditPosted {
		t.Fatalf("beneficiary did credit: %+v", c)
	}
	if c := w.check(w.bankA, id); !c.HoldPlaced || c.Captured {
		t.Fatalf("remitter holds, has not captured: %+v", c)
	}
	// The state machine allows the resolution CheckTxn would drive.
	if s, err := txnstate.Next(txnstate.Deemed, txnstate.EvCheckCredited); err != nil || s != txnstate.Captured {
		t.Fatalf("DEEMED + CHECK_CREDITED: %v %v", s, err)
	}
}

func TestSlowBankIsDeemedWhenItMissesTheDeadline(t *testing.T) {
	w := newWorld(t, bank.Profile{Delay: 500 * time.Millisecond}, bank.Profile{})
	start := time.Now()
	resp := w.pay(w.newTxn(), 100)
	if time.Since(start) > 400*time.Millisecond {
		t.Fatal("the leg timeout must bound the call")
	}
	// ValAdd goes to bank B (fast); the debit to bank A is slow and times out.
	w.expect(resp, openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
}

func TestWrongCellAndBadIDs(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	other, _ := txnid.New(cell+1, time.Now(), randReader{})
	if _, err := w.orch.Pay(context.Background(), payReq(other, "m1", "alice@alpha", "bob@beta", 100, pin)); !errors.Is(err, orchestrator.ErrWrongCell) {
		t.Fatalf("got %v, want ErrWrongCell", err)
	}
	bad := payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 100, pin)
	bad.Header.TxnId = "not-an-id"
	if _, err := w.orch.Pay(context.Background(), bad); !errors.Is(err, orchestrator.ErrBadID) {
		t.Fatalf("got %v, want ErrBadID", err)
	}
	noMsg := payReq(w.newTxn(), "", "alice@alpha", "bob@beta", 100, pin)
	if _, err := w.orch.Pay(context.Background(), noMsg); !errors.Is(err, orchestrator.ErrBadID) {
		t.Fatalf("got %v, want ErrBadID", err)
	}
}

type randReader struct{}

func (randReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(i + 1)
	}
	return len(p), nil
}

// Many payments at once: money is conserved and every one ends terminal.
func TestConcurrentPaymentsConserveMoney(t *testing.T) {
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	const n, each = 60, 1_000 // 60.00 in total out of 1000.00
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := w.newTxn()
			if r := w.pay(id, each); r.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
				t.Errorf("got %s/%s", r.State, r.Code)
			}
		}()
	}
	wg.Wait()
	w.expectBalances(100_000-n*each, 0, 5_000+n*each)
	w.expectJournalsBalance()
}

func TestProtoStatesMatchTheStateMachine(t *testing.T) {
	for _, s := range txnstate.States() {
		name := openupiv1.TxnState(s).String()
		if name != "TXN_STATE_"+s.String() {
			t.Errorf("state %s is %s in the proto", s, name)
		}
	}
}
