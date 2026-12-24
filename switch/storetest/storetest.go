// Package storetest is the contract every orchestrator store must pass. Run it
// from the adapter's own tests.
package storetest

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// Store is what an adapter must implement.
type Store interface {
	orchestrator.Store
	orchestrator.Outbox
}

func newTxn(t *testing.T, at time.Time) *orchestrator.Txn {
	t.Helper()
	id, err := txnid.New(1, at, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &orchestrator.Txn{
		ID: id, PayMsgID: "m1", State: txnstate.Initiated,
		PayerVPA: "alice@alpha", PayeeVPA: "bob@beta",
		Amount:  &openupiv1.Amount{MinorUnits: 12_345, Currency: "INR"},
		Payer:   orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"},
		Payee:   orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"},
		HoldRef: "A-H1", CreditRef: "B-C-1", PSPID: "psp-alpha",
		CreatedAt: at.UTC(), UpdatedAt: at.UTC(),
	}
}

func event(tx *orchestrator.Txn, from, to txnstate.State, on txnstate.Event) orchestrator.Event {
	return orchestrator.Event{
		TxnID: tx.ID, From: from, To: to, On: on, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, At: tx.UpdatedAt,
		Amount: tx.Amount, RemitterBank: tx.Payer.BankID, BeneficiaryBank: tx.Payee.BankID, PSPID: tx.PSPID,
	}
}

// Run executes the contract. newStore must return an empty store each call.
func Run(t *testing.T, newStore func(t *testing.T) Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("create stores and round-trips every field", func(t *testing.T) {
		s := newStore(t)
		tx := newTxn(t, now)
		got, created, err := s.Create(ctx, tx)
		if err != nil || !created || got.ID != tx.ID {
			t.Fatalf("create: %v %v", created, err)
		}
		back, err := s.Get(ctx, tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		if back.PayMsgID != "m1" || back.State != txnstate.Initiated || back.PayerVPA != "alice@alpha" || back.PayeeVPA != "bob@beta" ||
			back.Amount.GetMinorUnits() != 12_345 || back.Amount.GetCurrency() != "INR" ||
			back.Payer != tx.Payer || back.Payee != tx.Payee || back.HoldRef != "A-H1" || back.CreditRef != "B-C-1" ||
			back.PSPID != "psp-alpha" || !back.CreatedAt.Equal(now) || !back.UpdatedAt.Equal(now) || back.Version != 0 {
			t.Fatalf("round trip lost data: %+v", back)
		}
	})

	t.Run("create of an existing id returns the first record", func(t *testing.T) {
		s := newStore(t)
		tx := newTxn(t, now)
		s.Create(ctx, tx)
		second := *tx
		second.PayMsgID = "other"
		existing, created, err := s.Create(ctx, &second)
		if err != nil || created || existing.PayMsgID != "m1" {
			t.Fatalf("got %+v created=%v err=%v", existing, created, err)
		}
	})

	t.Run("get of an unknown id is ErrNotFound", func(t *testing.T) {
		s := newStore(t)
		id, _ := txnid.New(1, now, rand.Reader)
		if _, err := s.Get(ctx, id); !errors.Is(err, orchestrator.ErrNotFound) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("save advances the version and records the event with its sequence", func(t *testing.T) {
		s := newStore(t)
		tx := newTxn(t, now)
		s.Create(ctx, tx)
		tx.State = txnstate.Validated
		if err := s.Save(ctx, tx, event(tx, txnstate.Initiated, txnstate.Validated, txnstate.EvValidate)); err != nil {
			t.Fatal(err)
		}
		tx.State = txnstate.DebitHeld
		if err := s.Save(ctx, tx, event(tx, txnstate.Validated, txnstate.DebitHeld, txnstate.EvDebitHeld)); err != nil {
			t.Fatal(err)
		}
		if tx.Version != 2 {
			t.Fatalf("version %d", tx.Version)
		}
		back, _ := s.Get(ctx, tx.ID)
		if back.State != txnstate.DebitHeld || back.Version != 2 {
			t.Fatalf("stored %+v", back)
		}
		pending, err := s.Pending(ctx, 10)
		if err != nil || len(pending) != 2 {
			t.Fatalf("pending %d %v", len(pending), err)
		}
		if pending[0].Event.Seq != 1 || pending[1].Event.Seq != 2 || pending[1].Event.To != txnstate.DebitHeld ||
			pending[1].Event.On != txnstate.EvDebitHeld || pending[1].Event.Amount.GetMinorUnits() != 12_345 ||
			pending[1].Event.RemitterBank != "bank-a" || pending[1].Event.PSPID != "psp-alpha" || pending[0].ID >= pending[1].ID {
			t.Fatalf("outbox %+v", pending)
		}
	})

	t.Run("the trace context of a change is kept with its outbox entry", func(t *testing.T) {
		s := newStore(t)
		tx := newTxn(t, now)
		s.Create(ctx, tx)
		tx.State = txnstate.Validated
		const tp = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
		ev := event(tx, txnstate.Initiated, txnstate.Validated, txnstate.EvValidate)
		ev.Traceparent = tp
		if err := s.Save(ctx, tx, ev); err != nil {
			t.Fatal(err)
		}
		tx.State = txnstate.DebitHeld
		if err := s.Save(ctx, tx, event(tx, txnstate.Validated, txnstate.DebitHeld, txnstate.EvDebitHeld)); err != nil {
			t.Fatal(err)
		}
		p, _ := s.Pending(ctx, 10)
		if len(p) != 2 || p[0].Event.Traceparent != tp || p[1].Event.Traceparent != "" {
			t.Fatalf("traceparents %q %q", p[0].Event.Traceparent, p[1].Event.Traceparent)
		}
	})

	t.Run("a stale save changes nothing and writes no event", func(t *testing.T) {
		s := newStore(t)
		tx := newTxn(t, now)
		s.Create(ctx, tx)
		loser, _ := s.Get(ctx, tx.ID)

		tx.State = txnstate.Validated
		if err := s.Save(ctx, tx, event(tx, txnstate.Initiated, txnstate.Validated, txnstate.EvValidate)); err != nil {
			t.Fatal(err)
		}
		loser.State = txnstate.Declined
		err := s.Save(ctx, loser, event(loser, txnstate.Initiated, txnstate.Declined, txnstate.EvDecline))
		if !errors.Is(err, orchestrator.ErrStale) {
			t.Fatalf("got %v, want ErrStale", err)
		}
		back, _ := s.Get(ctx, tx.ID)
		if back.State != txnstate.Validated {
			t.Fatalf("the loser overwrote the winner: %s", back.State)
		}
		if p, _ := s.Pending(ctx, 10); len(p) != 1 {
			t.Fatalf("a rejected save left %d outbox entries, want 1", len(p))
		}
	})

	t.Run("save of an unknown transaction is ErrNotFound", func(t *testing.T) {
		s := newStore(t)
		tx := newTxn(t, now)
		if err := s.Save(ctx, tx, event(tx, txnstate.Initiated, txnstate.Validated, txnstate.EvValidate)); !errors.Is(err, orchestrator.ErrNotFound) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("stuck selects by state and age, oldest first, honouring the limit", func(t *testing.T) {
		s := newStore(t)
		mk := func(state txnstate.State, age time.Duration) *orchestrator.Txn {
			tx := newTxn(t, now.Add(-age))
			tx.State = state
			s.Create(ctx, tx)
			return tx
		}
		old := mk(txnstate.Deemed, 3*time.Hour)
		older := mk(txnstate.Captured, 5*time.Hour)
		mk(txnstate.Deemed, time.Second)  // too recent
		mk(txnstate.Success, 9*time.Hour) // wrong state
		mk(txnstate.Reversing, 2*time.Hour)

		ids, err := s.Stuck(ctx, []txnstate.State{txnstate.Deemed, txnstate.Captured, txnstate.Reversing}, now.Add(-time.Minute), 10)
		if err != nil || len(ids) != 3 {
			t.Fatalf("got %d ids, %v", len(ids), err)
		}
		if ids[0] != older.ID || ids[1] != old.ID {
			t.Fatalf("not oldest first: %v", ids)
		}
		if ids, _ := s.Stuck(ctx, []txnstate.State{txnstate.Deemed, txnstate.Captured, txnstate.Reversing}, now.Add(-time.Minute), 1); len(ids) != 1 || ids[0] != older.ID {
			t.Fatalf("limit: %v", ids)
		}
	})

	t.Run("outbox hands out entries in order, once, until marked", func(t *testing.T) {
		s := newStore(t)
		tx := newTxn(t, now)
		s.Create(ctx, tx)
		states := []txnstate.State{txnstate.Validated, txnstate.DebitHeld, txnstate.CreditSent}
		prev := txnstate.Initiated
		for _, st := range states {
			tx.State = st
			if err := s.Save(ctx, tx, event(tx, prev, st, txnstate.EvValidate)); err != nil {
				t.Fatal(err)
			}
			prev = st
		}
		first, _ := s.Pending(ctx, 2)
		if len(first) != 2 || first[0].Event.Seq != 1 {
			t.Fatalf("first batch %+v", first)
		}
		if err := s.MarkRelayed(ctx, []int64{first[0].ID, first[1].ID}); err != nil {
			t.Fatal(err)
		}
		rest, _ := s.Pending(ctx, 10)
		if len(rest) != 1 || rest[0].Event.Seq != 3 {
			t.Fatalf("remaining %+v", rest)
		}
		s.MarkRelayed(ctx, []int64{rest[0].ID})
		s.MarkRelayed(ctx, []int64{rest[0].ID}) // marking twice is harmless
		if p, _ := s.Pending(ctx, 10); len(p) != 0 {
			t.Fatalf("still pending: %+v", p)
		}
	})

	t.Run("a returned record is a copy", func(t *testing.T) {
		s := newStore(t)
		tx := newTxn(t, now)
		s.Create(ctx, tx)
		a, _ := s.Get(ctx, tx.ID)
		a.State = txnstate.Success
		b, _ := s.Get(ctx, tx.ID)
		if b.State != txnstate.Initiated {
			t.Fatal("mutating a returned record changed the store")
		}
	})
}
