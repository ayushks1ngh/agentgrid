package e2e

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/metrics"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// steeredBank is a bank whose calls can be made to hang up or wait.
type steeredBank struct {
	orchestrator.Bank
	dead    atomic.Bool
	valadds atomic.Int64
	debits  atomic.Int64
	hold    chan struct{} // when set, ValAdd waits until it is closed
}

var errNoAnswer = errors.New("connection refused")

func (b *steeredBank) ValAdd(ctx context.Context, r *openupiv1.ValAddRequest) (*openupiv1.ValAddResponse, error) {
	b.valadds.Add(1)
	if b.hold != nil {
		<-b.hold
	}
	if b.dead.Load() {
		return nil, errNoAnswer
	}
	return b.Bank.ValAdd(ctx, r)
}

func (b *steeredBank) Debit(ctx context.Context, r *openupiv1.DebitRequest) (*openupiv1.DebitResponse, error) {
	b.debits.Add(1)
	if b.dead.Load() {
		return nil, errNoAnswer
	}
	return b.Bank.Debit(ctx, r)
}

// limited is a world whose switch has limits, with banks a test can steer and a clock it can move.
func limited(t *testing.T, lim orchestrator.Limits) (w *world, a, b *steeredBank, advance func(time.Duration), reg *metrics.Registry) {
	w = newWorld(t, bank.Profile{}, bank.Profile{})
	a, b = &steeredBank{Bank: w.bankA}, &steeredBank{Bank: w.bankB}
	banks := directory.NewBanks()
	banks.Register("bank-a", a)
	banks.Register("bank-b", b)
	var skew atomic.Int64
	w.orch = orchestrator.New(orchestrator.Config{ParticipantID: "switch-1", Cell: cell, LegTimeout: time.Second, Limits: lim},
		w.vpas, banks, directory.Limits{MaxPerTxn: 200_000}, w.store, func() time.Time { return time.Now().Add(time.Duration(skew.Load())) })
	reg = metrics.New()
	w.orch.SetMetrics(reg)
	return w, a, b, func(d time.Duration) { skew.Add(int64(d)) }, reg
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened: " + what)
		}
	}
}

func TestPastTheLimitAPaymentIsRefusedAndLeavesNothingBehind(t *testing.T) {
	w, _, b, _, reg := limited(t, orchestrator.Limits{InFlight: 2})
	b.hold = make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_SUCCESS, ok)
		}()
	}
	eventually(t, "two payments at the bank", func() bool { return b.valadds.Load() == 2 })

	id := w.newTxn()
	if _, err := w.orch.Pay(context.Background(), payReq(id, "m1", "alice@alpha", "bob@beta", 1_000, pin)); !errors.Is(err, orchestrator.ErrBusy) {
		t.Fatalf("got %v, want ErrBusy", err)
	}
	if _, err := w.store.Get(context.Background(), id); !errors.Is(err, orchestrator.ErrNotFound) {
		t.Fatalf("a refused payment left a record: %v", err)
	}
	close(b.hold) // the payments already in progress finish untouched
	wg.Wait()
	w.expectBalances(98_000, 0, 7_000)

	// The places are free again, and the refused id was never used up.
	w.expect(w.pay(id, 1_000), openupiv1.TxnState_TXN_STATE_SUCCESS, ok)
	w.expectBalances(97_000, 0, 8_000)
	var out strings.Builder
	reg.Write(context.Background(), &out)
	for _, want := range []string{`switch_payments_refused_total{reason="busy"} 1`, `switch_payments_total{state="SUCCESS",code="OK"} 3`, "switch_payments_in_flight 0"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, out.String())
		}
	}
}

