package proposal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
)

func TestOnlyANarrowClassOfProposalCanBeApprovedWithoutAPerson(t *testing.T) {
	ctx := context.Background()
	// Advice on an exception: allowed.
	e := newEnv()
	x := e.exception("t9", reconciliation.KindStuck)
	adv, _, _ := e.svc.Propose(ctx, Request{Agent: "triage-1", Kind: SubjectException, SubjectID: x.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "retries itself"})
	got, err := e.svc.ApproveAutonomous(ctx, adv.ID, "autonomy:exception_advice", "")
	if err != nil || got.Status != StatusApproved || got.DecidedBy != "autonomy:exception_advice" || len(got.Approvals) != 1 || got.Approvals[0] != "autonomy:exception_advice" {
		t.Fatalf("%+v %v", got, err)
	}
	// Rejecting a dispute (no money moves): allowed, and the dispute's history says it was automatic.
	e2 := newEnv()
	d := e2.triagedUphold(t, "t1")
	rej := e2.propose(t, d, ActionDecideReject)
	if got, err := e2.svc.ApproveAutonomous(ctx, rej.ID, "autonomy:dispute_reject", ""); err != nil || got.Status != StatusApproved {
		t.Fatalf("%+v %v", got, err)
	}
	after, _ := e2.disputes.Get(ctx, d.ID)
	last := after.History[len(after.History)-1]
	if after.Status != dispute.StatusRejected || last.By != "autonomy:dispute_reject" || !strings.Contains(last.What, "approved automatically") {
		t.Fatalf("%+v", after.History)
	}
	// Upholding a dispute moves money: never without a person.
	e3 := newEnv()
	d3 := e3.triagedUphold(t, "t3")
	up := e3.propose(t, d3, ActionDecideUphold)
	if _, err := e3.svc.ApproveAutonomous(ctx, up.ID, "autonomy:dispute_reject", ""); !errors.Is(err, ErrNotAutonomous) {
		t.Fatalf("%v", err)
	}
	if st, _ := e3.disputes.Get(ctx, d3.ID); st.Status != dispute.StatusInvestigating {
		t.Fatal("the dispute changed")
	}
	// A risk change and a runbook that needs two people: never.
	r, fr := riskEnv(t)
	_ = fr
	rp, _, _ := proposeRisk(r, rules4)
	if _, err := r.svc.ApproveAutonomous(ctx, rp.ID, "autonomy:risk", ""); !errors.Is(err, ErrNotAutonomous) {
		t.Fatalf("a risk change: %v", err)
	}
	rb := newRB(t)
	two, _ := rb.propose(t, "RB-RESTART")
	if _, err := rb.svc.ApproveAutonomous(ctx, two.ID, "autonomy:runbook", ""); !errors.Is(err, ErrNotAutonomous) || len(rb.run.runs) != 0 {
		t.Fatalf("a two-person runbook: %v", err)
	}
	// A one-person runbook: allowed.
	one, err := rb.proposeOn(t, "INC-D", "RB-DEEMED")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rb.svc.ApproveAutonomous(ctx, one.ID, "autonomy:runbook:RB-DEEMED", ""); err != nil || got.Status != StatusApproved || len(rb.run.runs) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	// If the catalogue is tightened after the proposal, an autonomous approval is refused.
	rb2 := newRB(t)
	pend, _ := rb2.proposeOn(t, "INC-D", "RB-DEEMED")
	tight := rb2.cat["RB-DEEMED"]
	tight.Approvals = 2
	rb2.cat["RB-DEEMED"] = tight
	if _, err := rb2.svc.ApproveAutonomous(ctx, pend.ID, "autonomy:runbook:RB-DEEMED", ""); !errors.Is(err, ErrNotAutonomous) || len(rb2.run.runs) != 0 {
		t.Fatalf("%v", err)
	}
	_ = incident.KindDeemedBacklog
}

func TestAnAutonomousApprovalMustNameItsCapabilityAndPeopleCannotUseThePrefix(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	x := e.exception("t9", reconciliation.KindStuck)
	adv, _, _ := e.svc.Propose(ctx, Request{Agent: "triage-1", Kind: SubjectException, SubjectID: x.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "x"})
	for _, who := range []string{"", "asha", "autonomy:", "agent:triage-1", "Autonomy:x"} {
		if _, err := e.svc.ApproveAutonomous(ctx, adv.ID, who, ""); err == nil {
			t.Errorf("%q approved autonomously", who)
		}
	}
	// The ordinary approval path refuses the autonomy name: a person cannot be "autonomy:x".
	if _, err := e.svc.Approve(ctx, adv.ID, "autonomy:exception_advice", ""); err == nil {
		t.Fatal("a person approved under an autonomy name")
	}
	if got, _ := e.svc.Get(ctx, adv.ID); got.Status != StatusPending {
		t.Fatalf("%+v", got)
	}
}

func TestAnAutonomousApprovalStillChecksThatNothingChanged(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	x := e.exception("t9", reconciliation.KindStuck)
	adv, _, _ := e.svc.Propose(ctx, Request{Agent: "triage-1", Kind: SubjectException, SubjectID: x.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "x"})
	e.exc.Resolve(ctx, x.ID, "done", t0)
	if got, err := e.svc.ApproveAutonomous(ctx, adv.ID, "autonomy:exception_advice", ""); !errors.Is(err, ErrStale) || got.Status != StatusStale {
		t.Fatalf("%+v %v", got, err)
	}
}
