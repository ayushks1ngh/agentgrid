package proposal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/core/runbook"
)

// Disputes is the part of the dispute service proposals need.
type Disputes interface {
	Get(ctx context.Context, id string) (dispute.Dispute, error)
	Decide(ctx context.Context, id string, dec dispute.Decision) (dispute.Dispute, error)
}

// Incidents is the part of the incident service proposals need.
type Incidents interface {
	Get(ctx context.Context, id string) (incident.Incident, error)
}

// Catalogue is the reviewed runbook catalogue.
type Catalogue interface {
	Get(id string) (runbook.Runbook, bool)
}

// Runner carries out a runbook for an incident as the people who approved it.
// ok is false when a step failed; summary says what happened either way.
type Runner interface {
	RunRunbook(ctx context.Context, incidentID string, rb runbook.Runbook, approvers []string) (summary string, ok bool, err error)
}

// Risk is the back office's risk-rule review and publication (ADR-029).
type Risk interface {
	// Review tests rules on replayed history. It returns the evidence (JSON),
	// the reasons the change may not go forward, and the version in force; an
	// error means the rules did not parse or history was unavailable.
	Review(ctx context.Context, rules []byte) (evidence string, violations []string, current int, err error)
	CurrentVersion(ctx context.Context) (int, error)
	Publish(ctx context.Context, rules []byte, approvers []string) (string, error)
}

// Config bounds what agents can do.
type Config struct {
	TTL          time.Duration // how long a proposal waits for a person; default 24h
	PerAgentHour int           // proposals one agent may make per hour; default 30
}

const (
	MaxRationale = 600
	AgentPrefix  = "agent:"
)

// Service creates, decides and expires proposals.
type Service struct {
	cfg        Config
	store      Store
	disputes   Disputes
	exceptions reconciliation.ExceptionStore
	incidents  Incidents
	catalogue  Catalogue
	runner     Runner
	risk       Risk
	now        func() time.Time
}

// WithRisk turns on risk-rule proposals (ADR-029).
func (s *Service) WithRisk(r Risk) *Service {
	s.risk = r
	return s
}

// WithRunbooks turns on runbook proposals (ADR-027).
func (s *Service) WithRunbooks(i Incidents, c Catalogue, r Runner) *Service {
	s.incidents, s.catalogue, s.runner = i, c, r
	return s
}

func New(cfg Config, store Store, d Disputes, e reconciliation.ExceptionStore, now func() time.Time) *Service {
	if cfg.TTL == 0 {
		cfg.TTL = 24 * time.Hour
	}
	if cfg.PerAgentHour == 0 {
		cfg.PerAgentHour = 30
	}
	if now == nil {
		now = time.Now
	}
	return &Service{cfg: cfg, store: store, disputes: d, exceptions: e, now: now}
}

// Request is what an agent submits.
type Request struct {
	Agent     string // the agent's id; stored as "agent:<id>"
	Kind      SubjectKind
	SubjectID string
	Action    Action
	Remedy    string
	Advice    Advice
	Runbook   string
	Payload   string
	Rationale string
	// Fingerprint is the proposing agent's configuration, as its service reports it.
	Fingerprint string
}

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func cleanText(s string, max int) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", bad("a rationale is required")
	}
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return "", bad("rationale is longer than %d characters", max)
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(' ')
		case unicode.IsControl(r):
			return "", bad("rationale has a control character")
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), nil
}

func newID(now time.Time) string {
	var b [4]byte
	rand.Read(b[:])
	return "P-" + now.UTC().Format("20060102") + "-" + hex.EncodeToString(b[:])
}

func disputeBasis(d dispute.Dispute) string {
	rec := "-"
	if d.Recommendation != nil {
		rec = string(d.Recommendation.Outcome) + "/" + string(d.Recommendation.Remedy)
	}
	return string(d.Status) + "|" + rec
}

func incidentBasis(i incident.Incident) string {
	return string(i.Status) + "|" + string(i.Kind) + "|" + i.Subject
}

func exceptionBasis(e reconciliation.Exception) string {
	return string(e.Status) + "|" + string(e.Kind) + "|" + string(e.Action)
}

