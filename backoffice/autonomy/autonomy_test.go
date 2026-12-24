package autonomy

import (
	"context"
	"errors"
	"fmt"
	"github.com/ayushks1ngh/npci/agent/eval"
	"strings"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/runbook"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var t0 = time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC)

type cat map[string]runbook.Runbook

func (c cat) Get(id string) (runbook.Runbook, bool) { r, ok := c[id]; return r, ok }

type runner struct {
	mu   sync.Mutex
	runs []string
	fail bool
}

func (r *runner) RunRunbook(_ context.Context, inc string, rb runbook.Runbook, who []string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, inc+"/"+rb.ID+"/"+strings.Join(who, "+"))
	return rb.ID + " ran", !r.fail, nil
}

type rig struct {
	t         *testing.T
	now       time.Time
	mu        sync.Mutex
	props     *proposal.Service
	pstore    *proposal.Memory
	disputes  *dispute.Service
	exc       *reconciliation.MemoryStore
	proj      *reconciliation.Projection
	incs      *incident.Memory
	run       *runner
	ctl       *Controller
	fp        string
	halted    bool
	catalogue cat
}

const fp1 = "fingerprint-one-0000000000000000"

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, now: t0, fp: fp1, proj: reconciliation.NewProjection(), exc: reconciliation.NewMemoryStore(), incs: incident.NewMemory(), run: &runner{}}
	clock := func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now }
	bus := eventbus.NewMemory()
	r.disputes = dispute.New(dispute.Config{InvestigateWithin: 48 * time.Hour, RefundWithin: 24 * time.Hour}, dispute.NewMemory(), r.proj, r.exc, bus, clock)
	r.pstore = proposal.NewMemory()
	r.catalogue = cat{
		"RB-DEEMED": {ID: "RB-DEEMED", Title: "d", AppliesTo: []string{"DEEMED_BACKLOG"}, Approvals: 1, AutoRunnable: true, Steps: []runbook.Step{{Op: "reconcile"}}},
		"RB-MANUAL": {ID: "RB-MANUAL", Title: "m", AppliesTo: []string{"DEEMED_BACKLOG"}, Approvals: 1, Steps: []runbook.Step{{Op: "reconcile"}}},
	}
	is := incident.NewService(r.incs, clock)
	r.props = proposal.New(proposal.Config{TTL: 240 * time.Hour, PerAgentHour: 100000}, r.pstore, r.disputes, r.exc, clock).WithRunbooks(is, r.catalogue, r.run)
	r.ctl = &Controller{Store: NewMemory(), Proposals: r.props, Catalogue: r.catalogue, Disputes: r.disputes, Incidents: is,
		Gate: Gate{Window: 30 * 24 * time.Hour, MinDecided: 20, MinApproval: 0.9, MinWilsonLower: 0.8, MaxFailed: 0, EvalMaxAge: 10 * 24 * time.Hour,
			MinEvalCases: 5, MinEvalRate: 0.9, MinAbstainRate: 1},
		Caps: Caps{PerHour: 5, PerDay: 12, MinAge: time.Minute, MaxRejectAmount: 100_000, MaxPerPass: 50},
		Halt: func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.halted }, Now: clock}
	return r
}

func (r *rig) advance(d time.Duration) { r.mu.Lock(); r.now = r.now.Add(d); r.mu.Unlock() }

// decided records a human-decided proposal for a capability, straight into the store.
func (r *rig) decided(capability string, status proposal.Status, by string, fp string, n int) {
	for i := 0; i < n; i++ {
		p := proposal.Proposal{ID: fmt.Sprintf("H-%s-%s-%d-%d", capability, status, r.pstoreCount(), i), ProposedBy: "agent:a", ProposedAt: r.now.Add(-time.Duration(i+1) * time.Minute),
			Rationale: "x", Status: proposal.StatusPending, Fingerprint: fp, Required: 1, Rules: proposal.AgreementAgrees}
		switch capability {
		case CapExceptionAdvice:
			p.Kind, p.SubjectID, p.Action, p.Advice = proposal.SubjectException, p.ID, proposal.ActionAdvise, proposal.AdviceWait
		case CapDisputeReject:
			p.Kind, p.SubjectID, p.Action = proposal.SubjectDispute, p.ID, proposal.ActionDecideReject
		default:
			p.Kind, p.SubjectID, p.Action, p.Runbook = proposal.SubjectIncident, p.ID, proposal.ActionRunRunbook, strings.TrimPrefix(capability, "runbook:")
		}
		if _, _, err := r.pstore.Create(context.Background(), p); err != nil {
			r.t.Fatal(err)
		}
		q := p
		q.Status, q.DecidedBy, q.DecidedAt = status, by, r.now
		if ok, err := r.pstore.Swap(context.Background(), q, proposal.StatusPending); err != nil || !ok {
			r.t.Fatal(ok, err)
		}
	}
}

