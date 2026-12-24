package e2e

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/ledger"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/storetest"
)

// chaosWorld has several accounts at each of two banks, so payments cross in
// both directions and some are on-us (same bank).
type chaosWorld struct {
	orch   *orchestrator.Orchestrator
	store  storetest.Store
	banks  map[string]*bank.Service
	vpas   []string
	budget int64 // total customer money, which must never change
}

func newChaosWorld(t *testing.T, seed int64, chaos func(seed int64) bank.Profile) *chaosWorld {
	t.Helper()
	cw := &chaosWorld{banks: map[string]*bank.Service{}}
	vpas := directory.NewVPAs()
	banks := directory.NewBanks()
	for _, bk := range []string{"bank-a", "bank-b"} {
		l := ledger.New(bk)
		for i := 0; i < 6; i++ {
			ref := fmt.Sprintf("%s-acct-%d", bk, i)
			l.Open(ref, ref, 50_000)
			cw.budget += 50_000
			vpa := fmt.Sprintf("u%d@%s", i, bk)
			vpas.Register(vpa, orchestrator.Account{BankID: bk, AccountRef: ref, Name: ref})
			cw.vpas = append(cw.vpas, vpa)
		}
		svc := bank.New(bk, l, bank.StaticPIN(pin), chaos(seed+int64(len(cw.banks))))
		cw.banks[bk] = svc
		banks.Register(bk, svc)
	}
	cw.store = testStore(t)
	cw.orch = orchestrator.New(
		orchestrator.Config{ParticipantID: "switch-1", Cell: cell, LegTimeout: 25 * time.Millisecond},
		vpas, banks, directory.Limits{}, cw.store, nil)
	return cw
}

// all returns every transaction, whatever the store.
func (cw *chaosWorld) all(t *testing.T) []*orchestrator.Txn {
	t.Helper()
	ctx := context.Background()
	ids, err := cw.store.Stuck(ctx, txnstate.States(), time.Now().Add(time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]*orchestrator.Txn, 0, len(ids))
	for _, id := range ids {
		tx, err := cw.store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, tx)
	}
	return out
}

func (cw *chaosWorld) heal() {
	for _, b := range cw.banks {
		b.SetProfile(bank.Profile{})
	}
}

// settle drives the sweeper until nothing is left to resolve.
func (cw *chaosWorld) settle(t *testing.T) {
	t.Helper()
	for i := 0; i < 20; i++ {
		if _, err := cw.orch.ResumeStuck(context.Background(), 0, 10_000); err != nil {
			t.Fatalf("sweep %d: %v", i, err)
		}
		pending := 0
		for _, tx := range cw.all(t) {
			if !tx.State.IsTerminal() {
				pending++
			}
		}
		if pending == 0 {
			return
		}
	}
	t.Fatal("transactions still unresolved after 20 sweeps")
}

// check asserts the properties that must hold once the network is quiet.
func (cw *chaosWorld) check(t *testing.T) {
	t.Helper()
	// 1. Money is conserved and nothing is left on hold.
	var total, held int64
	for _, b := range cw.banks {
		for ref := range accountsOf(b) {
			bal, h, _ := b.Ledger().Balance(ref)
			total += bal
			held += h
		}
		var sum int64
		for _, e := range b.Ledger().Entries() {
			sum += e.Delta
		}
		if sum != 0 {
			t.Fatalf("a journal sums to %d", sum)
		}
	}
	if total != cw.budget {
		t.Fatalf("money changed: have %d, started with %d", total, cw.budget)
	}
	if held != 0 {
		t.Fatalf("%d is still on hold", held)
	}

	// 2. Every transaction ended, and both banks agree with the outcome.
	counts := map[txnstate.State]int{}
	for _, tx := range cw.all(t) {
		counts[tx.State]++
		if !tx.State.IsTerminal() {
			t.Fatalf("%s ended in %s", tx.ID, tx.State)
		}
		if tx.Payer.BankID == "" { // declined before routing
			continue
		}
		rem := cw.banks[tx.Payer.BankID].Ledger().Status(tx.ID.String())
		ben := cw.banks[tx.Payee.BankID].Ledger().Status(tx.ID.String())
		switch tx.State {
		case txnstate.Success:
			if !rem.HoldPlaced || !rem.Captured || rem.Reversed || !ben.CreditPosted {
				t.Fatalf("%s SUCCESS but remitter=%+v beneficiary=%+v", tx.ID, rem, ben)
			}
		default: // DECLINED, FAILED, REVERSED: the customer must see no movement
			if ben.CreditPosted {
				t.Fatalf("%s %s but the beneficiary was credited", tx.ID, tx.State)
			}
			if rem.HoldPlaced && !rem.Reversed {
				t.Fatalf("%s %s but the hold was kept", tx.ID, tx.State)
			}
		}
	}
	t.Logf("outcomes: %v", counts)
}