// Propose records an agent's suggestion. The same suggestion again returns the
// waiting one; a different suggestion for a subject that already has one
// waiting is refused, so a person never faces two conflicting proposals.
func (s *Service) Propose(ctx context.Context, r Request) (Proposal, bool, error) {
	agent := strings.TrimSpace(r.Agent)
	if agent == "" || len(agent) > 64 || strings.ContainsFunc(agent, unicode.IsControl) {
		return Proposal{}, false, bad("agent id")
	}
	by := AgentPrefix + strings.TrimPrefix(agent, AgentPrefix)
	rationale, err := cleanText(r.Rationale, MaxRationale)
	if err != nil {
		return Proposal{}, false, err
	}
	now := s.now()
	p := Proposal{
		ID: newID(now), Kind: r.Kind, SubjectID: r.SubjectID, Action: r.Action, Rationale: rationale,
		ProposedBy: by, ProposedAt: now, ExpiresAt: now.Add(s.cfg.TTL), Status: StatusPending, Rules: AgreementNone,
		Fingerprint: trim(r.Fingerprint, 64),
	}
	switch r.Action {
	case ActionDecideUphold, ActionDecideReject:
		if r.Kind != SubjectDispute {
			return Proposal{}, false, bad("a ruling is about a dispute")
		}
		d, err := s.disputes.Get(ctx, r.SubjectID)
		if err != nil {
			return Proposal{}, false, ErrSubjectGone
		}
		if d.Status != dispute.StatusInvestigating {
			return Proposal{}, false, fmt.Errorf("%w (status %s: a ruling needs triage first)", ErrSubjectGone, d.Status)
		}
		p.Basis = disputeBasis(d)
		if r.Action == ActionDecideUphold {
			remedy := dispute.Remedy(r.Remedy)
			if remedy == dispute.RemedyNone && d.Recommendation != nil {
				remedy = d.Recommendation.Remedy
			}
			if remedy != dispute.RemedySettlement && remedy != dispute.RemedyRemitter {
				return Proposal{}, false, bad("upholding needs a remedy (SETTLEMENT_ADJUSTMENT or REMITTER_REFUND)")
			}
			p.Remedy = string(remedy)
		} else if r.Remedy != "" {
			return Proposal{}, false, bad("a rejection has no remedy")
		}
		p.Rules = agreement(d.Recommendation, r.Action, p.Remedy)
	case ActionAdvise:
		if !r.Advice.Valid() {
			return Proposal{}, false, bad("advice must be one of WAIT, CONTACT_BANK, ESCALATE, LIKELY_BENIGN, NEEDS_INFO")
		}
		p.Advice = r.Advice
		switch r.Kind {
		case SubjectDispute:
			d, err := s.disputes.Get(ctx, r.SubjectID)
			if err != nil || d.Status.Terminal() {
				return Proposal{}, false, ErrSubjectGone
			}
			p.Basis = disputeBasis(d)
		case SubjectException:
			e, ok, err := s.exceptions.Get(ctx, r.SubjectID)
			if err != nil || !ok || e.Status != reconciliation.StatusOpen {
				return Proposal{}, false, ErrSubjectGone
			}
			p.Basis = exceptionBasis(e)
		default:
			return Proposal{}, false, bad("subject kind")
		}
	case ActionRunRunbook:
		if r.Kind != SubjectIncident || s.incidents == nil || s.catalogue == nil {
			return Proposal{}, false, bad("a runbook is proposed for an incident")
		}
		inc, err := s.incidents.Get(ctx, r.SubjectID)
		if err != nil || inc.Status != incident.StatusOpen {
			return Proposal{}, false, ErrSubjectGone
		}
		rb, ok := s.catalogue.Get(r.Runbook)
		if !ok {
			return Proposal{}, false, bad("no such runbook")
		}
		if !rb.Fits(string(inc.Kind), inc.Subject) {
			return Proposal{}, false, bad("%s is not meant for this incident (%s %s)", rb.ID, inc.Kind, inc.Subject)
		}
		p.Runbook, p.Basis, p.Required = rb.ID, incidentBasis(inc), rb.Approvals
	case ActionPublishRiskRules:
		if r.Kind != SubjectRisk || r.SubjectID != RiskSubject || s.risk == nil {
			return Proposal{}, false, bad("risk rules are proposed for %q", RiskSubject)
		}
		if len(r.Payload) == 0 || len(r.Payload) > 64<<10 {
			return Proposal{}, false, bad("the rules must be between 1 byte and 64 KB")
		}
		evidence, violations, cur, err := s.risk.Review(ctx, []byte(r.Payload))
		if err != nil {
			return Proposal{}, false, bad("%v", err)
		}
		if len(violations) > 0 {
			return Proposal{}, false, bad("the change cannot go forward: %s", strings.Join(violations, "; "))
		}
		p.Payload, p.Evidence, p.Basis, p.Required = r.Payload, evidence, fmt.Sprintf("version=%d", cur), 2
	default:
		return Proposal{}, false, bad("unknown action")
	}
	if p.Required == 0 {
		p.Required = 1
	}
	n, err := s.store.CountBy(ctx, by, now.Add(-time.Hour))
	if err != nil {
		return Proposal{}, false, err
	}
	if n >= s.cfg.PerAgentHour {
		return Proposal{}, false, ErrRateLimited
	}
	got, created, err := s.store.Create(ctx, p)
	if err != nil {
		return Proposal{}, false, err
	}
	if !created {
		if got.Action == p.Action && got.Advice == p.Advice && got.Remedy == p.Remedy && got.Runbook == p.Runbook && got.Payload == p.Payload {
			return got, false, nil
		}
		return Proposal{}, false, ErrConflict
	}
	return got, true, nil
}