func (r *rig) pstoreCount() int { l, _ := r.pstore.List(context.Background(), ""); return len(l) }

func (r *rig) eval(capability, fp string, cases, passed, abstain, abstainPassed int, at time.Time) {
	_, err := r.ctl.RegisterEval(context.Background(), EvalReport{Fingerprint: fp, Model: "m", At: at, ByCapability: map[string]EvalSummary{
		capability: {Cases: cases, Passed: passed, Abstentions: abstain, AbstentionsPassed: abstainPassed}}}, "eli")
	if err != nil {
		r.t.Fatal(err)
	}
}

// earned gives a capability a clean record and a passing evaluation.
func (r *rig) earned(capability string) {
	r.decided(capability, proposal.StatusApproved, "asha", fp1, 38)
	r.decided(capability, proposal.StatusRejected, "ravi", fp1, 2)
	r.eval(capability, fp1, 10, 10, 3, 3, r.now)
}

func TestWilsonLowerBoundRewardsALongerRecord(t *testing.T) {
	if wilsonLower(0, 0) != 0 {
		t.Fatal("no data")
	}
	a, b := wilsonLower(5, 5), wilsonLower(50, 50)
	if !(a < b) || a > 0.6 || b < 0.9 {
		t.Fatalf("5 of 5: %.3f, 50 of 50: %.3f", a, b)
	}
	if wilsonLower(45, 50) >= wilsonLower(50, 50) {
		t.Fatal("a worse record must not score higher")
	}
}

