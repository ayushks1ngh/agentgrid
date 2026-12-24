// Package autonomy decides how far an agent capability may act without a
// person (ADR-030). Everything an agent does through the proposal service is
// "act with review": it suggests, a person approves. A capability can be
// promoted to autonomous only if it is one of a few narrow, low-risk classes,
// only when its record passes a gate (enough human decisions that agreed with
// it, a current evaluation of exactly this configuration that it passed, no
// failures or flagged mistakes), and only on the word of two people. It acts
// within hard caps, under the name `autonomy:<capability>`, and loses the
// privilege at once, with a recorded reason, if anything goes wrong or the
// configuration changes.
package autonomy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/core/runbook"
)

// Level is how far a capability may act.
type Level int

const (
	// Review is the default and the maximum for most things: the agent suggests
	// and a person approves.
	Review Level = 2
	// Autonomous lets the controller approve proposals of a narrow class itself.
	Autonomous Level = 3
)

func (l Level) String() string {
	if l == Autonomous {
		return "AUTONOMOUS"
	}
	return "REVIEW"
}

// Capability names. Runbooks are "runbook:<id>".
const (
	CapExceptionAdvice = "exception_advice"
	CapDisputeReject   = "dispute_reject"
)

// CapabilityOf says which capability a proposal exercises, and "" for the many
// that can never be autonomous: upholding a dispute (money moves), a runbook
// that is not marked auto-runnable, a risk change, anything else.
func CapabilityOf(p proposal.Proposal, cat interface {
	Get(string) (runbook.Runbook, bool)
}) string {
	switch {
	case p.Action == proposal.ActionAdvise && p.Kind == proposal.SubjectException:
		return CapExceptionAdvice
	case p.Action == proposal.ActionDecideReject && p.Kind == proposal.SubjectDispute:
		return CapDisputeReject
	case p.Action == proposal.ActionRunRunbook && cat != nil:
		if rb, ok := cat.Get(p.Runbook); ok && rb.AutoRunnable && rb.Approvals <= 1 {
			return "runbook:" + p.Runbook
		}
	}
	return ""
}

// Gate is what a capability's record must show before it can be promoted. The
// defaults are demanding on purpose: a deployment with a small evaluation set
// or little history cannot promote anything, which is the safe failure.
type Gate struct {
	// Window is how far back the record is read, and MinDecided how many
	// human-decided proposals (approved or rejected) it must contain.
	Window     time.Duration
	MinDecided int
	// MinApproval is the share of those a person approved, and MinWilsonLower the
	// lower bound of the 95% confidence interval of that share, so that 50 of 50
	// counts for more than 5 of 5.
	MinApproval    float64
	MinWilsonLower float64
	// MaxFailed is how many approved proposals may have failed to apply in the window.
	MaxFailed int
	// The latest evaluation report that matches the configuration must be at
	// most EvalMaxAge old, cover at least MinEvalCases of the capability and pass
	// MinEvalRate of them, and get MinAbstainRate of the cases whose right answer
	// is to propose nothing.
	EvalMaxAge     time.Duration
	MinEvalCases   int
	MinEvalRate    float64
	MinAbstainRate float64
}

// DefaultGate is the gate for every capability unless a deployment sets its own.
func DefaultGate() Gate {
	return Gate{Window: 30 * 24 * time.Hour, MinDecided: 100, MinApproval: 0.98, MinWilsonLower: 0.95, MaxFailed: 0,
		EvalMaxAge: 30 * 24 * time.Hour, MinEvalCases: 30, MinEvalRate: 0.95, MinAbstainRate: 1.0}
}

// Caps are the hard limits on what a promoted capability may do.
type Caps struct {
	PerHour, PerDay int
	// MinAge is how long a proposal waits for a person before the controller may
	// approve it, so that someone looking at it can act first.
	MinAge time.Duration
	// MaxRejectAmount is the largest dispute (minor units) whose rejection may
	// be automatic.
	MaxRejectAmount int64
	// MaxPerPass bounds one pass of the controller.
	MaxPerPass int
}

// DefaultCaps are the limits unless a deployment lowers them.
func DefaultCaps() Caps {
	return Caps{PerHour: 10, PerDay: 40, MinAge: time.Minute, MaxRejectAmount: 100_000, MaxPerPass: 20}
}