func agreement(rec *dispute.Recommendation, a Action, remedy string) Agreement {
	if rec == nil || rec.Outcome == dispute.OutcomeNeedsReview {
		return AgreementDiffers // rules had no answer, so a ruling goes beyond them; say so
	}
	if a == ActionDecideReject && rec.Outcome == dispute.OutcomeReject {
		return AgreementAgrees
	}
	if a == ActionDecideUphold && rec.Outcome == dispute.OutcomeUphold && string(rec.Remedy) == remedy {
		return AgreementAgrees
	}
	return AgreementDiffers
}

// swap writes q if the stored copy is still in status from at the version q
// carries; on success q's version moves on, so q can be swapped again.
func (s *Service) swap(ctx context.Context, q *Proposal, from Status) bool {
	ok, err := s.store.Swap(ctx, *q, from)
	if err != nil || !ok {
		return false
	}
	q.Version++
	return true
}

// expireIfDue moves an overdue pending proposal to EXPIRED.
func (s *Service) expireIfDue(ctx context.Context, p Proposal) Proposal {
	if p.Status == StatusPending && !s.now().Before(p.ExpiresAt) {
		q := p
		q.Status = StatusExpired
		if s.swap(ctx, &q, StatusPending) {
			return q
		}
		if cur, err := s.store.Get(ctx, p.ID); err == nil {
			return cur
		}
	}
	return p
}

// Get returns a proposal, expiring it first if it is overdue.
func (s *Service) Get(ctx context.Context, id string) (Proposal, error) {
	p, err := s.store.Get(ctx, id)
	if err != nil {
		return Proposal{}, err
	}
	return s.expireIfDue(ctx, p), nil
}

// List returns proposals, expiring overdue pending ones first.
func (s *Service) List(ctx context.Context, status Status) ([]Proposal, error) {
	all, err := s.store.List(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []Proposal
	for _, p := range all {
		p = s.expireIfDue(ctx, p)
		if status == "" || p.Status == status {
			out = append(out, p)
		}
	}
	return out, nil
}

func person(by string) error {
	by = strings.TrimSpace(by)
	if by == "" {
		return fmt.Errorf("%w: who is deciding?", ErrInvalid)
	}
	if l := strings.ToLower(by); strings.HasPrefix(l, AgentPrefix) || strings.HasPrefix(l, AutonomyActor) {
		return ErrAgentDecider
	}
	return nil
}

// basisNow fingerprints the subject as it is now.
func (s *Service) basisNow(ctx context.Context, p Proposal) string {
	switch p.Kind {
	case SubjectDispute:
		if d, err := s.disputes.Get(ctx, p.SubjectID); err == nil {
			return disputeBasis(d)
		}
	case SubjectException:
		if e, ok, err := s.exceptions.Get(ctx, p.SubjectID); err == nil && ok {
			return exceptionBasis(e)
		}
	case SubjectRisk:
		if s.risk != nil {
			if v, err := s.risk.CurrentVersion(ctx); err == nil {
				return fmt.Sprintf("version=%d", v)
			}
		}
	case SubjectIncident:
		if s.incidents != nil {
			if i, err := s.incidents.Get(ctx, p.SubjectID); err == nil {
				return incidentBasis(i)
			}
		}
	}
	return ""
}

func hasPerson(list []string, who string) bool {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), who) {
			return true
		}
	}
	return false
}