func TestOnlyNarrowClassesAreEverEligibleAndCapabilityOfSaysWhich(t *testing.T) {
	r := newRig(t)
	for cap, want := range map[string]bool{CapExceptionAdvice: true, CapDisputeReject: true, "runbook:RB-DEEMED": true, "runbook:RB-MANUAL": false,
		"runbook:RB-NONE": false, "dispute_uphold": false, "risk_rules": false, "onboarding": false, "": false} {
		if got := r.ctl.Eligible(cap); got != want {
			t.Errorf("%q eligible=%v, want %v", cap, got, want)
		}
	}
	mk := func(k proposal.SubjectKind, a proposal.Action, rb string) proposal.Proposal {
		return proposal.Proposal{Kind: k, Action: a, Runbook: rb}
	}
	for name, c := range map[string]struct {
		p    proposal.Proposal
		want string
	}{
		"exception advice": {mk(proposal.SubjectException, proposal.ActionAdvise, ""), CapExceptionAdvice},
		"dispute advice":   {mk(proposal.SubjectDispute, proposal.ActionAdvise, ""), ""},
		"dispute reject":   {mk(proposal.SubjectDispute, proposal.ActionDecideReject, ""), CapDisputeReject},
		"dispute uphold":   {mk(proposal.SubjectDispute, proposal.ActionDecideUphold, ""), ""},
		"auto runbook":     {mk(proposal.SubjectIncident, proposal.ActionRunRunbook, "RB-DEEMED"), "runbook:RB-DEEMED"},
		"manual runbook":   {mk(proposal.SubjectIncident, proposal.ActionRunRunbook, "RB-MANUAL"), ""},
		"risk rules":       {mk(proposal.SubjectRisk, proposal.ActionPublishRiskRules, ""), ""},
	} {
		if got := CapabilityOf(c.p, r.catalogue); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestTheRecordCountsOnlyWhatPeopleDecidedAboutTheCurrentConfiguration(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 10)
	r.decided(CapExceptionAdvice, proposal.StatusRejected, "ravi", fp1, 2)
	r.decided(CapExceptionAdvice, proposal.StatusApproved, "autonomy:exception_advice", fp1, 7) // not evidence
	r.decided(CapExceptionAdvice, proposal.StatusStale, "asha", fp1, 3)
	r.decided(CapExceptionAdvice, proposal.StatusExpired, "", fp1, 1)
	r.decided(CapExceptionAdvice, proposal.StatusFailed, "asha", fp1, 1)
	r.decided(CapDisputeReject, proposal.StatusApproved, "asha", fp1, 9) // another capability
	st, err := r.ctl.Record(ctx, CapExceptionAdvice)
	if err != nil {
		t.Fatal(err)
	}
	if st.Approved != 10 || st.Rejected != 2 || st.DecidedByPeople != 12 || st.Failed != 1 || st.Stale != 3 || st.Expired != 1 || st.Fingerprint != fp1 {
		t.Fatalf("%+v", st)
	}
	// After the agent's configuration changes, only the newest configuration's record counts.
	r.advance(time.Hour)
	r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", "fingerprint-two", 4)
	st, _ = r.ctl.Record(ctx, CapExceptionAdvice)
	if st.Fingerprint != "fingerprint-two" || st.Approved != 4 || st.Rejected != 0 || st.OtherFingerprints < 10 {
		t.Fatalf("%+v", st)
	}
	// Proposals older than the window are not read.
	old := newRig(t)
	old.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 5)
	old.advance(31 * 24 * time.Hour)
	if st, _ := old.ctl.Record(ctx, CapExceptionAdvice); st.DecidedByPeople != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestTheGateNamesEveryReasonItIsNotMet(t *testing.T) {
	ctx := context.Background()
	reasons := func(r *rig, cap string) string {
		g, err := r.ctl.Evaluate(ctx, cap)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(g.Reasons, " | ")
	}
	// Nothing at all.
	r := newRig(t)
	if got := reasons(r, CapExceptionAdvice); !strings.Contains(got, "no proposals") {
		t.Fatalf("%s", got)
	}
	// A clean record and a passing evaluation: met.
	r.earned(CapExceptionAdvice)
	if g, _ := r.ctl.Evaluate(ctx, CapExceptionAdvice); !g.Met || g.Eval == nil || g.Stats.DecidedByPeople != 40 {
		t.Fatalf("%+v", g)
	}
	for name, c := range map[string]struct {
		setup func(*rig)
		want  string
	}{
		"too few decisions": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 10)
			r.eval(CapExceptionAdvice, fp1, 10, 10, 3, 3, r.now)
		}, "only 10 proposals were decided by people"},
		"low approval": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 15)
			r.decided(CapExceptionAdvice, proposal.StatusRejected, "ravi", fp1, 10)
			r.eval(CapExceptionAdvice, fp1, 10, 10, 3, 3, r.now)
		}, "approved 60.0%"},
		"approval rate high but record short": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 21)
			r.decided(CapExceptionAdvice, proposal.StatusRejected, "ravi", fp1, 1)
			r.ctl.Gate.MinWilsonLower = 0.97
			r.eval(CapExceptionAdvice, fp1, 10, 10, 3, 3, r.now)
		}, "lower bound of the approval rate"},
		"a failure": {func(r *rig) {
			r.earned(CapExceptionAdvice)
			r.decided(CapExceptionAdvice, proposal.StatusFailed, "asha", fp1, 1)
		}, "failed; 0 are allowed"},
		"no evaluation": {func(r *rig) { r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 30) }, "no evaluation of this capability"},
		"evaluation of another configuration": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 30)
			r.eval(CapExceptionAdvice, "some-other-configuration-000000000", 10, 10, 3, 3, r.now)
		}, "no evaluation of this capability"},
		"old evaluation": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 30)
			r.eval(CapExceptionAdvice, fp1, 10, 10, 3, 3, r.now.Add(-20*24*time.Hour))
		}, "old; at most"},
		"too few cases": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 30)
			r.eval(CapExceptionAdvice, fp1, 3, 3, 1, 1, r.now)
		}, "covers 3 cases"},
		"low pass rate": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 30)
			r.eval(CapExceptionAdvice, fp1, 10, 7, 3, 3, r.now)
		}, "passed 7 of 10"},
		"proposes where it should abstain": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 30)
			r.eval(CapExceptionAdvice, fp1, 10, 9, 3, 2, r.now)
		}, "nothing should be proposed"},
		"no abstention cases at all": {func(r *rig) {
			r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 30)
			r.eval(CapExceptionAdvice, fp1, 10, 10, 0, 0, r.now)
		}, "no case in which the right answer is to propose nothing"},
		"an ineligible capability": {func(r *rig) {}, ""},
	} {
		rr := newRig(t)
		c.setup(rr)
		cap := CapExceptionAdvice
		if name == "an ineligible capability" {
			cap = "dispute_uphold"
			c.want = "can never be autonomous"
		}
		if got := reasons(rr, cap); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q lacks %q", name, got, c.want)
		}
	}
	// A flagged action counts against the capability.
	f := newRig(t)
	f.earned(CapExceptionAdvice)
	f.ctl.Store.AddAction(ctx, Action{ProposalID: "P1", Capability: CapExceptionAdvice, At: f.now, Outcome: "APPROVED"})
	f.ctl.Store.Flag(ctx, "P1", "asha", "wrong")
	if got := reasons(f, CapExceptionAdvice); !strings.Contains(got, "flagged as wrong") {
		t.Fatalf("%s", got)
	}
}