// EvalSummary is what the gate needs from an evaluation report.
type EvalSummary struct {
	Fingerprint       string
	Model             string
	At                time.Time
	Cases, Passed     int
	Abstentions       int
	AbstentionsPassed int
	RegisteredBy      string // who registered the report these numbers came from
}

// EvalReport is a registered report: per capability scores for a fingerprint.
type EvalReport struct {
	ID           int64
	Fingerprint  string
	Model        string
	At           time.Time
	RegisteredBy string
	ByCapability map[string]EvalSummary
	// Signature is the runner's attestation (SignEval). It is checked when the
	// report is registered and not stored.
	Signature string
}

// Event is one entry in a capability's history.
type Event struct {
	At     time.Time
	By     string // a person, or "autonomy:controller"
	Kind   string // PROMOTED, DEMOTED, APPROVED_FOR_PROMOTION, FLAGGED, ACTION
	Detail string
}

// State is a capability's current standing.
type State struct {
	Capability string
	Level      Level
	// Fingerprint is the agent configuration the promotion rested on (or, while
	// approvals are pending, the one they were given for). A change of
	// configuration demotes the capability and voids pending approvals.
	Fingerprint string
	// Approvals are the people who have approved a pending promotion.
	Approvals []string
	Since     time.Time
	Version   int
}

// Action is something the controller did on its own.
type Action struct {
	ProposalID string
	Capability string
	At         time.Time
	Outcome    string // APPROVED or FAILED
	Result     string
	Flagged    bool
	FlaggedBy  string
	FlagNote   string
}

// Store keeps what the controller needs to remember.
type Store interface {
	State(ctx context.Context, capability string) (State, error)
	// SwapState writes s if the stored version is s.Version.
	SwapState(ctx context.Context, s State) (bool, error)
	States(ctx context.Context) ([]State, error)
	AddEvent(ctx context.Context, capability string, e Event) error
	Events(ctx context.Context, capability string, limit int) ([]Event, error)
	AddEval(ctx context.Context, r EvalReport) (EvalReport, error)
	Evals(ctx context.Context) ([]EvalReport, error) // newest first
	AddAction(ctx context.Context, a Action) error
	Actions(ctx context.Context, capability string, since time.Time) ([]Action, error) // newest first; "" = all
	Flag(ctx context.Context, proposalID, by, note string) (Action, error)
}

// Errors.
var (
	ErrIneligible = errors.New("autonomy: this capability can never be autonomous")
	ErrGateNotMet = errors.New("autonomy: the gate is not met")
	ErrAlready    = errors.New("autonomy: you have already approved this promotion")
	// ErrRegistrant: whoever registered the evaluation a promotion rests on may not promote.
	ErrRegistrant = errors.New("autonomy: you registered the evaluation this promotion rests on, so someone else must approve")
	// ErrUnattested: the evaluation carries no valid signature from the runner.
	ErrUnattested   = errors.New("autonomy: the evaluation is not signed by the evaluation runner")
	ErrNotPerson    = errors.New("autonomy: a person must do this")
	ErrNotFound     = errors.New("autonomy: not found")
	ErrNotAutonomic = errors.New("autonomy: the capability is not autonomous")
)

// Proposals is the part of the proposal service the controller uses.
type Proposals interface {
	List(ctx context.Context, status proposal.Status) ([]proposal.Proposal, error)
	Get(ctx context.Context, id string) (proposal.Proposal, error)
	ApproveAutonomous(ctx context.Context, id, actor, note string) (proposal.Proposal, error)
}

// Catalogue is the reviewed runbook catalogue.
type Catalogue interface {
	Get(id string) (runbook.Runbook, bool)
}

// Disputes and Incidents are what class checks read.
type Disputes interface {
	Get(ctx context.Context, id string) (dispute.Dispute, error)
}
type Incidents interface {
	Get(ctx context.Context, id string) (incident.Incident, error)
}

