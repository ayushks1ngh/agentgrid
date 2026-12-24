package proposal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/core/runbook"
)

type fakeCatalogue map[string]runbook.Runbook

func (c fakeCatalogue) Get(id string) (runbook.Runbook, bool) { r, ok := c[id]; return r, ok }

type fakeRunner struct {
	mu    sync.Mutex
	runs  []string
	who   [][]string
	ok    bool
	err   error
	block chan struct{}
}

func (f *fakeRunner) RunRunbook(_ context.Context, inc string, rb runbook.Runbook, approvers []string) (string, bool, error) {
	f.mu.Lock()
	f.runs = append(f.runs, inc+"/"+rb.ID)
	f.who = append(f.who, append([]string(nil), approvers...))
	f.mu.Unlock()
	return "ran " + rb.ID, f.ok, f.err
}

type rbEnv struct {
	*env
	incs *incident.Memory
	cat  fakeCatalogue
	run  *fakeRunner
	inc  incident.Incident
}

func newRB(t *testing.T) *rbEnv {
	t.Helper()
	e := newEnv()
	r := &rbEnv{env: e, incs: incident.NewMemory(), run: &fakeRunner{ok: true}, cat: fakeCatalogue{
		"RB-DEEMED":  {ID: "RB-DEEMED", Title: "d", AppliesTo: []string{"DEEMED_BACKLOG"}, Approvals: 1, Steps: []runbook.Step{{Op: "reconcile"}}},
		"RB-RESTART": {ID: "RB-RESTART", Title: "r", AppliesTo: []string{"SERVICE_DOWN"}, Approvals: 2, Steps: []runbook.Step{{Op: "reconcile"}}},
		"RB-FOR-A":   {ID: "RB-FOR-A", Title: "a", AppliesTo: []string{"SERVICE_DOWN"}, Subjects: []string{"bank-a"}, Approvals: 2, Steps: []runbook.Step{{Op: "reconcile"}}},
		"RB-OTHER":   {ID: "RB-OTHER", Title: "o", AppliesTo: []string{"SERVICE_DOWN"}, Approvals: 1, Steps: []runbook.Step{{Op: "reconcile"}}},
	}}
	e.svc.WithRunbooks(incident.NewService(r.incs, func() time.Time { return t0 }), r.cat, r.run)
	inc, _, err := r.incs.Open(context.Background(), incident.Incident{ID: "INC-1", Kind: incident.KindServiceDown, Subject: "bank-b",
		Severity: incident.SevMajor, Summary: "bank-b is down", Status: incident.StatusOpen, OpenedAt: t0})
	if err != nil {
		t.Fatal(err)
	}
	r.inc = inc
	if _, _, err := r.incs.Open(context.Background(), incident.Incident{ID: "INC-D", Kind: incident.KindDeemedBacklog, Summary: "7 stuck",
		Severity: incident.SevMajor, Status: incident.StatusOpen, OpenedAt: t0}); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rbEnv) proposeOn(t *testing.T, inc, rb string) (Proposal, error) {
	t.Helper()
	p, _, err := r.svc.Propose(context.Background(), Request{Agent: "sre-1", Kind: SubjectIncident, SubjectID: inc, Action: ActionRunRunbook, Runbook: rb, Rationale: "because"})
	return p, err
}

func (r *rbEnv) propose(t *testing.T, rb string) (Proposal, error) {
	t.Helper()
	p, _, err := r.svc.Propose(context.Background(), Request{Agent: "sre-1", Kind: SubjectIncident, SubjectID: "INC-1", Action: ActionRunRunbook, Runbook: rb, Rationale: "bank-b stopped answering"})
	return p, err
}