func TestPromotionNeedsTwoDifferentPeopleAndAMetGate(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.ctl.Promote(ctx, CapExceptionAdvice, "asha", ""); !errors.Is(err, ErrGateNotMet) {
		t.Fatalf("%v", err)
	}
	r.earned(CapExceptionAdvice)
	for _, who := range []string{"", "agent:triage-1", "autonomy:controller"} {
		if _, err := r.ctl.Promote(ctx, CapExceptionAdvice, who, ""); !errors.Is(err, ErrNotPerson) {
			t.Errorf("%q: %v", who, err)
		}
	}
	if _, err := r.ctl.Promote(ctx, "dispute_uphold", "asha", ""); !errors.Is(err, ErrIneligible) {
		t.Fatalf("%v", err)
	}
	s, err := r.ctl.Promote(ctx, CapExceptionAdvice, "asha", "")
	if err != nil || s.Level != Review || len(s.Approvals) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := r.ctl.Promote(ctx, CapExceptionAdvice, " ASHA ", ""); !errors.Is(err, ErrAlready) {
		t.Fatalf("%v", err)
	}
	// If the record gets worse between the two approvals, the second is refused.
	r.decided(CapExceptionAdvice, proposal.StatusFailed, "asha", fp1, 1)
	if _, err := r.ctl.Promote(ctx, CapExceptionAdvice, "ravi", ""); !errors.Is(err, ErrGateNotMet) {
		t.Fatalf("%v", err)
	}
	r2 := newRig(t)
	r2.earned(CapExceptionAdvice)
	r2.ctl.Promote(ctx, CapExceptionAdvice, "asha", "")
	s, err = r2.ctl.Promote(ctx, CapExceptionAdvice, "ravi", "narrow and safe")
	if err != nil || s.Level != Autonomous || s.Fingerprint != fp1 || len(s.Approvals) != 2 {
		t.Fatalf("%+v %v", s, err)
	}
	evs, _ := r2.ctl.Store.Events(ctx, CapExceptionAdvice, 10)
	if len(evs) != 2 || evs[0].Kind != "PROMOTED" || !strings.Contains(evs[0].Detail, "asha and ravi") || !strings.Contains(evs[0].Detail, fp1) {
		t.Fatalf("%+v", evs)
	}
	// Anyone can take it back, one person is enough, and an agent cannot.
	if _, err := r2.ctl.Demote(ctx, CapExceptionAdvice, "agent:triage-1", "x"); !errors.Is(err, ErrNotPerson) {
		t.Fatalf("%v", err)
	}
	if s, err := r2.ctl.Demote(ctx, CapExceptionAdvice, "meera", "I do not trust it"); err != nil || s.Level != Review {
		t.Fatalf("%+v %v", s, err)
	}
}

// pending makes a real pending proposal of the given kind.
func (r *rig) pendingAdvice(advice proposal.Advice, fp string) proposal.Proposal {
	id := fmt.Sprintf("t%d", r.pstoreCount())
	x := reconciliation.Exception{ID: id + "/STUCK", TxnID: id, Kind: reconciliation.KindStuck, OpenedAt: t0, Action: reconciliation.ActionResume}
	r.exc.Upsert(context.Background(), x)
	p, _, err := r.props.Propose(context.Background(), proposal.Request{Agent: "triage-1", Kind: proposal.SubjectException, SubjectID: x.ID,
		Action: proposal.ActionAdvise, Advice: advice, Rationale: "r", Fingerprint: fp})
	if err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *rig) promoted(cap string) {
	r.earned(cap)
	if _, err := r.ctl.Promote(context.Background(), cap, "asha", ""); err != nil {
		r.t.Fatal(err)
	}
	if s, err := r.ctl.Promote(context.Background(), cap, "ravi", ""); err != nil || s.Level != Autonomous {
		r.t.Fatalf("%+v %v", s, err)
	}
}

