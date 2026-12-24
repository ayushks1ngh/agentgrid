// Package storetest is the contract every collect.Store must pass.
package storetest

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/switch/collect"
)

func sample(id string, at time.Time) collect.Collect {
	return collect.Collect{
		ID: id, MsgID: "c1", PayerVPA: "alice@alpha", PayeeVPA: "bob@beta",
		Amount: &openupiv1.Amount{MinorUnits: 10000, Currency: "INR"}, Note: "dinner", RequesterPSP: "psp-a",
		State: collect.Pending, ExpiresAt: at.Add(time.Hour), CreatedAt: at,
	}
}

// Run runs the contract against fresh stores from newStore.
func Run(t *testing.T, newStore func(t *testing.T) collect.Store) {
	ctx := context.Background()
	at := time.Unix(1_700_000_000, 0).UTC()
	id := func(n string) string { return "100011a14e9e66c4eb8fa3589a5185" + n }

	t.Run("create is idempotent and returns the first row", func(t *testing.T) {
		s := newStore(t)
		got, created, err := s.Create(ctx, sample(id("01"), at))
		if err != nil || !created || got.ID != id("01") {
			t.Fatalf("first: %+v %v %v", got, created, err)
		}
		other := sample(id("01"), at)
		other.MsgID, other.Note = "c2", "changed"
		old, created, err := s.Create(ctx, other)
		if err != nil || created || old.MsgID != "c1" || old.Note != "dinner" {
			t.Fatalf("second: %+v %v %v", old, created, err)
		}
	})

	t.Run("a stored collect reads back whole", func(t *testing.T) {
		s := newStore(t)
		s.Create(ctx, sample(id("02"), at))
		g, err := s.Get(ctx, id("02"))
		if err != nil {
			t.Fatal(err)
		}
		if g.PayerVPA != "alice@alpha" || g.PayeeVPA != "bob@beta" || g.Amount.MinorUnits != 10000 || g.Amount.Currency != "INR" ||
			g.Note != "dinner" || g.RequesterPSP != "psp-a" || g.State != collect.Pending || g.Notified ||
			!g.ExpiresAt.Equal(at.Add(time.Hour)) || !g.CreatedAt.Equal(at) {
			t.Fatalf("read back: %+v", g)
		}
		if _, err := s.Get(ctx, id("99")); err != collect.ErrNotFound {
			t.Fatalf("unknown id: %v", err)
		}
	})

	t.Run("transition applies only from the expected state", func(t *testing.T) {
		s := newStore(t)
		s.Create(ctx, sample(id("03"), at))
		c, ok, err := s.Transition(ctx, id("03"), collect.Pending, func(x *collect.Collect) {
			x.State, x.PaymentTxnID, x.LastMsgID, x.LastCode = collect.Approved, "pay1", "r1", openupiv1.ResponseCode_RESPONSE_CODE_DEEMED
		})
		if err != nil || !ok || c.State != collect.Approved {
			t.Fatalf("first: %+v %v %v", c, ok, err)
		}
		c, ok, _ = s.Transition(ctx, id("03"), collect.Pending, func(x *collect.Collect) { x.State = collect.Declined })
		if ok || c.State != collect.Approved || c.PaymentTxnID != "pay1" {
			t.Fatalf("second must not apply: %+v %v", c, ok)
		}
		g, _ := s.Get(ctx, id("03"))
		if g.State != collect.Approved || g.PaymentTxnID != "pay1" || g.LastMsgID != "r1" || g.LastCode != openupiv1.ResponseCode_RESPONSE_CODE_DEEMED {
			t.Fatalf("persisted: %+v", g)
		}
		if _, _, err := s.Transition(ctx, id("98"), collect.Pending, func(*collect.Collect) {}); err != collect.ErrNotFound {
			t.Fatalf("unknown id: %v", err)
		}
	})

	t.Run("of many racing transitions exactly one wins", func(t *testing.T) {
		s := newStore(t)
		s.Create(ctx, sample(id("04"), at))
		var wins atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, ok, err := s.Transition(ctx, id("04"), collect.Pending, func(x *collect.Collect) { x.State = collect.Approved }); err == nil && ok {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("%d winners, want 1", wins.Load())
		}
	})

	t.Run("approved lists approved collects oldest approval first and keeps the time", func(t *testing.T) {
		s := newStore(t)
		for i, n := range []string{"20", "21", "22"} {
			s.Create(ctx, sample(id(n), at.Add(time.Duration(i)*time.Second)))
		}
		approve := func(n string, when time.Time) {
			s.Transition(ctx, id(n), collect.Pending, func(x *collect.Collect) { x.State, x.PaymentTxnID, x.ApprovedAt = collect.Approved, "pay-"+n, when })
		}
		approve("22", at.Add(time.Minute))
		approve("20", at.Add(2*time.Minute))
		got, err := s.Approved(ctx)
		if err != nil || len(got) != 2 || got[0].ID != id("22") || got[1].ID != id("20") {
			t.Fatalf("approved: %+v %v", got, err)
		}
		if !got[0].ApprovedAt.Equal(at.Add(time.Minute)) {
			t.Fatalf("approval time lost: %v", got[0].ApprovedAt)
		}
		s.Transition(ctx, id("22"), collect.Approved, func(x *collect.Collect) { x.State, x.ApprovedAt = collect.Pending, time.Time{} })
		got, _ = s.Approved(ctx)
		if len(got) != 1 || got[0].ID != id("20") {
			t.Fatalf("a released collect must leave the list: %+v", got)
		}
		if back, _ := s.Get(ctx, id("22")); !back.ApprovedAt.IsZero() {
			t.Fatalf("approval time not cleared: %v", back.ApprovedAt)
		}
	})

	t.Run("open lists pending collects oldest first", func(t *testing.T) {
		s := newStore(t)
		s.Create(ctx, sample(id("12"), at.Add(2*time.Second)))
		s.Create(ctx, sample(id("10"), at))
		s.Create(ctx, sample(id("11"), at.Add(time.Second)))
		s.Transition(ctx, id("11"), collect.Pending, func(x *collect.Collect) { x.State = collect.Declined })
		got, err := s.Open(ctx)
		if err != nil || len(got) != 2 || got[0].ID != id("10") || got[1].ID != id("12") {
			t.Fatalf("open: %+v %v", got, err)
		}
		s.Transition(ctx, id("10"), collect.Pending, func(x *collect.Collect) { x.Notified = true })
		got, _ = s.Open(ctx)
		if !got[0].Notified && got[0].ID == id("10") {
			t.Fatal("notified flag lost")
		}
	})
}
