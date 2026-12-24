// Package settlement turns successful payments into net positions per bank per
// cycle (the settlement-engine). Positions are derived from events and are
// never edited: a closed cycle is final.
package settlement

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// Entry is one successful payment inside a cycle.
type Entry struct {
	TxnID       string
	CycleID     string
	Remitter    string
	Beneficiary string
	Amount      int64
	At          time.Time
}

// Adjustment moves money between banks outside a payment.
type Adjustment struct {
	ID        string
	CycleID   string
	From, To  string
	Amount    int64
	Reference string
	At        time.Time
}

// Result is a closed cycle.
type Result struct {
	CycleID   string
	Start     time.Time
	End       time.Time
	Positions map[string]int64 // net per bank; sums to zero
	TxnCount  int64
	Gross     int64
	FileKey   string
	FileSHA   string
	ClosedAt  time.Time
}

// Store persists cycle contents. Every write is idempotent.
var (
	// ErrCycleClosed is returned when recording into a cycle that is already final.
	ErrCycleClosed = errors.New("settlement: the cycle is closed")
	// ErrCycleChanged is returned by Close when something was recorded after the contents were read.
	ErrCycleChanged = errors.New("settlement: the cycle changed while it was being closed")
)

type Store interface {
	// Record adds a payment to a cycle. It reports false if the transaction is already recorded.
	// It returns ErrCycleClosed if the cycle was closed first: the caller files it in a later one.
	Record(ctx context.Context, e Entry) (bool, error)
	// RecordAdjustment adds an adjustment. It reports false if the id is already recorded.
	RecordAdjustment(ctx context.Context, a Adjustment) (bool, error)
	// Lookup returns the settlement entry for a payment, if it has been recorded in any cycle.
	Lookup(ctx context.Context, txnID string) (Entry, bool, error)
	// IsClosed reports whether the cycle is final.
	IsClosed(ctx context.Context, cycleID string) (bool, error)
	// Open lists cycle ids that have contents and are not closed, oldest first.
	Open(ctx context.Context) ([]string, error)
	// Contents returns what a cycle holds.
	Contents(ctx context.Context, cycleID string) ([]Entry, []Adjustment, error)
	// Close makes the result final, if the cycle still holds exactly entries payments and
	// adjustments (what the result was computed from); otherwise it returns ErrCycleChanged
	// and the caller computes it again. Closing a closed cycle returns the stored result unchanged.
	Close(ctx context.Context, r Result, entries, adjustments int) (Result, error)
	// Closed returns a closed cycle.
	Closed(ctx context.Context, cycleID string) (Result, bool, error)
	// ClosedCycles lists closed cycles, newest first.
	ClosedCycles(ctx context.Context, limit int) ([]Result, error)
}

// Memory is an in-memory Store.
type Memory struct {
	mu      sync.Mutex
	entries map[string]Entry // by txn id
	adjs    map[string]Adjustment
	closed  map[string]Result
}

func NewMemory() *Memory {
	return &Memory{entries: map[string]Entry{}, adjs: map[string]Adjustment{}, closed: map[string]Result{}}
}

func (m *Memory) Record(_ context.Context, e Entry) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, done := m.closed[e.CycleID]; done {
		return false, ErrCycleClosed
	}
	if _, ok := m.entries[e.TxnID]; ok {
		return false, nil
	}
	m.entries[e.TxnID] = e
	return true, nil
}

func (m *Memory) Lookup(_ context.Context, txnID string) (Entry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[txnID]
	return e, ok, nil
}

func (m *Memory) RecordAdjustment(_ context.Context, a Adjustment) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, done := m.closed[a.CycleID]; done {
		return false, ErrCycleClosed
	}
	if _, ok := m.adjs[a.ID]; ok {
		return false, nil
	}
	m.adjs[a.ID] = a
	return true, nil
}

func (m *Memory) IsClosed(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.closed[id]
	return ok, nil
}

func (m *Memory) Open(_ context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	set := map[string]bool{}
	for _, e := range m.entries {
		set[e.CycleID] = true
	}
	for _, a := range m.adjs {
		set[a.CycleID] = true
	}
	var out []string
	for id := range set {
		if _, done := m.closed[id]; !done {
			out = append(out, id)
		}
	}
	sort.Strings(out) // cycle ids sort by time
	return out, nil
}

func (m *Memory) Contents(_ context.Context, id string) ([]Entry, []Adjustment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var es []Entry
	for _, e := range m.entries {
		if e.CycleID == id {
			es = append(es, e)
		}
	}
	var as []Adjustment
	for _, a := range m.adjs {
		if a.CycleID == id {
			as = append(as, a)
		}
	}
	sort.Slice(es, func(i, j int) bool { return es[i].TxnID < es[j].TxnID })
	sort.Slice(as, func(i, j int) bool { return as[i].ID < as[j].ID })
	return es, as, nil
}

func (m *Memory) Close(_ context.Context, r Result, entries, adjustments int) (Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.closed[r.CycleID]; ok {
		return old, nil
	}
	var ne, na int
	for _, e := range m.entries {
		if e.CycleID == r.CycleID {
			ne++
		}
	}
	for _, a := range m.adjs {
		if a.CycleID == r.CycleID {
			na++
		}
	}
	if ne != entries || na != adjustments {
		return Result{}, ErrCycleChanged
	}
	m.closed[r.CycleID] = r
	return r, nil
}

func (m *Memory) Closed(_ context.Context, id string) (Result, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.closed[id]
	return r, ok, nil
}

func (m *Memory) ClosedCycles(_ context.Context, limit int) ([]Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Result, 0, len(m.closed))
	for _, r := range m.closed {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.After(out[j].Start) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