// A burst is slowed, not refused, when a place comes free in time.
func TestAPaymentWaitsAMomentForAPlace(t *testing.T) {
	w, _, b, _, _ := limited(t, orchestrator.Limits{InFlight: 1, Wait: 5 * time.Second})
	b.hold = make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_SUCCESS, ok)
		}()
	}
	eventually(t, "one payment at the bank", func() bool { return b.valadds.Load() == 1 })
	time.Sleep(20 * time.Millisecond)
	if n := b.valadds.Load(); n != 1 {
		t.Fatalf("%d payments at the bank, want 1", n)
	}
	ctx, cancel := context.WithCancel(context.Background()) // a caller that hangs up stops waiting
	cancel()
	if _, err := w.orch.Pay(ctx, payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 1_000, pin)); !errors.Is(err, orchestrator.ErrBusy) {
		t.Fatalf("got %v, want ErrBusy", err)
	}
	close(b.hold)
	wg.Wait()
	w.expectBalances(98_000, 0, 7_000)
}

func TestOneSlowBankCannotTakeEveryPlace(t *testing.T) {
	w, _, b, _, _ := limited(t, orchestrator.Limits{InFlight: 10, PerBank: 1})
	b.hold = make(chan struct{})
	done := make(chan struct{})
	go func() { defer close(done); w.pay(w.newTxn(), 1_000) }()
	eventually(t, "a payment at the bank", func() bool { return b.valadds.Load() == 1 })
	w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE)
	close(b.hold)
	<-done
	w.expectBalances(99_000, 0, 6_000)
}

// Every payment sent to a dead payer's bank ends in doubt. After a few in a row
// the switch stops sending, and tries again without putting money in doubt.
func TestABankThatStopsAnsweringGetsNoDebitsUntilItAnswersAgain(t *testing.T) {
	w, a, _, advance, _ := limited(t, orchestrator.Limits{BankFailures: 3, BankCooldown: time.Minute})
	a.dead.Store(true)
	for i := 0; i < 3; i++ {
		w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
	}
	unavailable := func() {
		t.Helper()
		w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE)
	}
	calls := func() int64 { return a.valadds.Load() + a.debits.Load() }

	before := calls()
	unavailable()
	if calls() != before {
		t.Fatal("a payment reached a bank that is not answering")
	}
	advance(2 * time.Minute) // time to try: a harmless call, never a debit
	unavailable()
	if a.debits.Load() != 3 || a.valadds.Load() != 1 {
		t.Fatalf("debits %d, harmless calls %d; want 3 and 1", a.debits.Load(), a.valadds.Load())
	}
	unavailable() // the failed try starts a new wait
	if a.valadds.Load() != 1 {
		t.Fatal("tried again without waiting")
	}

	a.dead.Store(false)
	advance(2 * time.Minute)
	w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_SUCCESS, ok)
	w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_SUCCESS, ok)
	w.expectBalances(98_000, 0, 7_000)
}

// Nothing after the debit is refused: recovery reaches a bank new payments are kept from.
func TestRecoveryStillReachesABankThatNewPaymentsAreKeptFrom(t *testing.T) {
	w, a, _, _, _ := limited(t, orchestrator.Limits{InFlight: 1, PerBank: 1, BankFailures: 1, BankCooldown: time.Hour})
	a.dead.Store(true)
	id := w.newTxn()
	w.expect(w.pay(id, 1_000), openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED)
	a.dead.Store(false)
	if err := w.orch.Resume(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	got, _ := w.store.Get(context.Background(), id)
	if !got.State.IsTerminal() {
		t.Fatalf("still %s", got.State)
	}
	// The bank answered recovery, so it is open to payments again at once.
	w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_SUCCESS, ok)
}

// A caller that hangs up is not a bank that does not answer.
func TestACallerThatGivesUpDoesNotCountAgainstTheBank(t *testing.T) {
	w, _, b, _, _ := limited(t, orchestrator.Limits{BankFailures: 1, BankCooldown: time.Hour})
	b.hold = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.orch.Pay(ctx, payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 1_000, pin))
	}()
	eventually(t, "the payment at the bank", func() bool { return b.valadds.Load() == 1 })
	cancel()
	b.dead.Store(true)
	close(b.hold)
	<-done
	b.dead.Store(false)
	w.expect(w.pay(w.newTxn(), 1_000), openupiv1.TxnState_TXN_STATE_SUCCESS, ok)
}