// Approve records a person's approval. When enough different people have
// approved (one, unless the runbook asks for two) exactly one caller claims the
// proposal and carries it out as the approvers. The subject must still be as
// the agent saw it. While more approvals are needed the proposal stays PENDING
// and is returned with the approvals so far.
func (s *Service) Approve(ctx context.Context, id, by, note string) (Proposal, error) {
	if err := person(by); err != nil {
		return Proposal{}, err
	}
	return s.approve(ctx, id, strings.TrimSpace(by), note, false)
}

// AutonomyActor is the prefix of the name an autonomous approval is recorded
// under, so it can never be mistaken for a person (ADR-030).
const AutonomyActor = "autonomy:"

// ErrNotAutonomous is returned when a proposal is not of a kind that may ever
// be approved without a person.
var ErrNotAutonomous = errors.New("proposal: this kind of proposal always needs a person")

// ApproveAutonomous approves a proposal on behalf of the autonomy controller,
// which has already decided that its capability is allowed to act (a level the
// gate granted, a class of case it covers, a daily cap not reached). The class
// of proposals that may ever be approved this way is fixed here, in code, and is
// narrow: advice (no effect), the rejection of a dispute (no money moves), and
// a runbook that needs one person. Anything that moves money, restarts
// something, changes rules or onboards a bank always needs people.
func (s *Service) ApproveAutonomous(ctx context.Context, id, actor, note string) (Proposal, error) {
	if !strings.HasPrefix(actor, AutonomyActor) || len(actor) <= len(AutonomyActor) {
		return Proposal{}, fmt.Errorf("%w: an autonomous approval must name its capability", ErrInvalid)
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		return Proposal{}, err
	}
	switch p.Action {
	case ActionAdvise, ActionDecideReject:
	case ActionRunRunbook:
		if p.Required > 1 {
			return p, ErrNotAutonomous
		}
	default:
		return p, ErrNotAutonomous
	}
	if p.Required > 1 {
		return p, ErrNotAutonomous
	}
	return s.approve(ctx, id, actor, note, true)
}

func (s *Service) approve(ctx context.Context, id, by, note string, auto bool) (Proposal, error) {
	for attempt := 0; attempt < 4; attempt++ {
		p, err := s.Get(ctx, id)
		if err != nil {
			return Proposal{}, err
		}
		switch p.Status {
		case StatusExpired:
			return p, ErrExpired
		case StatusPending:
		default:
			return p, fmt.Errorf("%w (%s)", ErrNotPending, p.Status)
		}
		now := s.now()
		// The subject must still be what the agent looked at.
		if cur := s.basisNow(ctx, p); cur != p.Basis {
			q := p
			q.Status, q.DecidedBy, q.DecidedAt, q.Result = StatusStale, by, now, "the subject changed (was "+p.Basis+", now "+cur+")"
			if s.swap(ctx, &q, StatusPending) {
				return q, ErrStale
			}
			continue
		}
		if hasPerson(p.Approvals, by) {
			return p, ErrAlready
		}
		approvals := append(append([]string(nil), p.Approvals...), by)
		need := p.Required
		var rb runbook.Runbook
		if p.Action == ActionRunRunbook {
			var ok bool
			if s.catalogue != nil {
				rb, ok = s.catalogue.Get(p.Runbook)
			}
			if !ok {
				q := p
				q.Status, q.DecidedBy, q.DecidedAt, q.Result = StatusFailed, by, now, "the runbook is no longer in the catalogue"
				if s.swap(ctx, &q, StatusPending) {
					return q, ErrRunFailed
				}
				continue
			}
			if rb.Approvals > need { // the catalogue was tightened after the proposal
				need = rb.Approvals
			}
		}
		if need < 1 {
			need = 1
		}
		if auto && need > 1 { // the catalogue was tightened after the proposal
			return p, ErrNotAutonomous
		}
		if len(approvals) < need {
			q := p
			q.Approvals, q.DecidedBy, q.DecisionNote = approvals, by, trim(note, 200)
			if s.swap(ctx, &q, StatusPending) {
				return q, nil
			}
			continue
		}
		if p.Action == ActionPublishRiskRules {
			// The evidence was computed when the change was proposed; history has
			// moved since. The last approver's decision is made on a fresh test.
			if _, viol, _, rerr := s.risk.Review(ctx, []byte(p.Payload)); rerr != nil || len(viol) > 0 {
				q := p
				why := "the change no longer passes the tests on current history"
				if rerr != nil {
					why = "the change could not be re-tested: " + rerr.Error()
				} else {
					why += ": " + strings.Join(viol, "; ")
				}
				q.Status, q.DecidedBy, q.DecidedAt, q.Result = StatusStale, by, now, why
				if s.swap(ctx, &q, StatusPending) {
					return q, ErrStale
				}
				continue
			}
		}
		claim := p
		claim.Approvals, claim.Status, claim.DecidedBy, claim.DecidedAt, claim.DecisionNote = approvals, StatusApplying, by, now, trim(note, 200)
		if !s.swap(ctx, &claim, StatusPending) {
			continue // someone else wrote first: look again
		}
		return s.apply(ctx, p, claim, rb, by, note)
	}
	return Proposal{}, ErrNotPending
}