func TestAPromotedCapabilityApprovesItsOwnClassWithinTheCaps(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.promoted(CapExceptionAdvice)
	other := r.pendingAdvice(proposal.AdviceWait, "different-configuration-0000000000") // an older proposal from another configuration
	r.advance(time.Second)
	wait := r.pendingAdvice(proposal.AdviceWait, fp1)
	escalate := r.pendingAdvice(proposal.AdviceEscalate, fp1)
	// Too new: left for a person.
	res, err := r.ctl.Pass(ctx)
	if err != nil || len(res.Approved) != 0 || !strings.Contains(res.Skipped[wait.ID], "not waited long enough") {
		t.Fatalf("%+v %v", res, err)
	}
	r.advance(2 * time.Minute)
	res, err = r.ctl.Pass(ctx)
	if err != nil || len(res.Approved) != 1 || res.Approved[0] != wait.ID {
		t.Fatalf("%+v %v", res, err)
	}
	if !strings.Contains(res.Skipped[escalate.ID], "ESCALATE") || !strings.Contains(res.Skipped[other.ID], "different agent configuration") {
		t.Fatalf("%+v", res.Skipped)
	}
	got, _ := r.props.Get(ctx, wait.ID)
	if got.Status != proposal.StatusApproved || got.DecidedBy != "autonomy:exception_advice" {
		t.Fatalf("%+v", got)
	}
	for _, id := range []string{escalate.ID, other.ID} {
		if p, _ := r.props.Get(ctx, id); p.Status != proposal.StatusPending {
			t.Fatalf("%s was approved", id)
		}
	}
	acts, _ := r.ctl.Store.Actions(ctx, CapExceptionAdvice, t0)
	if len(acts) != 1 || acts[0].Outcome != "APPROVED" || acts[0].ProposalID != wait.ID {
		t.Fatalf("%+v", acts)
	}
	// The hourly cap (5) stops it, and it says so.
	for i := 0; i < 8; i++ {
		r.pendingAdvice(proposal.AdviceWait, fp1)
	}
	r.advance(2 * time.Minute)
	res, _ = r.ctl.Pass(ctx)
	if len(res.Approved) != 4 { // one already done this hour
		t.Fatalf("%d approved: %+v", len(res.Approved), res)
	}
	capped := 0
	for _, why := range res.Skipped {
		if strings.Contains(why, "hourly or daily limit") {
			capped++
		}
	}
	if capped == 0 {
		t.Fatalf("%+v", res.Skipped)
	}
	// A new hour allows more, until the daily cap (12).
	r.advance(61 * time.Minute)
	res, _ = r.ctl.Pass(ctx)
	if len(res.Approved) != 4 {
		t.Fatalf("%d approved in the next hour", len(res.Approved))
	}
	r.advance(61 * time.Minute)
	res, _ = r.ctl.Pass(ctx)
	if len(res.Approved) > 3 { // 5 + 4 + ... capped by 12 a day
		t.Fatalf("%d", len(res.Approved))
	}
}

func TestHaltAndABoundedPass(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.promoted(CapExceptionAdvice)
	for i := 0; i < 4; i++ {
		r.pendingAdvice(proposal.AdviceWait, fp1)
	}
	r.advance(2 * time.Minute)
	r.halted = true
	if res, _ := r.ctl.Pass(ctx); !res.Halted || len(res.Approved) != 0 {
		t.Fatalf("%+v", res)
	}
	r.halted = false
	r.ctl.Caps.MaxPerPass = 2
	if res, _ := r.ctl.Pass(ctx); len(res.Approved) != 2 {
		t.Fatalf("%+v", res)
	}
}

func TestACapabilityLosesAutonomyWhenTheGateFailsTheConfigurationChangesOrSomethingFails(t *testing.T) {
	ctx := context.Background()
	// The record gets worse.
	r := newRig(t)
	r.promoted(CapExceptionAdvice)
	r.decided(CapExceptionAdvice, proposal.StatusFailed, "asha", fp1, 1)
	r.pendingAdvice(proposal.AdviceWait, fp1)
	r.advance(2 * time.Minute)
	res, _ := r.ctl.Pass(ctx)
	if len(res.Approved) != 0 || !strings.Contains(res.Demoted[CapExceptionAdvice], "gate is no longer met") {
		t.Fatalf("%+v", res)
	}
	if s, _ := r.ctl.Store.State(ctx, CapExceptionAdvice); s.Level != Review {
		t.Fatal("still autonomous")
	}
	// The agent's configuration changes: new proposals carry a new fingerprint, so
	// the evaluation no longer applies.
	r2 := newRig(t)
	r2.promoted(CapExceptionAdvice)
	r2.advance(time.Hour)
	r2.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", "fingerprint-two", 1)
	res, _ = r2.ctl.Pass(ctx)
	if !strings.Contains(res.Demoted[CapExceptionAdvice], "configuration changed") {
		t.Fatalf("%+v", res)
	}
	// An evaluation going stale also takes it away.
	r3 := newRig(t)
	r3.promoted(CapExceptionAdvice)
	r3.advance(11 * 24 * time.Hour)
	r3.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp1, 1)
	if res, _ = r3.ctl.Pass(ctx); !strings.Contains(res.Demoted[CapExceptionAdvice], "old; at most") {
		t.Fatalf("%+v", res)
	}
	// Events say why.
	evs, _ := r.ctl.Store.Events(ctx, CapExceptionAdvice, 5)
	if evs[0].Kind != "DEMOTED" || evs[0].By != "autonomy:controller" {
		t.Fatalf("%+v", evs)
	}
}