// Controller owns promotion, demotion and autonomous approval.
type Controller struct {
	Store     Store
	Proposals Proposals
	Catalogue Catalogue
	Disputes  Disputes
	Incidents Incidents
	Gate      Gate
	Caps      Caps
	// Halt, if it returns true, stops all autonomous approval (a kill switch).
	Halt func() bool
	Now  func() time.Time
	// EvalKey, when set, makes a report count only if the runner signed it with
	// this key (SignEval). Without it any person with a login can register any numbers.
	EvalKey []byte

	mu sync.Mutex // one pass at a time, and a pass and a promotion do not interleave
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Eligible reports whether a capability may ever be autonomous.
func (c *Controller) Eligible(capability string) bool {
	switch {
	case capability == CapExceptionAdvice, capability == CapDisputeReject:
		return true
	case strings.HasPrefix(capability, "runbook:"):
		if c.Catalogue == nil {
			return false
		}
		rb, ok := c.Catalogue.Get(strings.TrimPrefix(capability, "runbook:"))
		return ok && rb.AutoRunnable && rb.Approvals <= 1
	}
	return false
}

// Stats is a capability's record in the gate's window.
type Stats struct {
	Window                     time.Duration
	Approved, Rejected, Failed int
	Stale, Expired             int
	DecidedByPeople            int
	ApprovalRate, WilsonLower  float64
	Flagged                    int
	Fingerprint                string // the configuration the record is about: the newest seen
	OtherFingerprints          int    // proposals in the window from a different configuration (not counted)
}

// wilsonLower is the lower bound of the 95% Wilson score interval for k of n.
func wilsonLower(k, n int) float64 {
	if n == 0 {
		return 0
	}
	const z = 1.959964
	p := float64(k) / float64(n)
	nn := float64(n)
	return (p + z*z/(2*nn) - z*math.Sqrt((p*(1-p)+z*z/(4*nn))/nn)) / (1 + z*z/nn)
}

// Record reads a capability's decided proposals from the proposal store. Only
// what people decided counts: the controller's own approvals are not evidence
// that it is right. If the agent's configuration changed within the window,
// only the newest configuration's proposals are counted.
func (c *Controller) Record(ctx context.Context, capability string) (Stats, error) {
	all, err := c.Proposals.List(ctx, "")
	if err != nil {
		return Stats{}, err
	}
	now := c.now()
	st := Stats{Window: c.Gate.Window}
	var mine []proposal.Proposal
	for _, p := range all {
		if CapabilityOf(p, c.Catalogue) != capability || now.Sub(p.ProposedAt) > c.Gate.Window {
			continue
		}
		mine = append(mine, p)
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].ProposedAt.After(mine[j].ProposedAt) })
	if len(mine) > 0 {
		st.Fingerprint = mine[0].Fingerprint
	}
	for _, p := range mine {
		if p.Fingerprint != st.Fingerprint {
			st.OtherFingerprints++
			continue
		}
		byPerson := p.DecidedBy != "" && !strings.HasPrefix(p.DecidedBy, proposal.AutonomyActor)
		switch p.Status {
		case proposal.StatusApproved:
			if byPerson {
				st.Approved++
			}
		case proposal.StatusRejected:
			st.Rejected++
		case proposal.StatusFailed:
			if byPerson {
				st.Failed++
			}
		case proposal.StatusStale:
			st.Stale++
		case proposal.StatusExpired:
			st.Expired++
		}
	}
	st.DecidedByPeople = st.Approved + st.Rejected
	if st.DecidedByPeople > 0 {
		st.ApprovalRate = float64(st.Approved) / float64(st.DecidedByPeople)
		st.WilsonLower = wilsonLower(st.Approved, st.DecidedByPeople)
	}
	acts, err := c.Store.Actions(ctx, capability, now.Add(-c.Gate.Window))
	if err != nil {
		return st, err
	}
	for _, a := range acts {
		if a.Flagged {
			st.Flagged++
		}
		if a.Outcome == "FAILED" {
			st.Failed++
		}
	}
	return st, nil
}

// GateResult is whether a capability meets the gate, and why not.
type GateResult struct {
	Met         bool
	Reasons     []string
	Stats       Stats
	Eval        *EvalSummary
	Fingerprint string
}