// apply carries out a claimed proposal.
func (s *Service) apply(ctx context.Context, orig, claim Proposal, rb runbook.Runbook, by, note string) (Proposal, error) {
	// The proposal is already claimed. If the approver's connection drops now, the
	// action and the write that records its outcome must still finish, or the
	// proposal stays APPLYING with a half-run action and no record.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	done := claim
	switch orig.Action {
	case ActionDecideUphold, ActionDecideReject:
		dec := dispute.Decision{By: by, Remedy: dispute.Remedy(orig.Remedy),
			Note: fmt.Sprintf("approved proposal %s from %s: %s", orig.ID, orig.ProposedBy, trim(note, 120))}
		if strings.HasPrefix(by, AutonomyActor) {
			dec.Note = fmt.Sprintf("approved automatically (%s) proposal %s from %s: %s", by, orig.ID, orig.ProposedBy, trim(note, 120))
		}
		dec.Outcome = dispute.OutcomeReject
		if orig.Action == ActionDecideUphold {
			dec.Outcome = dispute.OutcomeUphold
		}
		d, derr := s.disputes.Decide(ctx, orig.SubjectID, dec)
		switch {
		case errors.Is(derr, dispute.ErrSamePerson):
			// The rule is about who raised the dispute; a different person may approve.
			back := claim
			back.Status, back.DecidedBy, back.DecidedAt, back.DecisionNote, back.Approvals = StatusPending, "", time.Time{}, "", orig.Approvals
			s.swap(ctx, &back, StatusApplying)
			return orig, derr
		case derr != nil:
			done.Status, done.Result = StatusFailed, derr.Error()
			s.swap(ctx, &done, StatusApplying)
			return done, derr
		default:
			done.Result = "dispute is now " + string(d.Status)
		}
	case ActionAdvise:
		done.Result = "advice acknowledged"
	case ActionPublishRiskRules:
		msg, perr := s.risk.Publish(ctx, []byte(orig.Payload), claim.Approvals)
		done.Result = trim(msg, 1000)
		if perr != nil {
			done.Status, done.Result = StatusFailed, trim(perr.Error(), 1000)
			s.swap(ctx, &done, StatusApplying)
			return done, fmt.Errorf("%w: %v", ErrRunFailed, perr)
		}
	case ActionRunRunbook:
		summary, ok, rerr := s.runner.RunRunbook(ctx, orig.SubjectID, rb, claim.Approvals)
		done.Result = trim(summary, 1000)
		if rerr != nil || !ok {
			done.Status = StatusFailed
			s.swap(ctx, &done, StatusApplying)
			if rerr != nil {
				return done, fmt.Errorf("%w: %v", ErrRunFailed, rerr)
			}
			return done, ErrRunFailed
		}
	}
	done.Status = StatusApproved
	s.swap(ctx, &done, StatusApplying)
	return done, nil
}

// Reject records that a person did not accept a proposal. Nothing changes.
func (s *Service) Reject(ctx context.Context, id, by, note string) (Proposal, error) {
	if err := person(by); err != nil {
		return Proposal{}, err
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		return Proposal{}, err
	}
	if p.Status != StatusPending {
		return p, fmt.Errorf("%w (%s)", ErrNotPending, p.Status)
	}
	q := p
	q.Status, q.DecidedBy, q.DecidedAt, q.DecisionNote = StatusRejected, strings.TrimSpace(by), s.now(), trim(note, 200)
	if !s.swap(ctx, &q, StatusPending) {
		return p, ErrNotPending
	}
	return q, nil
}

func trim(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > n {
		r := []rune(s)
		return string(r[:n])
	}
	return s
}