func accountsOf(b *bank.Service) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < 6; i++ {
		for _, bk := range []string{"bank-a", "bank-b"} {
			ref := fmt.Sprintf("%s-acct-%d", bk, i)
			if _, _, err := b.Ledger().Balance(ref); err == nil {
				out[ref] = true
			}
		}
	}
	return out
}

func randomPayment(r *rand.Rand, cw *chaosWorld) (from, to string, amount int64) {
	from = cw.vpas[r.Intn(len(cw.vpas))]
	to = cw.vpas[r.Intn(len(cw.vpas))]
	return from, to, int64(100 + r.Intn(20_000)) // some will exceed the balance
}

// Random drops, lost replies, delayed requests and refused credits on both banks, many payments
// at once, some of them submitted several times. After healing and sweeping,
// the books must be exactly right. Seeds make a failure repeatable.
func TestChaos(t *testing.T) {
	for _, seed := range []int64{1, 2, 3, 4, 5} {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			cw := newChaosWorld(t, seed, func(s int64) bank.Profile {
				return bank.Profile{Chaos: &bank.Chaos{Seed: s, DropBefore: 0.06, DropAfter: 0.06, Late: 0.08, LateBy: 60 * time.Millisecond, RejectCredit: 0.10}}
			})
			r := rand.New(rand.NewSource(seed))

			var wg sync.WaitGroup
			for i := 0; i < 150; i++ {
				from, to, amt := randomPayment(r, cw)
				id, _ := txnid.New(cell, time.Now(), cryptoRand{})
				copies := 1 + r.Intn(3) // client retries
				for c := 0; c < copies; c++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_, err := cw.orch.Pay(context.Background(), payReq(id, "m1", from, to, amt, pin))
						if err != nil {
							t.Errorf("Pay: %v", err)
						}
					}()
				}
			}
			wg.Wait()

			cw.heal()
			cw.settle(t)
			time.Sleep(120 * time.Millisecond) // let delayed requests land: they must be refused
			cw.check(t)
		})
	}
}

// The same, but a bank is down for the whole run and only comes back after.
func TestChaosBankOutage(t *testing.T) {
	cw := newChaosWorld(t, 9, func(s int64) bank.Profile { return bank.Profile{} })
	cw.banks["bank-b"].SetProfile(bank.Profile{Drop: map[string]bank.DropMode{
		bank.OpValAdd: bank.DropBefore, bank.OpDebit: bank.DropBefore, bank.OpCredit: bank.DropAfter,
		bank.OpCapture: bank.DropBefore, bank.OpReversal: bank.DropBefore, bank.OpCheckTxn: bank.DropBefore,
	}})
	r := rand.New(rand.NewSource(9))
	var wg sync.WaitGroup
	for i := 0; i < 80; i++ {
		from, to, amt := randomPayment(r, cw)
		id, _ := txnid.New(cell, time.Now(), cryptoRand{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			cw.orch.Pay(context.Background(), payReq(id, "m1", from, to, amt, pin))
		}()
	}
	wg.Wait()

	// While the bank is still down, resolution must not guess.
	cw.orch.ResumeStuck(context.Background(), 0, 10_000)
	for _, tx := range cw.all(t) {
		if tx.State == txnstate.Success {
			continue
		}
		if tx.Payer.BankID == "bank-b" || tx.Payee.BankID == "bank-b" {
			if tx.State == txnstate.Reversed || tx.State == txnstate.Failed {
				// Only legitimate if bank-b was not needed to decide. A payment
				// that touches bank-b cannot be settled while bank-b is silent,
				// except where it was declined or failed before reaching it.
				if rem := cw.banks["bank-b"].Ledger().Status(tx.ID.String()); rem.CreditPosted {
					t.Fatalf("%s %s although bank-b credited it", tx.ID, tx.State)
				}
			}
		}
	}

	cw.heal()
	cw.settle(t)
	cw.check(t)
}

type cryptoRand struct{}

func (cryptoRand) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(rand.Intn(256))
	}
	return len(p), nil
}

var _ = openupiv1.ResponseCode_RESPONSE_CODE_OK