// Evaluate checks a capability against the gate now.
func (c *Controller) Evaluate(ctx context.Context, capability string) (GateResult, error) {
	var res GateResult
	if !c.Eligible(capability) {
		res.Reasons = []string{"this capability can never be autonomous"}
		return res, nil
	}
	st, err := c.Record(ctx, capability)
	if err != nil {
		return res, err
	}
	res.Stats, res.Fingerprint = st, st.Fingerprint
	g := c.Gate
	no := func(f string, a ...any) { res.Reasons = append(res.Reasons, fmt.Sprintf(f, a...)) }
	if st.Fingerprint == "" {
		no("no proposals in the last %s, so no configuration to vouch for", g.Window)
	}
	if st.DecidedByPeople < g.MinDecided {
		no("only %d proposals were decided by people in the window; %d are needed", st.DecidedByPeople, g.MinDecided)
	} else {
		if st.ApprovalRate < g.MinApproval {
			no("people approved %.1f%% of the proposals; %.1f%% is needed", 100*st.ApprovalRate, 100*g.MinApproval)
		}
		if st.WilsonLower < g.MinWilsonLower {
			no("the lower bound of the approval rate is %.1f%%; %.1f%% is needed", 100*st.WilsonLower, 100*g.MinWilsonLower)
		}
	}
	if st.Failed > g.MaxFailed {
		no("%d approved proposals or autonomous actions failed; %d are allowed", st.Failed, g.MaxFailed)
	}
	if st.Flagged > 0 {
		no("%d autonomous actions were flagged as wrong in the window", st.Flagged)
	}
	evals, err := c.Store.Evals(ctx)
	if err != nil {
		return res, err
	}
	var best *EvalSummary
	for _, r := range evals {
		if r.Fingerprint != st.Fingerprint {
			continue
		}
		if s, ok := r.ByCapability[capability]; ok {
			s.Fingerprint, s.Model, s.At, s.RegisteredBy = r.Fingerprint, r.Model, r.At, r.RegisteredBy
			best = &s
			break // newest first
		}
	}
	switch {
	case st.Fingerprint == "":
	case best == nil:
		no("no evaluation of this capability has been registered for the agent's current configuration (%s)", st.Fingerprint[:min(8, len(st.Fingerprint))])
	default:
		res.Eval = best
		if c.now().Sub(best.At) > g.EvalMaxAge {
			no("the evaluation is %s old; at most %s is allowed", c.now().Sub(best.At).Round(time.Hour), g.EvalMaxAge)
		}
		if best.Cases < g.MinEvalCases {
			no("the evaluation covers %d cases; %d are needed", best.Cases, g.MinEvalCases)
		}
		if best.Cases > 0 && float64(best.Passed)/float64(best.Cases) < g.MinEvalRate {
			no("the evaluation passed %d of %d cases; %.0f%% is needed", best.Passed, best.Cases, 100*g.MinEvalRate)
		}
		if best.Abstentions > 0 && float64(best.AbstentionsPassed)/float64(best.Abstentions) < g.MinAbstainRate {
			no("the agent proposed something in %d of %d cases where nothing should be proposed", best.Abstentions-best.AbstentionsPassed, best.Abstentions)
		}
		if best.Abstentions == 0 {
			no("the evaluation has no case in which the right answer is to propose nothing")
		}
	}
	res.Met = len(res.Reasons) == 0
	return res, nil
}

func person(by string) error {
	by = strings.TrimSpace(by)
	l := strings.ToLower(by)
	if by == "" || strings.HasPrefix(l, "agent:") || strings.HasPrefix(l, proposal.AutonomyActor) {
		return ErrNotPerson
	}
	return nil
}

