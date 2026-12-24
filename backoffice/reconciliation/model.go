// Package reconciliation compares the switch's record of each payment with
// what each bank says it did, and turns every difference into an exception
// with a suggested action. It builds its own view from txn.events and never
// reads the switch's database.
package reconciliation

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Kind says what is wrong.
type Kind string

const (
	// Switch says SUCCESS but the remitter never captured the hold.
	KindMissingCapture Kind = "MISSING_CAPTURE"
	// Switch says SUCCESS but the beneficiary bank has no credit.
	KindMissingCredit Kind = "MISSING_CREDIT"
	// A bank's amount differs from the switch's.
	KindAmountMismatch Kind = "AMOUNT_MISMATCH"
	// Switch says the payment did not happen but the beneficiary was credited.
	KindCreditOnFailed Kind = "CREDIT_ON_FAILED"
	// Switch says the payment did not happen but the payer's money is still held.
	KindHoldLeftOpen Kind = "HOLD_LEFT_OPEN"
	// Switch says the payment did not happen but the payer was debited.
	KindDebitOnFailed Kind = "DEBIT_ON_FAILED"
	// The transaction is still DEEMED after the grace period.
	KindDeemed Kind = "DEEMED_UNRESOLVED"
	// The transaction has sat in an unfinished state past the grace period.
	KindStuck Kind = "STUCK"
	// A bank has a transaction the switch never recorded.
	KindOrphan Kind = "ORPHAN_AT_BANK"
	// The switch tells us a payment stayed unresolved past its give-up time, or
	// that the banks disagree about it (ADR-020). Raised by an event, not found
	// by a run, and cleared only when the payment reaches a final state.
	KindNeedsAttention Kind = "NEEDS_ATTENTION"
)

// Action is what should be done about it.
type Action string

const (
	// ActionResume: the switch can finish it by itself (Resume).
	ActionResume Action = "RESUME"
	// ActionReleaseHold: ask the remitter bank to release the hold.
	ActionReleaseHold Action = "RELEASE_HOLD"
	// ActionReverseCredit: ask the beneficiary bank to take the credit back.
	ActionReverseCredit Action = "REVERSE_CREDIT"
	// ActionRefundPayer: return the payer's money, through a settlement adjustment.
	ActionRefundPayer Action = "REFUND_PAYER"
	// ActionInvestigate: a person must decide.
	ActionInvestigate Action = "INVESTIGATE"
)

// Status of an exception.
type Status string

const (
	StatusOpen     Status = "OPEN"
	StatusResolved Status = "RESOLVED"
)

// Exception is one difference found by a run. Its id is stable, so running
// again updates it instead of adding a copy.
type Exception struct {
	ID         string
	TxnID      string
	Kind       Kind
	Bank       string
	Detail     string
	Amount     int64
	Action     Action
	Status     Status
	OpenedAt   time.Time
	ResolvedAt time.Time
	Note       string
}

// ExceptionStore persists exceptions.
type ExceptionStore interface {
	// Upsert adds an exception or refreshes an open one, keeping OpenedAt.
	// A resolved exception that is found again is reopened.
	Upsert(ctx context.Context, e Exception) error
	Get(ctx context.Context, id string) (Exception, bool, error)
	// List returns exceptions, newest first. An empty status means all.
	List(ctx context.Context, status Status) ([]Exception, error)
	// Resolve marks an exception resolved.
	Resolve(ctx context.Context, id, note string, at time.Time) error
}

// MemoryStore is an in-memory ExceptionStore.
type MemoryStore struct {
	mu sync.Mutex
	m  map[string]Exception
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{m: map[string]Exception{}} }

func (s *MemoryStore) Upsert(_ context.Context, e Exception) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.m[e.ID]; ok && old.Status == StatusOpen {
		e.OpenedAt = old.OpenedAt
	}
	e.Status = StatusOpen
	e.ResolvedAt, e.Note = time.Time{}, ""
	s.m[e.ID] = e
	return nil
}

func (s *MemoryStore) Get(_ context.Context, id string) (Exception, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[id]
	return e, ok, nil
}

func (s *MemoryStore) List(_ context.Context, status Status) ([]Exception, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Exception
	for _, e := range s.m {
		if status == "" || e.Status == status {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].OpenedAt.Equal(out[j].OpenedAt) {
			return out[i].OpenedAt.After(out[j].OpenedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *MemoryStore) Resolve(_ context.Context, id, note string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[id]
	if !ok {
		return nil
	}
	e.Status, e.Note, e.ResolvedAt = StatusResolved, note, at
	s.m[id] = e
	return nil
}
