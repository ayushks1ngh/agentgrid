package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/foreignbank"
	"github.com/ayushks1ngh/npci/bank/httpbank"
	"github.com/ayushks1ngh/npci/bank/ledger"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// A bank with its own API, reached through a declarative adapter, takes part in
// a payment like any other: the switch cannot tell the difference, and a lost
// or refused reply from the foreign bank ends in the same safe states.
func TestABankBehindADeclarativeAdapterTakesPartInPayments(t *testing.T) {
	// bank-a is a sample bank; bank-b has the foreign API (backed by its own ledger).
	la := ledger.New("A")
	la.Open("acct-alice", "Alice", 100_000)
	a := bank.New("bank-a", la, bank.StaticPIN(pin), bank.Profile{})

	lf := ledger.New("F")
	lf.Open("acct-bob", "Bob", 5_000)
	fb := bank.New("bank-f", lf, bank.StaticPIN(pin), bank.Profile{})
	var creditHits atomic.Int32
	failCredit := atomic.Bool{}
	inner := foreignbank.Handler(fb)
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/credits" {
			creditHits.Add(1)
			if failCredit.Load() {
				w.WriteHeader(http.StatusBadGateway) // the bank's own API is down
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
	defer foreign.Close()
	spec, err := httpbank.Parse([]byte(foreignbank.Spec("bank-b")))
	if err != nil {
		t.Fatal(err)
	}
	gw, err := httpbank.New(httpbank.Config{Spec: spec, BaseURL: foreign.URL, Secret: func(string) (string, bool) { return foreignbank.APIKey, true }})
	if err != nil {
		t.Fatal(err)
	}

	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	banks := directory.NewBanks()
	banks.Register("bank-a", a)
	banks.Register("bank-b", gw)
	o := orchestrator.New(orchestrator.Config{ParticipantID: "switch-1", Cell: cell, LegTimeout: 2 * time.Second},
		vpas, banks, directory.Limits{MaxPerTxn: 200_000}, memstore.New(), nil)
	w := &world{t: t, orch: o}
	w.seq.Store(1000)

	// A normal payment.
	id := w.newTxn()
	resp, err := o.Pay(context.Background(), payReq(id, "m1", "alice@alpha", "bob@beta", 5_000, pin))
	if err != nil || resp.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("%v %v", resp, err)
	}
	if bal, _, _ := lf.Balance("acct-bob"); bal != 10_000 {
		t.Fatalf("bob has %d", bal)
	}
	if bal, held, _ := la.Balance("acct-alice"); bal != 95_000 || held != 0 {
		t.Fatalf("alice has %d held %d", bal, held)
	}
	// The same payment again (a retry) moves nothing more.
	if r2, _ := o.Pay(context.Background(), payReq(id, "m1", "alice@alpha", "bob@beta", 5_000, pin)); r2.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("%v", r2)
	}
	if bal, _, _ := lf.Balance("acct-bob"); bal != 10_000 {
		t.Fatalf("a retry credited again: %d", bal)
	}

	// Wrong PIN and insufficient funds are declines the adapter reports faithfully.
	if r, _ := o.Pay(context.Background(), payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 5_000, "0000")); r.Code != openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN {
		t.Fatalf("%v", r)
	}
	if r, _ := o.Pay(context.Background(), payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 190_000, pin)); r.State == openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("a payment beyond the balance succeeded: %v", r)
	}

	// The foreign bank's API fails during the credit: the payment is not left
	// half done, and the payer's money is not lost (reversed, or held for review).
	failCredit.Store(true)
	before, _, _ := la.Balance("acct-alice")
	r, _ := o.Pay(context.Background(), payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 1_000, pin))
	if r.State == openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("a payment succeeded although the credit failed: %v", r)
	}
	if bal, _, _ := lf.Balance("acct-bob"); bal != 10_000 {
		t.Fatalf("bob was credited by a failed call: %d", bal)
	}
	// A failed call is a lost reply: the payment is DEEMED, to be resolved by asking
	// the banks (never declared failed on a guess), and nothing was captured.
	if r.State != openupiv1.TxnState_TXN_STATE_DEEMED {
		t.Fatalf("state %v, want DEEMED", r.State)
	}
	if bal, _, _ := la.Balance("acct-alice"); bal != before {
		t.Fatalf("alice's balance moved from %d to %d", before, bal)
	}
}
