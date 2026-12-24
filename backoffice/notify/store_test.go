package notify

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeStore struct {
	m    map[string]Pending
	down bool
}

func (s *fakeStore) Save(_ context.Context, p Pending) error {
	if s.down {
		return errors.New("store down")
	}
	s.m[p.TxnID] = p
	return nil
}
func (s *fakeStore) Delete(_ context.Context, id string, _ int64) error { delete(s.m, id); return nil }
func (s *fakeStore) Each(_ context.Context, fn func(Pending)) error {
	for _, p := range s.m {
		fn(p)
	}
	return nil
}

func TestANotificationWaitingForARetrySurvivesARestart(t *testing.T) {
	ctx, st := context.Background(), &fakeStore{m: map[string]Pending{}}
	a := newEnv(Config{BaseDelay: time.Second})
	if err := a.hub.Restore(ctx, st); err != nil {
		t.Fatal(err)
	}
	a.psp.fail = 2
	if err := a.hub.HandleTxnEvent(ctx, msg("t1", 5, ok, "psp-a")); err != nil {
		t.Fatal(err)
	}
	if len(st.m) != 1 {
		t.Fatalf("kept %d", len(st.m))
	}

	b := newEnv(Config{BaseDelay: time.Second})
	b.psp.fail = 1
	if err := b.hub.Restore(ctx, st); err != nil {
		t.Fatal(err)
	}
	b.now = t0.Add(time.Second)
	b.hub.RunDue(ctx) // fails: the count goes on from the first process
	if got := st.m["t1"]; got.Attempts != 2 || !got.Next.Equal(b.now.Add(2*time.Second)) {
		t.Fatalf("%+v", got)
	}
	b.now = b.now.Add(2 * time.Second)
	b.hub.RunDue(ctx)
	if len(b.psp.got) != 1 || b.psp.got[0].Seq != 5 || b.psp.psps[0] != "psp-a" || len(st.m) != 0 || b.hub.Pending() != 0 {
		t.Fatalf("sent %v, still kept %v", b.psp.got, st.m)
	}
}

// The event must not be acknowledged while the retry it needs exists only in memory.
func TestAnEventIsNotAcknowledgedUntilItsRetryIsKept(t *testing.T) {
	ctx, st := context.Background(), &fakeStore{m: map[string]Pending{}, down: true}
	e := newEnv(Config{})
	if err := e.hub.Restore(ctx, st); err != nil {
		t.Fatal(err)
	}
	e.psp.fail = 1
	m := msg("t1", 5, ok, "psp-a")
	for range 2 {
		if err := e.hub.HandleTxnEvent(ctx, m); err == nil {
			t.Fatal("acknowledged")
		}
	}
	st.down = false
	if err := e.hub.HandleTxnEvent(ctx, m); err != nil || len(st.m) != 1 {
		t.Fatalf("%v, kept %d", err, len(st.m))
	}
}