func TestAnAgentCanProposeOnlyARunbookThatFitsAnOpenIncident(t *testing.T) {
	r := newRB(t)
	p, err := r.propose(t, "RB-RESTART")
	if err != nil || p.Status != StatusPending || p.Required != 2 || p.Runbook != "RB-RESTART" || p.Kind != SubjectIncident {
		t.Fatalf("%+v %v", p, err)
	}
	if again, err := r.propose(t, "RB-RESTART"); err != nil || again.ID != p.ID {
		t.Fatalf("the same suggestion should return the waiting one: %+v %v", again, err)
	}
	if _, err := r.propose(t, "RB-OTHER"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a different runbook for the same incident: %v", err)
	}
	r2 := newRB(t)
	for name, req := range map[string]Request{
		"unknown runbook":  {Agent: "a", Kind: SubjectIncident, SubjectID: "INC-1", Action: ActionRunRunbook, Runbook: "RB-NOPE", Rationale: "x"},
		"wrong kind":       {Agent: "a", Kind: SubjectIncident, SubjectID: "INC-1", Action: ActionRunRunbook, Runbook: "RB-DEEMED", Rationale: "x"},
		"no runbook":       {Agent: "a", Kind: SubjectIncident, SubjectID: "INC-1", Action: ActionRunRunbook, Rationale: "x"},
		"unknown incident": {Agent: "a", Kind: SubjectIncident, SubjectID: "INC-9", Action: ActionRunRunbook, Runbook: "RB-RESTART", Rationale: "x"},
		"another subject":  {Agent: "a", Kind: SubjectIncident, SubjectID: "INC-1", Action: ActionRunRunbook, Runbook: "RB-FOR-A", Rationale: "x"},
		"not an incident":  {Agent: "a", Kind: SubjectDispute, SubjectID: "INC-1", Action: ActionRunRunbook, Runbook: "RB-RESTART", Rationale: "x"},
	} {
		if _, _, err := r2.svc.Propose(context.Background(), req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A resolved incident takes no proposals.
	i := r2.inc
	i.Status = incident.StatusResolved
	r2.incs.Save(context.Background(), i)
	if _, err := r2.propose(t, "RB-RESTART"); !errors.Is(err, ErrSubjectGone) {
		t.Fatalf("%v", err)
	}
}

func TestARunbookNeedingTwoPeopleRunsOnlyAfterTwoDifferentPeopleApprove(t *testing.T) {
	r := newRB(t)
	ctx := context.Background()
	p, _ := r.propose(t, "RB-RESTART")

	first, err := r.svc.Approve(ctx, p.ID, "asha", "looks right")
	if err != nil || first.Status != StatusPending || len(first.Approvals) != 1 || len(r.run.runs) != 0 {
		t.Fatalf("%+v %v %v", first, err, r.run.runs)
	}
	if _, err := r.svc.Approve(ctx, p.ID, " ASHA ", ""); !errors.Is(err, ErrAlready) {
		t.Fatalf("the same person twice: %v", err)
	}
	if len(r.run.runs) != 0 {
		t.Fatal("ran on one person's approval")
	}
	done, err := r.svc.Approve(ctx, p.ID, "ravi", "")
	if err != nil || done.Status != StatusApproved || !strings.Contains(done.Result, "ran RB-RESTART") {
		t.Fatalf("%+v %v", done, err)
	}
	if len(r.run.runs) != 1 || r.run.runs[0] != "INC-1/RB-RESTART" || strings.Join(r.run.who[0], ",") != "asha,ravi" {
		t.Fatalf("%v %v", r.run.runs, r.run.who)
	}
	if _, err := r.svc.Approve(ctx, p.ID, "bo", ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("approving after it ran: %v", err)
	}
	if len(r.run.runs) != 1 {
		t.Fatal("ran twice")
	}
}

func TestOneRefusalAfterAnApprovalStopsIt(t *testing.T) {
	r := newRB(t)
	ctx := context.Background()
	p, _ := r.propose(t, "RB-RESTART")
	r.svc.Approve(ctx, p.ID, "asha", "")
	if got, err := r.svc.Reject(ctx, p.ID, "ravi", "not now"); err != nil || got.Status != StatusRejected {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := r.svc.Approve(ctx, p.ID, "bo", ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("%v", err)
	}
	if len(r.run.runs) != 0 {
		t.Fatal("it ran")
	}
}

func TestAFailedRunIsRecordedAsFailedAndReported(t *testing.T) {
	r := newRB(t)
	ctx := context.Background()
	r.run.ok = false
	p, _ := r.proposeOn(t, "INC-D", "RB-DEEMED")
	got, err := r.svc.Approve(ctx, p.ID, "asha", "")
	if !errors.Is(err, ErrRunFailed) || got.Status != StatusFailed || !strings.Contains(got.Result, "ran RB-DEEMED") {
		t.Fatalf("%+v %v", got, err)
	}
	// A hard error from the runner is a failure too, with its reason.
	r2 := newRB(t)
	r2.run.err = errors.New("no cluster")
	p2, _ := r2.proposeOn(t, "INC-D", "RB-DEEMED")
	if got, err := r2.svc.Approve(ctx, p2.ID, "asha", ""); !errors.Is(err, ErrRunFailed) || !strings.Contains(err.Error(), "no cluster") || got.Status != StatusFailed {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestARunbookIsNotRunForAnIncidentThatChangedOrWhenTheCatalogueMovedOn(t *testing.T) {
	r := newRB(t)
	ctx := context.Background()
	p, _ := r.propose(t, "RB-RESTART")
	i, _ := r.incs.Get(ctx, "INC-1")
	i.Status = incident.StatusResolved
	r.incs.Save(ctx, i)
	if got, err := r.svc.Approve(ctx, p.ID, "asha", ""); !errors.Is(err, ErrStale) || got.Status != StatusStale || len(r.run.runs) != 0 {
		t.Fatalf("%+v %v", got, err)
	}

	// The runbook is edited to need two people after a one-person proposal was made.
	r2 := newRB(t)
	pd, _ := r2.proposeOn(t, "INC-D", "RB-DEEMED")
	if pd.Required != 1 {
		t.Fatal("setup")
	}
	tight := r2.cat["RB-DEEMED"]
	tight.Approvals = 2
	r2.cat["RB-DEEMED"] = tight
	if got, err := r2.svc.Approve(ctx, pd.ID, "asha", ""); err != nil || got.Status != StatusPending || len(r2.run.runs) != 0 {
		t.Fatalf("a tightened catalogue must apply to old proposals: %+v %v", got, err)
	}
	// A runbook removed from the catalogue cannot be run.
	delete(r2.cat, "RB-DEEMED")
	if got, err := r2.svc.Approve(ctx, pd.ID, "ravi", ""); !errors.Is(err, ErrRunFailed) || got.Status != StatusFailed || len(r2.run.runs) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestManyPeopleApprovingAtOnceRunItOnceWithExactlyTwoApprovers(t *testing.T) {
	for round := 0; round < 20; round++ {
		r := newRB(t)
		p, _ := r.propose(t, "RB-RESTART")
		var wg sync.WaitGroup
		results := make(chan error, 10)
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, err := r.svc.Approve(context.Background(), p.ID, fmt.Sprintf("person-%d", i), "")
				results <- err
			}(i)
		}
		wg.Wait()
		close(results)
		for err := range results {
			if err != nil && !errors.Is(err, ErrNotPending) {
				t.Fatalf("round %d: %v", round, err)
			}
		}
		got, _ := r.svc.Get(context.Background(), p.ID)
		if len(r.run.runs) != 1 || got.Status != StatusApproved || len(got.Approvals) != 2 || got.Approvals[0] == got.Approvals[1] {
			t.Fatalf("round %d: runs %d, %+v", round, len(r.run.runs), got)
		}
	}
}
