// Package storetest is the contract every mandate.Store must pass.
package storetest

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/switch/mandate"
)

func sample(id string, at time.Time) mandate.Mandate {
	return mandate.Mandate{
		ID: id, MsgID: "c1", PayerVPA: "alice@alpha", PayeeVPA: "gym@gymco",
		Max: &openupiv1.Amount{MinorUnits: 30000, Currency: "INR"}, Frequency: openupiv1.MandateFrequency_MANDATE_FREQUENCY_WEEKLY,
		ValidUntil: at.Add(30 * 24 * time.Hour), Note: "Gym", RequesterPSP: "psp-gym", State: mandate.Pending,
		RespondBy: at.Add(24 * time.Hour), CreatedAt: at,
	}
}

// Run runs the contract against fresh stores from newStore.
func Run(t *testing.T, newStore func(t *testing.T) mandate.Store) {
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
		if err != nil || created || old.MsgID != "c1" || old.Note != "Gym" {
			t.Fatalf("second: %+v %v %v", old, created, err)
		}
	})

	t.Run("a stored mandate reads back whole", func(t *testing.T) {
		s := newStore(t)
		s.Create(ctx, sample(id("02"), at))
		g, err := s.Get(ctx, id("02"))
		if err != nil {
			t.Fatal(err)
		}
		if g.PayerVPA != "alice@alpha" || g.PayeeVPA != "gym@gymco" || g.Max.MinorUnits != 30000 || g.Max.Currency != "INR" ||
			g.Frequency != openupiv1.MandateFrequency_MANDATE_FREQUENCY_WEEKLY || g.Note != "Gym" || g.RequesterPSP != "psp-gym" ||
			g.State != mandate.Pending || g.Notified || !g.ValidFrom.IsZero() ||
			!g.ValidUntil.Equal(at.Add(30*24*time.Hour)) || !g.RespondBy.Equal(at.Add(24*time.Hour)) || !g.CreatedAt.Equal(at) {
			t.Fatalf("read back: %+v", g)
		}
		if _, err := s.Get(ctx, id("99")); err != mandate.ErrNotFound {
			t.Fatalf("unknown id: %v", err)
		}
	})

	t.Run("transition applies only from the expected state and keeps what it changed", func(t *testing.T) {
		s := newStore(t)
		s.Create(ctx, sample(id("03"), at))
		c, ok, err := s.Transition(ctx, id("03"), mandate.Pending, func(x *mandate.Mandate) {
			x.State, x.ValidFrom, x.LastMsgID, x.LastCode = mandate.Active, at.Add(time.Minute), "r1", openupiv1.ResponseCode_RESPONSE_CODE_OK
		})
		if err != nil || !ok || c.State != mandate.Active {
			t.Fatalf("first: %+v %v %v", c, ok, err)
		}
		c, ok, _ = s.Transition(ctx, id("03"), mandate.Pending, func(x *mandate.Mandate) { x.State = mandate.Declined })
		if ok || c.State != mandate.Active {
			t.Fatalf("second must not apply: %+v %v", c, ok)
		}
		g, _ := s.Get(ctx, id("03"))
		if g.State != mandate.Active || !g.ValidFrom.Equal(at.Add(time.Minute)) || g.LastMsgID != "r1" {
			t.Fatalf("persisted: %+v", g)
		}
		if _, _, err := s.Transition(ctx, id("98"), mandate.Pending, func(*mandate.Mandate) {}); err != mandate.ErrNotFound {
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
				if _, ok, err := s.Transition(ctx, id("04"), mandate.Pending, func(x *mandate.Mandate) { x.State = mandate.Active }); err == nil && ok {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("%d winners, want 1", wins.Load())
		}
	})

	t.Run("live lists pending and active mandates oldest first", func(t *testing.T) {
		s := newStore(t)
		s.Create(ctx, sample(id("12"), at.Add(2*time.Second)))
		s.Create(ctx, sample(id("10"), at))
		s.Create(ctx, sample(id("11"), at.Add(time.Second)))
		s.Create(ctx, sample(id("13"), at.Add(3*time.Second)))
		s.Transition(ctx, id("11"), mandate.Pending, func(x *mandate.Mandate) { x.State = mandate.Declined })
		s.Transition(ctx, id("12"), mandate.Pending, func(x *mandate.Mandate) { x.State = mandate.Active })
		s.Transition(ctx, id("13"), mandate.Pending, func(x *mandate.Mandate) { x.State = mandate.Revoked })
		got, err := s.Live(ctx)
		if err != nil || len(got) != 2 || got[0].ID != id("10") || got[1].ID != id("12") {
			t.Fatalf("live: %+v %v", got, err)
		}
	})
}
