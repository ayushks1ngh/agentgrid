// Package memstore is an in-memory orchestrator.Store for tests and the
// Docker Compose skeleton. Postgres replaces it behind the same port.
package memstore

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/replay"
)

// Store holds transactions and the outbox in memory.
type Store struct {
	mu      sync.Mutex
	txns    map[txnid.ID]*orchestrator.Txn
	events  []orchestrator.Event
	relayed []bool // parallel to events
}

func New() *Store { return &Store{txns: map[txnid.ID]*orchestrator.Txn{}} }

func (s *Store) Create(_ context.Context, t *orchestrator.Txn) (*orchestrator.Txn, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.txns[t.ID]; ok {
		c := *old
		return &c, false, nil
	}
	c := *t
	s.txns[t.ID] = &c
	return t, true, nil
}

func (s *Store) Save(_ context.Context, t *orchestrator.Txn, ev orchestrator.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.txns[t.ID]
	if !ok {
		return orchestrator.ErrNotFound
	}
	if cur.Version != t.Version {
		return orchestrator.ErrStale
	}
	t.Version++
	c := *t
	s.txns[t.ID] = &c
	ev.Seq = int64(t.Version)
	s.events = append(s.events, ev) // same lock as the state write: atomic
	s.relayed = append(s.relayed, false)
	return nil
}

func (s *Store) Get(_ context.Context, id txnid.ID) (*orchestrator.Txn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.txns[id]
	if !ok {
		return nil, orchestrator.ErrNotFound
	}
	c := *t
	return &c, nil
}

// Events returns a copy of the outbox, oldest first.
func (s *Store) Events() []orchestrator.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]orchestrator.Event(nil), s.events...)
}

func (s *Store) Stuck(_ context.Context, states []txnstate.State, before time.Time, limit int) ([]txnid.ID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[txnstate.State]bool{}
	for _, st := range states {
		want[st] = true
	}
	var hits []*orchestrator.Txn
	for _, t := range s.txns {
		if want[t.State] && t.UpdatedAt.Before(before) {
			hits = append(hits, t)
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].UpdatedAt.Before(hits[j].UpdatedAt) })
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	ids := make([]txnid.ID, len(hits))
	for i, t := range hits {
		ids[i] = t.ID
	}
	return ids, nil
}

// All returns a copy of every transaction. For tests and the admin API.
func (s *Store) All() []*orchestrator.Txn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*orchestrator.Txn, 0, len(s.txns))
	for _, t := range s.txns {
		c := *t
		out = append(out, &c)
	}
	return out
}

// Pending implements orchestrator.Outbox. Entry ids are positions plus one.
func (s *Store) Pending(_ context.Context, limit int) ([]orchestrator.OutboxEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []orchestrator.OutboxEntry
	for i, ev := range s.events {
		if !s.relayed[i] {
			out = append(out, orchestrator.OutboxEntry{ID: int64(i + 1), Event: ev})
			if limit > 0 && len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (s *Store) MarkRelayed(_ context.Context, ids []int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if id >= 1 && int(id) <= len(s.relayed) {
			s.relayed[id-1] = true
		}
	}
	return nil
}

var _ orchestrator.Outbox = (*Store)(nil)

// ReplaySamples implements replay.Source: attempts created in [from, to),
// oldest first.
func (s *Store) ReplaySamples(_ context.Context, from, to time.Time, limit int) ([]replay.Sample, error) {
	s.mu.Lock()
	var rows []replay.Sample
	for _, t := range s.txns {
		if t.CreatedAt.Before(from) || !t.CreatedAt.Before(to) {
			continue
		}
		rows = append(rows, replay.Sample{TxnID: t.ID.String(), At: t.CreatedAt, PayerVPA: t.PayerVPA, PayeeVPA: t.PayeeVPA,
			Amount: t.Amount.GetMinorUnits(), State: t.State.String(), Code: t.Code.String()})
	}
	s.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].At.Equal(rows[j].At) {
			return rows[i].At.Before(rows[j].At)
		}
		return rows[i].TxnID < rows[j].TxnID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}
