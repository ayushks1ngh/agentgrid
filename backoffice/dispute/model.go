// Package dispute is the dispute-service: complaint intake, triage against
// reconciliation evidence, a human decision, refunds through settlement, and
// SLA timers. The SLA timers are driven by a polling sweeper behind the
// Service API; a Temporal workflow can replace the sweeper without changing it.
package dispute

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// Reason is why the customer complained.
type Reason string

const (
	ReasonDebitedNotCredited Reason = "PAYER_DEBITED_NOT_CREDITED"
	ReasonWrongAmount        Reason = "WRONG_AMOUNT"
	ReasonDuplicate          Reason = "DUPLICATE_CHARGE"
	ReasonUnauthorised       Reason = "UNAUTHORISED"
	ReasonOther              Reason = "OTHER"
)

// Status of a dispute.
type Status string

const (
	StatusOpen          Status = "OPEN"
	StatusInvestigating Status = "INVESTIGATING"
	// StatusUpheld: decided in the customer's favour, refund not yet confirmed.
	StatusUpheld   Status = "UPHELD"
	StatusRefunded Status = "REFUNDED"
	StatusRejected Status = "REJECTED"
)

// Terminal reports whether no more work is needed.
func (s Status) Terminal() bool { return s == StatusRefunded || s == StatusRejected }

// Outcome is a triage recommendation or a decision.
type Outcome string

const (
	OutcomeUphold      Outcome = "UPHOLD"
	OutcomeReject      Outcome = "REJECT"
	OutcomeNeedsReview Outcome = "NEEDS_REVIEW"
)

// Remedy is how a refund is paid.
type Remedy string

const (
	RemedyNone Remedy = ""
	// RemedySettlement: the payment was settled, so the beneficiary bank
	// returns the money to the remitter bank through a settlement adjustment.
	RemedySettlement Remedy = "SETTLEMENT_ADJUSTMENT"
	// RemedyRemitter: the payment never settled, so the remitter bank refunds
	// its own customer and no inter-bank movement is needed.
	RemedyRemitter Remedy = "REMITTER_REFUND"
)

// Recommendation is what triage found.
type Recommendation struct {
	Outcome  Outcome
	Remedy   Remedy
	Reason   string
	Evidence []string
}

// Entry is one line of a dispute's history.
type Entry struct {
	At   time.Time
	By   string
	What string
}

// Dispute is one complaint about one transaction.
type Dispute struct {
	ID             string
	TxnID          string
	Reason         Reason
	RaisedBy       string
	Note           string
	Amount         int64
	Remitter       string
	Beneficiary    string
	Status         Status
	Recommendation *Recommendation
	Remedy         Remedy
	OpenedAt       time.Time
	// DueAt is when the current stage must be finished.
	DueAt     time.Time
	Escalated bool
	History   []Entry
}

var (
	ErrNotFound    = errors.New("dispute: not found")
	ErrUnknownTxn  = errors.New("dispute: the switch has no record of that transaction")
	ErrBadState    = errors.New("dispute: not allowed in the current status")
	ErrSamePerson  = errors.New("dispute: the decision must be made by someone other than the person who raised it")
	ErrBadDecision = errors.New("dispute: decision must be UPHOLD or REJECT")
)

// Store persists disputes.
type Store interface {
	// Create stores d, or returns the existing open dispute for the same
	// transaction and reason.
	Create(ctx context.Context, d Dispute) (Dispute, bool, error)
	Get(ctx context.Context, id string) (Dispute, error)
	Save(ctx context.Context, d Dispute) error
	// SaveFrom stores d only if the stored dispute is still in status from. It
	// reports whether it did: of two people deciding at once, one wins.
	SaveFrom(ctx context.Context, d Dispute, from Status) (bool, error)
	// List returns disputes, newest first. An empty status means all.
	List(ctx context.Context, status Status) ([]Dispute, error)
}

// Memory is an in-memory Store.
type Memory struct {
	mu sync.Mutex
	m  map[string]Dispute
}

func NewMemory() *Memory { return &Memory{m: map[string]Dispute{}} }

func (s *Memory) Create(_ context.Context, d Dispute) (Dispute, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.m {
		if old.TxnID == d.TxnID && old.Reason == d.Reason && !old.Status.Terminal() {
			return old, false, nil
		}
	}
	s.m[d.ID] = d
	return d, true, nil
}

func (s *Memory) Get(_ context.Context, id string) (Dispute, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.m[id]
	if !ok {
		return Dispute{}, ErrNotFound
	}
	return d, nil
}

func (s *Memory) Save(_ context.Context, d Dispute) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[d.ID]; !ok {
		return ErrNotFound
	}
	s.m[d.ID] = d
	return nil
}

func (s *Memory) SaveFrom(_ context.Context, d Dispute, from Status) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.m[d.ID]
	if !ok {
		return false, ErrNotFound
	}
	if cur.Status != from {
		return false, nil
	}
	s.m[d.ID] = d
	return true, nil
}

func (s *Memory) List(_ context.Context, status Status) ([]Dispute, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Dispute
	for _, d := range s.m {
		if status == "" || d.Status == status {
			out = append(out, d)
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
