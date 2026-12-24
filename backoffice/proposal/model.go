// Package proposal holds what an agent suggests and what a person decides about
// it (ADR-026). An agent can only add a Proposal; nothing happens until a named
// person approves, and approving re-checks that the thing the agent looked at is
// still as it was. The agent has no way to approve, and the person who approves
// is recorded on the dispute's own history.
package proposal

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// SubjectKind is what a proposal is about.
type SubjectKind string

const (
	SubjectDispute   SubjectKind = "dispute"
	SubjectException SubjectKind = "exception"
	SubjectIncident  SubjectKind = "incident"
	SubjectRisk      SubjectKind = "risk"
)

// Action is what is proposed. The set is closed: an agent cannot invent one.
type Action string

const (
	// ActionDecideUphold and ActionDecideReject propose the ruling on a dispute
	// that triage has already looked at. Approving runs the ordinary Decide,
	// as the approving person.
	ActionDecideUphold Action = "DECIDE_UPHOLD"
	ActionDecideReject Action = "DECIDE_REJECT"
	// ActionAdvise proposes nothing to change; approving only records that a
	// person read the advice.
	ActionAdvise Action = "ADVISE"
	// ActionRunRunbook proposes running one catalogued runbook for an open
	// incident. Approving runs it as the approvers (ADR-027).
	ActionRunRunbook Action = "RUN_RUNBOOK"
	// ActionPublishRiskRules proposes the next version of the risk rules
	// (ADR-029). The proposal carries the rules and the evidence the back office
	// computed by testing them on replayed history.
	ActionPublishRiskRules Action = "PUBLISH_RISK_RULES"
)

// RiskSubject is the one subject id of a risk proposal: the rules in force.
const RiskSubject = "risk-rules"

// Advice is the closed set of things ActionAdvise can say.
type Advice string

const (
	AdviceWait         Advice = "WAIT"          // it should resolve by itself
	AdviceContactBank  Advice = "CONTACT_BANK"  // a bank has to act or explain
	AdviceEscalate     Advice = "ESCALATE"      // a senior person should look now
	AdviceLikelyBenign Advice = "LIKELY_BENIGN" // timing or noise, not a real fault
	AdviceNeedsInfo    Advice = "NEEDS_INFO"    // the records do not settle it
)

func (a Advice) Valid() bool {
	switch a {
	case AdviceWait, AdviceContactBank, AdviceEscalate, AdviceLikelyBenign, AdviceNeedsInfo:
		return true
	}
	return false
}

// Status of a proposal.
type Status string

const (
	StatusPending  Status = "PENDING"
	StatusApplying Status = "APPLYING" // claimed by one approver, being carried out
	StatusApproved Status = "APPROVED"
	StatusRejected Status = "REJECTED"
	StatusExpired  Status = "EXPIRED"
	StatusStale    Status = "STALE"  // the subject changed after the agent looked
	StatusFailed   Status = "FAILED" // approved, but carrying it out failed
)

// Agreement says whether a decision proposal matches the rules-based triage.
type Agreement string

const (
	AgreementAgrees  Agreement = "AGREES"
	AgreementDiffers Agreement = "DIFFERS"
	AgreementNone    Agreement = "NONE" // not a decision, or triage had nothing to compare
)

