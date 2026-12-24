package e2e

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// inProcessReporter reads a bank's report directly, standing in for the RPC.
type inProcessReporter map[string]*bank.Service

func (r inProcessReporter) Report(ctx context.Context, bankID string, from, to time.Time) ([]reconciliation.BankEntry, error) {
	resp, err := r[bankID].Report(ctx, &openupiv1.ReportRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", MsgId: "r"}, From: timestamppb.New(from), To: timestamppb.New(to)})
	if err != nil {
		return nil, err
	}
	var out []reconciliation.BankEntry
	for _, e := range resp.Entries {
		out = append(out, reconciliation.BankEntry{TxnID: e.TxnId, HoldPlaced: e.HoldPlaced, CreditPosted: e.CreditPosted,
			Captured: e.Captured, Reversed: e.Reversed, HoldMinor: e.HoldMinor, CreditMinor: e.CreditMinor, FirstSeen: e.FirstSeen.AsTime()})
	}
	return out, nil
}

// customerTotals sums the customers' funds per bank.
func (cw *chaosWorld) customerTotals() map[string]int64 {
	out := map[string]int64{}
	for id, b := range cw.banks {
		for ref := range accountsOf(b) {
			bal, _, _ := b.Ledger().Balance(ref)
			out[id] += bal
		}
	}
	return out
}

// After a chaotic run, settlement and reconciliation must agree with the banks' own books.
func TestBackOfficeAgreesWithTheBanksAfterChaos(t *testing.T) {
	cw := newChaosWorld(t, 42, func(s int64) bank.Profile {
		return bank.Profile{Chaos: &bank.Chaos{Seed: s, DropBefore: 0.06, DropAfter: 0.06, Late: 0.08, LateBy: 60 * time.Millisecond, RejectCredit: 0.10}}
	})
	start := cw.customerTotals()
	r := rand.New(rand.NewSource(42))
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		from, to, amt := randomPayment(r, cw)
		id, _ := txnid.New(cell, time.Now(), cryptoRand{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			cw.orch.Pay(context.Background(), payReq(id, "m1", from, to, amt, pin))
		}()
	}
	wg.Wait()
	cw.heal()
	cw.settle(t)
	time.Sleep(120 * time.Millisecond)
	cw.check(t)

	// Relay every event, then feed the back office from the bus alone.
	bus := eventbus.NewMemory()
	relay := &orchestrator.Relay{Outbox: cw.store, Bus: bus, Batch: 100_000}
	if _, err := relay.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	eng := settlement.New(settlement.Config{CycleLength: 24 * time.Hour}, settlement.NewMemory(), objectstore.Dir{Root: t.TempDir()}, bus,
		func() time.Time { return time.Now().Add(48 * time.Hour) })
	proj := reconciliation.NewProjection()
	for _, m := range bus.Messages(eventbus.TopicTxnEvents) {
		if err := eng.HandleTxnEvent(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		proj.Handle(context.Background(), m)
	}

	// 1. Settlement positions equal what each bank's customers really gained or lost.
	closed, err := eng.CloseDue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int64{}
	for _, c := range closed {
		for b, v := range c.Positions {
			pos[b] += v
		}
	}
	end := cw.customerTotals()
	for b := range cw.banks {
		if want := end[b] - start[b]; pos[b] != want {
			t.Fatalf("bank %s: settlement says %d, the bank's customers changed by %d", b, pos[b], want)
		}
	}
	t.Logf("settlement positions: %v (customers' net change matches)", pos)

	// 2. Reconciliation finds nothing.
	rec := reconciliation.New(reconciliation.Config{Grace: time.Minute, Banks: []string{"bank-a", "bank-b"}},
		proj, inProcessReporter(cw.banks), reconciliation.NewMemoryStore(), nil, nil)
	sum, err := rec.Run(context.Background(), time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Exceptions != 0 || sum.Checked == 0 || sum.Matched != sum.Checked {
		t.Fatalf("%+v", sum)
	}
	t.Logf("reconciled %d transactions, no exceptions", sum.Checked)

	// 3. Tamper with a bank behind the switch's back. Reconciliation must notice.
	ledgerB := cw.banks["bank-b"].Ledger()
	ledgerB.Credit("ghost-txn", "bank-b-acct-0", 7_777) // credit the switch never saw
	store := reconciliation.NewMemoryStore()
	rec = reconciliation.New(reconciliation.Config{Grace: time.Minute, Banks: []string{"bank-a", "bank-b"}},
		proj, inProcessReporter(cw.banks), store, nil, nil)
	sum, err = rec.Run(context.Background(), time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	open, _ := store.List(context.Background(), reconciliation.StatusOpen)
	if len(open) != 1 || open[0].Kind != reconciliation.KindOrphan || open[0].TxnID != "ghost-txn" || open[0].Amount != 7_777 {
		t.Fatalf("expected one orphan, got %+v", open)
	}
	_ = fmt.Sprint
}