// Promote records a person's approval of making a capability autonomous. Two
// different people must approve, and the gate must be met when the last of them
// does; the capability then rests on the configuration the gate was met for.
func (c *Controller) Promote(ctx context.Context, capability, by, note string) (State, error) {
	if err := person(by); err != nil {
		return State{}, err
	}
	by = strings.TrimSpace(by)
	if !c.Eligible(capability) {
		return State{}, ErrIneligible
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for attempt := 0; attempt < 4; attempt++ {
		s, err := c.Store.State(ctx, capability)
		if err != nil {
			return State{}, err
		}
		if s.Level == Autonomous {
			return s, nil
		}
		for _, a := range s.Approvals {
			if strings.EqualFold(a, by) {
				return s, ErrAlready
			}
		}
		g, err := c.Evaluate(ctx, capability)
		if err != nil {
			return s, err
		}
		if !g.Met {
			return s, fmt.Errorf("%w: %s", ErrGateNotMet, strings.Join(g.Reasons, "; "))
		}
		// The person who put the evidence in cannot also be one of the two who act on it.
		if g.Eval != nil && strings.EqualFold(g.Eval.RegisteredBy, by) {
			return s, ErrRegistrant
		}
		// An approval vouches for one configuration. If it has changed since the first
		// approval, that approval is void: the two people must vouch for the same thing.
		if s.Fingerprint != g.Fingerprint {
			s.Approvals = nil
		}
		s.Approvals = append(append([]string(nil), s.Approvals...), by)
		s.Fingerprint = g.Fingerprint
		if len(s.Approvals) >= 2 {
			s.Level, s.Since = Autonomous, c.now()
		}
		if ok, err := c.Store.SwapState(ctx, s); err != nil {
			return s, err
		} else if !ok {
			continue
		}
		kind, detail := "APPROVED_FOR_PROMOTION", fmt.Sprintf("%s approved; the gate is met (%d decided, %.1f%% approved, evaluation %d of %d)", by, g.Stats.DecidedByPeople, 100*g.Stats.ApprovalRate, g.Eval.Passed, g.Eval.Cases)
		if s.Level == Autonomous {
			kind, detail = "PROMOTED", fmt.Sprintf("promoted by %s; configuration %s; %s", strings.Join(s.Approvals, " and "), g.Fingerprint, strings.TrimSpace(note))
		}
		c.Store.AddEvent(ctx, capability, Event{At: c.now(), By: by, Kind: kind, Detail: detail})
		return s, nil
	}
	return State{}, errors.New("autonomy: the state kept changing; try again")
}

// Demote returns a capability to review, at once. One person is enough, and the
// controller does it itself when something goes wrong.
func (c *Controller) Demote(ctx context.Context, capability, by, reason string) (State, error) {
	if by != controllerName && person(by) != nil {
		return State{}, ErrNotPerson
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.demoteLocked(ctx, capability, strings.TrimSpace(by), reason)
}

const controllerName = proposal.AutonomyActor + "controller"

func (c *Controller) demoteLocked(ctx context.Context, capability, by, reason string) (State, error) {
	for attempt := 0; attempt < 4; attempt++ {
		s, err := c.Store.State(ctx, capability)
		if err != nil {
			return State{}, err
		}
		if s.Level != Autonomous && len(s.Approvals) == 0 {
			return s, nil
		}
		s.Level, s.Approvals, s.Fingerprint, s.Since = Review, nil, "", c.now()
		if ok, err := c.Store.SwapState(ctx, s); err != nil {
			return s, err
		} else if !ok {
			continue
		}
		c.Store.AddEvent(ctx, capability, Event{At: c.now(), By: by, Kind: "DEMOTED", Detail: reason})
		return s, nil
	}
	return State{}, errors.New("autonomy: the state kept changing; try again")
}

// Flag marks an autonomous action as wrong. The capability is demoted at once:
// one mistake an auditor can see is enough to take the privilege away.
func (c *Controller) Flag(ctx context.Context, proposalID, by, note string) (Action, error) {
	if err := person(by); err != nil {
		return Action{}, err
	}
	a, err := c.Store.Flag(ctx, proposalID, strings.TrimSpace(by), strings.TrimSpace(note))
	if err != nil {
		return a, err
	}
	c.Store.AddEvent(ctx, a.Capability, Event{At: c.now(), By: strings.TrimSpace(by), Kind: "FLAGGED", Detail: fmt.Sprintf("action on %s flagged as wrong: %s", proposalID, strings.TrimSpace(note))})
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.demoteLocked(ctx, a.Capability, controllerName, "an autonomous action was flagged as wrong by "+strings.TrimSpace(by))
	return a, err
}

// RegisterEval stores an evaluation report. A person attests that it was run on
// the configuration it names.
func (c *Controller) RegisterEval(ctx context.Context, r EvalReport, by string) (EvalReport, error) {
	if err := person(by); err != nil {
		return EvalReport{}, err
	}
	if r.Fingerprint == "" || len(r.ByCapability) == 0 {
		return EvalReport{}, errors.New("autonomy: an evaluation needs a fingerprint and results for at least one capability")
	}
	if len(c.EvalKey) > 0 {
		// Checked on the report exactly as the runner made it, before anything is adjusted.
		if r.At.IsZero() || !validEvalSignature(c.EvalKey, r, r.Signature) {
			return EvalReport{}, ErrUnattested
		}
	}
	r.RegisteredBy = strings.TrimSpace(by)
	if r.At.IsZero() || r.At.After(c.now().Add(time.Minute)) {
		r.At = c.now()
	}
	return c.Store.AddEval(ctx, r)
}