func TestAFlaggedActionDemotesImmediatelyAndCountsAgainstTheGate(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.promoted(CapExceptionAdvice)
	p := r.pendingAdvice(proposal.AdviceWait, fp1)
	r.advance(2 * time.Minute)
	if res, _ := r.ctl.Pass(ctx); len(res.Approved) != 1 {
		t.Fatalf("%+v", res)
	}
	if _, err := r.ctl.Flag(ctx, p.ID, "agent:x", "wrong"); !errors.Is(err, ErrNotPerson) {
		t.Fatalf("%v", err)
	}
	if _, err := r.ctl.Flag(ctx, "P-none", "asha", "wrong"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	a, err := r.ctl.Flag(ctx, p.ID, "asha", "this should have gone to the bank")
	if err != nil || !a.Flagged || a.FlaggedBy != "asha" {
		t.Fatalf("%+v %v", a, err)
	}
	if s, _ := r.ctl.Store.State(ctx, CapExceptionAdvice); s.Level != Review {
		t.Fatal("not demoted")
	}
	if g, _ := r.ctl.Evaluate(ctx, CapExceptionAdvice); g.Met || !strings.Contains(strings.Join(g.Reasons, "|"), "flagged") {
		t.Fatalf("%+v", g)
	}
	// And it cannot be promoted again while the flag is in the window.
	if _, err := r.ctl.Promote(ctx, CapExceptionAdvice, "asha", ""); !errors.Is(err, ErrGateNotMet) {
		t.Fatalf("%v", err)
	}
}

func TestAutonomousRejectionOfADisputeStaysInsideItsClass(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.promoted(CapDisputeReject)
	mk := func(txn string, amt int64, reason dispute.Reason, recommend bool) proposal.Proposal {
		b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: txn, Seq: 9, To: openupiv1.TxnState_TXN_STATE_SUCCESS, At: timestamppb.New(t0), RemitterBank: "A", BeneficiaryBank: "B",
			Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"}})
		r.proj.Handle(ctx, eventbus.Message{Value: b})
		d, err := r.disputes.Raise(ctx, dispute.RaiseRequest{TxnID: txn, Reason: reason, RaisedBy: "psp-alpha"})
		if err != nil {
			t.Fatal(err)
		}
		if !recommend { // a missing credit makes triage uphold, so a rejection disagrees with the rules
			r.exc.Upsert(ctx, reconciliation.Exception{ID: txn + "/MISSING_CREDIT", TxnID: txn, Kind: reconciliation.KindMissingCredit, OpenedAt: t0})
		}
		if d, err = r.disputes.Triage(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		p, _, err := r.props.Propose(ctx, proposal.Request{Agent: "triage-1", Kind: proposal.SubjectDispute, SubjectID: d.ID, Action: proposal.ActionDecideReject, Rationale: "r", Fingerprint: fp1})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	small := mk("ta", 50_000, dispute.ReasonDebitedNotCredited, true)
	big := mk("tb", 500_000, dispute.ReasonDebitedNotCredited, true)
	fraud := mk("tc", 1_000, dispute.ReasonUnauthorised, true)
	disagree := mk("td", 1_000, dispute.ReasonDebitedNotCredited, false)
	r.advance(2 * time.Minute)
	res, err := r.ctl.Pass(ctx)
	if err != nil || len(res.Approved) != 1 || res.Approved[0] != small.ID {
		t.Fatalf("%+v %v", res, err)
	}
	if !strings.Contains(res.Skipped[big.ID], "above the 100000") || !strings.Contains(res.Skipped[fraud.ID], "unauthorised") || !strings.Contains(res.Skipped[disagree.ID], "does not agree") {
		t.Fatalf("%+v", res.Skipped)
	}
	d, _ := r.disputes.Get(ctx, small.SubjectID)
	if d.Status != dispute.StatusRejected || d.History[len(d.History)-1].By != "autonomy:dispute_reject" {
		t.Fatalf("%+v", d)
	}
}

func TestAnAutonomousRunbookRunsOnceAndAFailureDemotesAtOnce(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.promoted("runbook:RB-DEEMED")
	open := func(id string) {
		r.incs.Open(ctx, incident.Incident{ID: id, Kind: incident.KindDeemedBacklog, Subject: id, Severity: incident.SevMajor, Summary: "x", Status: incident.StatusOpen, OpenedAt: r.now})
	}
	for _, id := range []string{"INC-1", "INC-2", "INC-3"} {
		open(id)
		if _, _, err := r.props.Propose(ctx, proposal.Request{Agent: "sre-1", Kind: proposal.SubjectIncident, SubjectID: id, Action: proposal.ActionRunRunbook, Runbook: "RB-DEEMED", Rationale: "r", Fingerprint: fp1}); err != nil {
			t.Fatal(err)
		}
	}
	// A manual runbook is never touched.
	open("INC-9")
	manual, _, _ := r.props.Propose(ctx, proposal.Request{Agent: "sre-1", Kind: proposal.SubjectIncident, SubjectID: "INC-9", Action: proposal.ActionRunRunbook, Runbook: "RB-MANUAL", Rationale: "r", Fingerprint: fp1})
	r.advance(2 * time.Minute)
	r.run.fail = true // the first run fails
	res, err := r.ctl.Pass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Approved) != 0 || !strings.Contains(res.Demoted["runbook:RB-DEEMED"], "failed") || len(r.run.runs) != 1 {
		t.Fatalf("%+v runs %v", res, r.run.runs)
	}
	if s, _ := r.ctl.Store.State(ctx, "runbook:RB-DEEMED"); s.Level != Review {
		t.Fatal("not demoted after a failure")
	}
	if p, _ := r.props.Get(ctx, manual.ID); p.Status != proposal.StatusPending {
		t.Fatalf("%+v", p)
	}
	// Once demoted, nothing more is run autonomously; the others wait for people.
	r.advance(time.Minute)
	if res, _ := r.ctl.Pass(ctx); len(res.Approved) != 0 || len(r.run.runs) != 1 {
		t.Fatalf("%+v %v", res, r.run.runs)
	}
}

func TestARunbookThatAlreadyRanForAnIncidentIsLeftToAPerson(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.promoted("runbook:RB-DEEMED")
	r.incs.Open(ctx, incident.Incident{ID: "INC-1", Kind: incident.KindDeemedBacklog, Severity: incident.SevMajor, Summary: "x", Status: incident.StatusOpen, OpenedAt: r.now,
		Timeline: []incident.Entry{{At: r.now, By: "runbook", What: "starting RB-DEEMED, approved by autonomy:runbook:RB-DEEMED"}}})
	p, _, _ := r.props.Propose(ctx, proposal.Request{Agent: "sre-1", Kind: proposal.SubjectIncident, SubjectID: "INC-1", Action: proposal.ActionRunRunbook, Runbook: "RB-DEEMED", Rationale: "r", Fingerprint: fp1})
	r.advance(2 * time.Minute)
	res, _ := r.ctl.Pass(ctx)
	if len(res.Approved) != 0 || !strings.Contains(res.Skipped[p.ID], "already ran") {
		t.Fatalf("%+v", res)
	}
}

func TestEvalReportsAreRegisteredByPeopleAndMustSayWhatTheyMeasured(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	good := EvalReport{Fingerprint: fp1, ByCapability: map[string]EvalSummary{CapExceptionAdvice: {Cases: 4, Passed: 4}}}
	for _, who := range []string{"", "agent:x", "autonomy:controller"} {
		if _, err := r.ctl.RegisterEval(ctx, good, who); !errors.Is(err, ErrNotPerson) {
			t.Errorf("%q: %v", who, err)
		}
	}
	for _, bad := range []EvalReport{{ByCapability: good.ByCapability}, {Fingerprint: fp1}} {
		if _, err := r.ctl.RegisterEval(ctx, bad, "asha"); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	// A report claiming a time in the future is stamped now.
	future := good
	future.At = r.now.Add(48 * time.Hour)
	got, err := r.ctl.RegisterEval(ctx, future, "asha")
	if err != nil || !got.At.Equal(r.now) || got.RegisteredBy != "asha" || got.ID == 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

// Two people must vouch for the same configuration: if it changes between the
// approvals, the first is void and the second starts over.
func TestAnApprovalDoesNotCarryOverToAnotherConfiguration(t *testing.T) {
	const fp2 = "fingerprint-two-0000000000000000"
	r := newRig(t)
	ctx := context.Background()
	r.earned(CapExceptionAdvice)
	if s, err := r.ctl.Promote(ctx, CapExceptionAdvice, "asha", ""); err != nil || len(s.Approvals) != 1 || s.Fingerprint != fp1 {
		t.Fatalf("%+v %v", s, err)
	}
	// The agent is reconfigured and earns the gate again, under a new fingerprint.
	r.now = r.now.Add(time.Hour)
	r.decided(CapExceptionAdvice, proposal.StatusApproved, "asha", fp2, 38)
	r.decided(CapExceptionAdvice, proposal.StatusRejected, "ravi", fp2, 2)
	r.eval(CapExceptionAdvice, fp2, 10, 10, 3, 3, r.now)
	s, err := r.ctl.Promote(ctx, CapExceptionAdvice, "ravi", "")
	if err != nil || s.Level != Review || len(s.Approvals) != 1 || s.Approvals[0] != "ravi" || s.Fingerprint != fp2 {
		t.Fatalf("the first approval carried over: %+v %v", s, err)
	}
	s, err = r.ctl.Promote(ctx, CapExceptionAdvice, "asha", "")
	if err != nil || s.Level != Autonomous || s.Fingerprint != fp2 {
		t.Fatalf("%+v %v", s, err)
	}
}

// The person who registered the evaluation a promotion rests on cannot be one
// of the two who promote: the evidence and the decision need different people.
func TestWhoeverRegisteredTheEvaluationCannotPromote(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.earned(CapExceptionAdvice) // the evaluation is registered by "eli"
	if _, err := r.ctl.Promote(ctx, CapExceptionAdvice, "eli", ""); !errors.Is(err, ErrRegistrant) {
		t.Fatalf("the registrant promoting: %v", err)
	}
	if _, err := r.ctl.Promote(ctx, CapExceptionAdvice, "ELI", ""); !errors.Is(err, ErrRegistrant) {
		t.Fatalf("the check must fold case, as the other identity checks do: %v", err)
	}
	if s, _ := r.ctl.Store.State(ctx, CapExceptionAdvice); len(s.Approvals) != 0 {
		t.Fatalf("a refused approval must not be recorded: %v", s.Approvals)
	}
	if _, err := r.ctl.Promote(ctx, CapExceptionAdvice, "ravi", ""); err != nil {
		t.Fatal(err)
	}
	if s, err := r.ctl.Promote(ctx, CapExceptionAdvice, "asha", ""); err != nil || s.Level != Autonomous {
		t.Fatalf("two other people must be able to promote: %+v %v", s, err)
	}
}

// With a key set, a report counts only if the runner signed exactly these numbers.
func TestAReportMustBeSignedByTheRunnerWhenAKeyIsSet(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	key := []byte("runner-key")
	r.ctl.EvalKey = key
	rep := EvalReport{Fingerprint: fp1, Model: "m", At: r.now.Add(-time.Hour), ByCapability: map[string]EvalSummary{
		CapExceptionAdvice: {Cases: 40, Passed: 40, Abstentions: 8, AbstentionsPassed: 8}}}

	if _, err := r.ctl.RegisterEval(ctx, rep, "eli"); !errors.Is(err, ErrUnattested) {
		t.Fatalf("unsigned: %v", err)
	}
	rep.Signature = SignEval([]byte("another key"), rep)
	if _, err := r.ctl.RegisterEval(ctx, rep, "eli"); !errors.Is(err, ErrUnattested) {
		t.Fatalf("signed with the wrong key: %v", err)
	}
	rep.Signature = "zz"
	if _, err := r.ctl.RegisterEval(ctx, rep, "eli"); !errors.Is(err, ErrUnattested) {
		t.Fatalf("not even hex: %v", err)
	}

	rep.Signature = SignEval(key, rep)
	for name, edit := range map[string]func(*EvalReport){
		"better counts": func(x *EvalReport) {
			x.ByCapability = map[string]EvalSummary{CapExceptionAdvice: {Cases: 40, Passed: 40, Abstentions: 9, AbstentionsPassed: 9}}
		},
		"another capability": func(x *EvalReport) {
			x.ByCapability = map[string]EvalSummary{CapDisputeReject: x.ByCapability[CapExceptionAdvice]}
		},
		"another configuration": func(x *EvalReport) { x.Fingerprint = "fingerprint-two-0000000000000000" },
		"another time":          func(x *EvalReport) { x.At = x.At.Add(time.Second) },
		"another model":         func(x *EvalReport) { x.Model = "m2" },
	} {
		forged := rep
		edit(&forged)
		if _, err := r.ctl.RegisterEval(ctx, forged, "eli"); !errors.Is(err, ErrUnattested) {
			t.Errorf("%s: a report changed after signing was accepted: %v", name, err)
		}
	}
	if got, err := r.ctl.RegisterEval(ctx, rep, "eli"); err != nil || got.RegisteredBy != "eli" {
		t.Fatalf("the signed report: %+v %v", got, err)
	}
}

// The runner's own code (agent/eval) and the back office must agree on the bytes.
func TestTheRunnersSignatureIsTheOneTheBackOfficeChecks(t *testing.T) {
	r := newRig(t)
	key := []byte("runner-key")
	r.ctl.EvalKey = key
	at := r.now.Add(-time.Hour)
	reg := eval.Registerable{Fingerprint: fp1, Model: "m", At: at, ByCapability: map[string]eval.RegisterScores{
		CapExceptionAdvice: {Cases: 40, Passed: 39, Abstentions: 8, AbstentionsPassed: 8}, CapDisputeReject: {Cases: 31, Passed: 31, Abstentions: 5, AbstentionsPassed: 5}}}
	reg.Sign(key)
	rep := EvalReport{Fingerprint: reg.Fingerprint, Model: reg.Model, At: reg.At, Signature: reg.Signature, ByCapability: map[string]EvalSummary{}}
	for k, v := range reg.ByCapability {
		rep.ByCapability[k] = EvalSummary{Cases: v.Cases, Passed: v.Passed, Abstentions: v.Abstentions, AbstentionsPassed: v.AbstentionsPassed}
	}
	if _, err := r.ctl.RegisterEval(context.Background(), rep, "eli"); err != nil {
		t.Fatalf("a report signed by the runner's code was refused: %v", err)
	}
}
