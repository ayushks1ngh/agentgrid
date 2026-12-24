package e2e

import (
	"crypto/rand"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"context"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/ledger"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

const (
	cell = txnid.Cell(7)
	pin  = "1234"
	inr  = "INR"
)

// world is a switch with two sample banks wired in process.
type world struct {
	t     *testing.T
	orch  *orchestrator.Orchestrator
	store *memstore.Store
	bankA *bank.Service // remitter: alice@alpha has 1000.00
	bankB *bank.Service // beneficiary: bob@beta has 50.00
	seq   atomic.Int64
	vpas  *directory.VPAs
	banks *directory.Banks
}

func newWorld(t *testing.T, profileA, profileB bank.Profile) *world {
	t.Helper()
	la, lb := ledger.New("A"), ledger.New("B")
	la.Open("acct-alice", "Alice", 100_000)
	lb.Open("acct-bob", "Bob", 5_000)
	a := bank.New("bank-a", la, bank.StaticPIN(pin), profileA)
	b := bank.New("bank-b", lb, bank.StaticPIN(pin), profileB)

	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	banks := directory.NewBanks()
	banks.Register("bank-a", a)
	banks.Register("bank-b", b)

	st := memstore.New()
	o := orchestrator.New(
		orchestrator.Config{ParticipantID: "switch-1", Cell: cell, LegTimeout: 100 * time.Millisecond},
		vpas, banks, directory.Limits{MaxPerTxn: 200_000}, st, nil)
	return &world{t: t, orch: o, store: st, bankA: a, bankB: b, vpas: vpas, banks: banks}
}

func (w *world) newTxn() txnid.ID {
	id, err := txnid.New(cell, time.Now(), rand.Reader)
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func payReq(id txnid.ID, msgID, from, to string, minor int64, pinBlock string) *openupiv1.PayRequest {
	return &openupiv1.PayRequest{
		Header:            &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: msgID, ParticipantId: "psp-alpha"},
		PayerVpa:          from,
		PayeeVpa:          to,
		Amount:            &openupiv1.Amount{MinorUnits: minor, Currency: inr},
		EncryptedPinBlock: []byte(pinBlock),
	}
}

func (w *world) pay(id txnid.ID, minor int64) *openupiv1.PayResponse {
	w.t.Helper()
	resp, err := w.orch.Pay(context.Background(), payReq(id, "m1", "alice@alpha", "bob@beta", minor, pin))
	if err != nil {
		w.t.Fatalf("Pay: %v", err)
	}
	return resp
}

func (w *world) balances() (alice, aliceHeld, bob int64) {
	w.t.Helper()
	a, h, err := w.bankA.Ledger().Balance("acct-alice")
	if err != nil {
		w.t.Fatal(err)
	}
	b, _, err := w.bankB.Ledger().Balance("acct-bob")
	if err != nil {
		w.t.Fatal(err)
	}
	return a, h, b
}

func (w *world) expect(resp *openupiv1.PayResponse, state openupiv1.TxnState, code openupiv1.ResponseCode) {
	w.t.Helper()
	if resp.GetState() != state || resp.GetCode() != code {
		w.t.Fatalf("got %s/%s, want %s/%s", resp.GetState(), resp.GetCode(), state, code)
	}
}

func (w *world) expectBalances(alice, held, bob int64) {
	w.t.Helper()
	a, h, b := w.balances()
	if a != alice || h != held || b != bob {
		w.t.Fatalf("balances alice=%d held=%d bob=%d, want %d/%d/%d", a, h, b, alice, held, bob)
	}
}

func (w *world) expectJournalsBalance() {
	w.t.Helper()
	for name, l := range map[string]*ledger.Ledger{"A": w.bankA.Ledger(), "B": w.bankB.Ledger()} {
		var sum int64
		for _, e := range l.Entries() {
			sum += e.Delta
		}
		if sum != 0 {
			w.t.Fatalf("bank %s journal sums to %d, want 0", name, sum)
		}
	}
}

func (w *world) check(b *bank.Service, id txnid.ID) *openupiv1.CheckTxnResponse {
	w.t.Helper()
	r, err := b.CheckTxn(context.Background(), &openupiv1.CheckTxnRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: fmt.Sprintf("chk-%d", w.seq.Add(1))},
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

var ok = openupiv1.ResponseCode_RESPONSE_CODE_OK