// Proposal is one suggestion by one agent about one thing.
type Proposal struct {
	ID        string
	Kind      SubjectKind
	SubjectID string
	Action    Action
	Remedy    string // for ActionDecideUphold: the dispute remedy, empty to use triage's
	Advice    Advice // for ActionAdvise
	Runbook   string // for ActionRunRunbook: the catalogued runbook id
	// Payload is the rule set JSON for ActionPublishRiskRules; Evidence is the
	// back office's own test of it (JSON). The agent supplies the first; the
	// second is computed, never accepted.
	Payload  string
	Evidence string
	// Fingerprint identifies the agent configuration that made the proposal
	// (model, standing instructions, tools), set by the agent service from its
	// own configuration, never by the model. Autonomy rests on evaluations of a
	// particular fingerprint (ADR-030).
	Fingerprint string
	// Rationale is the agent's own words. It is untrusted text: shown as text,
	// never acted on, and never fed back to a model.
	Rationale  string
	ProposedBy string // "agent:<id>"
	ProposedAt time.Time
	ExpiresAt  time.Time
	// Basis fingerprints the subject as the agent saw it; approving fails if the
	// subject no longer matches.
	Basis        string
	Rules        Agreement
	Status       Status
	DecidedBy    string
	DecidedAt    time.Time
	DecisionNote string
	Result       string
	// Required is how many different people must approve (1 unless a runbook
	// says 2); Approvals are the people who have so far. DecidedBy is the last.
	Required  int
	Approvals []string
	// Version changes on every write; the store refuses a write made from an
	// out-of-date read, so two approvers cannot overwrite each other.
	Version int
}

var (
	ErrNotFound     = errors.New("proposal: not found")
	ErrInvalid      = errors.New("proposal: invalid")
	ErrSubjectGone  = errors.New("proposal: the subject does not exist or is not open")
	ErrConflict     = errors.New("proposal: a different proposal is already waiting for this subject")
	ErrRateLimited  = errors.New("proposal: this agent has made too many proposals this hour")
	ErrNotPending   = errors.New("proposal: not waiting for a decision")
	ErrAgentDecider = errors.New("proposal: a proposal must be decided by a person, not an agent")
	ErrStale        = errors.New("proposal: the subject changed after the agent looked; it was not applied")
	ErrExpired      = errors.New("proposal: expired before anyone decided")
	ErrAlready      = errors.New("proposal: you have already approved this; another person must")
	ErrRunFailed    = errors.New("proposal: the runbook did not complete")
)

// Store persists proposals.
type Store interface {
	// Create stores p. If a PENDING proposal for the same subject exists it is
	// returned with created false, whatever its action (the caller compares).
	Create(ctx context.Context, p Proposal) (existing Proposal, created bool, err error)
	Get(ctx context.Context, id string) (Proposal, error)
	// Swap replaces the proposal if it is currently in status from and its
	// Version is p.Version (what the caller read); it then stores Version+1.
	Swap(ctx context.Context, p Proposal, from Status) (bool, error)
	// List returns proposals, newest first; an empty status means all.
	List(ctx context.Context, status Status) ([]Proposal, error)
	// CountBy counts proposals an agent has made since t.
	CountBy(ctx context.Context, proposedBy string, since time.Time) (int, error)
}

// Memory is an in-memory Store.
type Memory struct {
	mu sync.Mutex
	m  map[string]Proposal
}

func NewMemory() *Memory { return &Memory{m: map[string]Proposal{}} }

func (s *Memory) Create(_ context.Context, p Proposal) (Proposal, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.m {
		if old.Status == StatusPending && old.Kind == p.Kind && old.SubjectID == p.SubjectID {
			return old, false, nil
		}
	}
	s.m[p.ID] = p
	return p, true, nil
}

func (s *Memory) Get(_ context.Context, id string) (Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.m[id]
	if !ok {
		return Proposal{}, ErrNotFound
	}
	return p, nil
}

func (s *Memory) Swap(_ context.Context, p Proposal, from Status) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.m[p.ID]
	if !ok {
		return false, ErrNotFound
	}
	if old.Status != from || old.Version != p.Version {
		return false, nil
	}
	p.Version++
	s.m[p.ID] = p
	return true, nil
}

func (s *Memory) List(_ context.Context, status Status) ([]Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Proposal
	for _, p := range s.m {
		if status == "" || p.Status == status {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ProposedAt.Equal(out[j].ProposedAt) {
			return out[i].ProposedAt.After(out[j].ProposedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *Memory) CountBy(_ context.Context, by string, since time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.m {
		if p.ProposedBy == by && !p.ProposedAt.Before(since) {
			n++
		}
	}
	return n, nil
}
