package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/core/runbook"
)

const (
	adminTok   = "s3cret"
	proposeTok = "propose-only"
	readTok    = "read-only"
)

// proposalConsole is a console with proposals on and the three kinds of token.
func proposalConsole(t *testing.T) (*Console, *httptest.Server) {
	c, _ := newConsole(t)
	c.Proposals = proposal.New(proposal.Config{}, proposal.NewMemory(), c.Disputes, c.Exceptions, c.Now)
	c.ProposeToken, c.ReadToken = proposeTok, readTok
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return c, srv
}

// triaged makes a dispute (raised by psp-alpha) that triage says to uphold.
func triaged(t *testing.T, c *Console) dispute.Dispute {
	t.Helper()
	ctx := context.Background()
	addTxn(c, "t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	c.Exceptions.Upsert(ctx, reconciliation.Exception{ID: "t1/MISSING_CREDIT", TxnID: "t1", Kind: reconciliation.KindMissingCredit, OpenedAt: t0})
	d, err := c.Disputes.Raise(ctx, dispute.RaiseRequest{TxnID: "t1", Reason: dispute.ReasonDebitedNotCredited, RaisedBy: "psp-alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if d, err = c.Disputes.Triage(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTheProposalTokenCanSubmitAProposalAndNothingElse(t *testing.T) {
	c, srv := proposalConsole(t)
	d := triaged(t, c)
	body := map[string]any{"agent": "triage-1", "kind": "dispute", "subjectId": d.ID, "action": "DECIDE_UPHOLD", "rationale": "banks disagree"}

	if code, out := call(t, srv, "POST", "/api/proposals", "", body, proposeTok); code != http.StatusCreated || out["Status"] != "PENDING" {
		t.Fatalf("%d %v", code, out)
	}
	// The same call again returns the waiting one (200, not 201).
	if code, _ := call(t, srv, "POST", "/api/proposals", "", body, proposeTok); code != http.StatusOK {
		t.Fatalf("repeat: %d", code)
	}
	// It reads nothing and changes nothing else.
	for _, r := range [][2]string{
		{"GET", "/api/proposals"}, {"GET", "/api/overview"}, {"GET", "/api/disputes"},
		{"POST", "/api/disputes/" + d.ID + "/decide"}, {"POST", "/api/reconcile"},
	} {
		if code, _ := call(t, srv, r[0], r[1], "bo", map[string]any{"outcome": "REJECT"}, proposeTok); code != http.StatusUnauthorized {
			t.Errorf("%s %s with the proposal token: %d", r[0], r[1], code)
		}
	}
	// It cannot approve or reject.
	var id string
	if code, got := call(t, srv, "POST", "/api/proposals", "", body, proposeTok); code == http.StatusOK {
		id, _ = got["ID"].(string)
	}
	for _, what := range []string{"approve", "reject"} {
		if code, _ := call(t, srv, "POST", "/api/proposals/"+id+"/"+what, "bo", nil, proposeTok); code != http.StatusUnauthorized {
			t.Errorf("%s with the proposal token: %d", what, code)
		}
	}
	// The read token can read proposals but not propose or decide.
	if code, _ := call(t, srv, "GET", "/api/proposals", "", nil, readTok); code != http.StatusOK {
		t.Fatalf("read token: %d", code)
	}
	for _, r := range [][2]string{{"POST", "/api/proposals"}, {"POST", "/api/proposals/" + id + "/approve"}} {
		if code, _ := call(t, srv, r[0], r[1], "bo", body, readTok); code != http.StatusUnauthorized {
			t.Errorf("%s %s with the read token: %d", r[0], r[1], code)
		}
	}
	if code, _ := call(t, srv, "POST", "/api/proposals", "", body, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
}

func TestApprovingThroughTheConsoleNeedsAPersonAndDecidesTheDispute(t *testing.T) {
	c, srv := proposalConsole(t)
	d := triaged(t, c)
	_, p := call(t, srv, "POST", "/api/proposals", "", map[string]any{"agent": "triage-1", "kind": "dispute", "subjectId": d.ID, "action": "DECIDE_UPHOLD", "rationale": "banks disagree"}, proposeTok)
	id := p["ID"].(string)

	if code, _ := call(t, srv, "POST", "/api/proposals/"+id+"/approve", "", nil, adminTok); code != http.StatusBadRequest {
		t.Fatalf("no X-Admin-User: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/proposals/"+id+"/approve", "agent:triage-1", nil, adminTok); code != http.StatusForbidden {
		t.Fatalf("an agent name as the decider: %d", code)
	}
	// The raiser may not rule on it, and the proposal stays waiting.
	if code, _ := call(t, srv, "POST", "/api/proposals/"+id+"/approve", "psp-alpha", nil, adminTok); code != http.StatusConflict {
		t.Fatalf("the raiser: %d", code)
	}
	code, out := call(t, srv, "POST", "/api/proposals/"+id+"/approve", "asha", map[string]any{"note": "checked"}, adminTok)
	if code != http.StatusOK || out["Status"] != "APPROVED" || out["DecidedBy"] != "asha" {
		t.Fatalf("%d %v", code, out)
	}
	got, _ := c.Disputes.Get(context.Background(), d.ID)
	if got.Status != dispute.StatusRefunded {
		t.Fatalf("dispute %s", got.Status)
	}
	if code, _ := call(t, srv, "POST", "/api/proposals/"+id+"/approve", "bo", nil, adminTok); code != http.StatusConflict {
		t.Fatalf("approving twice: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/api/proposals/nope", "", nil, adminTok); code != http.StatusNotFound {
		t.Fatalf("unknown: %d", code)
	}
}

func TestAProposalBodyCannotSmuggleInAStatusOrADecider(t *testing.T) {
	c, srv := proposalConsole(t)
	d := triaged(t, c)
	for name, body := range map[string]map[string]any{
		"a status":     {"agent": "a", "kind": "dispute", "subjectId": d.ID, "action": "DECIDE_UPHOLD", "rationale": "x", "status": "APPROVED"},
		"a decider":    {"agent": "a", "kind": "dispute", "subjectId": d.ID, "action": "DECIDE_UPHOLD", "rationale": "x", "decidedBy": "me"},
		"no rationale": {"agent": "a", "kind": "dispute", "subjectId": d.ID, "action": "DECIDE_UPHOLD"},
		"bad action":   {"agent": "a", "kind": "dispute", "subjectId": d.ID, "action": "PAY", "rationale": "x"},
	} {
		if code, _ := call(t, srv, "POST", "/api/proposals", "", body, proposeTok); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	if got, _ := c.Disputes.Get(context.Background(), d.ID); got.Status != dispute.StatusInvestigating {
		t.Fatal("the dispute changed")
	}
}

func TestProposalsOffWhenNotConfigured(t *testing.T) {
	_, srv := newConsole(t)
	if code, _ := call(t, srv, "GET", "/api/proposals", "", nil, "s3cret"); code != http.StatusNotFound {
		t.Fatalf("got %d", code)
	}
}

type recordingRunner struct{ runs []string }

func (r *recordingRunner) RunRunbook(_ context.Context, inc string, rb runbook.Runbook, who []string) (string, bool, error) {
	r.runs = append(r.runs, inc+"/"+rb.ID+"/"+strings.Join(who, "+"))
	return rb.ID + " completed", true, nil
}

func incidentConsole(t *testing.T) (*Console, *httptest.Server, *recordingRunner, incident.Incident) {
	c, _ := newConsole(t)
	cat, err := runbook.Parse([]byte(`{"version":1,"restartable":["bank-b"],"runbooks":[
	  {"id":"RB-RESTART-BANK","title":"Restart a bank","appliesTo":["SERVICE_DOWN"],"subjects":["bank-b"],"approvals":2,"steps":[{"op":"restart_workload","params":{"workload":"bank-b"}},{"op":"verify_signal"}]}]}`), incident.Kinds())
	if err != nil {
		t.Fatal(err)
	}
	store := incident.NewMemory()
	c.Incidents, c.Runbooks = incident.NewService(store, c.Now), cat
	run := &recordingRunner{}
	c.Proposals = proposal.New(proposal.Config{}, proposal.NewMemory(), c.Disputes, c.Exceptions, c.Now).WithRunbooks(c.Incidents, cat, run)
	c.ProposeToken, c.ReadToken = proposeTok, readTok
	inc, _, _ := store.Open(context.Background(), incident.Incident{ID: "INC-1", Kind: incident.KindServiceDown, Subject: "bank-b", Severity: incident.SevMajor,
		Summary: "bank-b is not answering its health check", Status: incident.StatusOpen, OpenedAt: t0})
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return c, srv, run, inc
}

func TestRunbookProposalNeedsTwoPeopleThroughTheConsole(t *testing.T) {
	_, srv, run, inc := incidentConsole(t)

	// Incidents and the catalogue are readable (read token included), and write nothing.
	if code, _ := call(t, srv, "GET", "/api/incidents/"+inc.ID, "", nil, readTok); code != http.StatusOK {
		t.Fatalf("incident: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/api/incidents/INC-9", "", nil, readTok); code != http.StatusNotFound {
		t.Fatalf("unknown incident: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/incidents", "bo", map[string]any{}, adminTok); code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
		t.Fatalf("an incident should not be creatable through the console: %d", code)
	}

	code, p := call(t, srv, "POST", "/api/proposals", "", map[string]any{"agent": "sre-1", "kind": "incident", "subjectId": inc.ID, "action": "RUN_RUNBOOK",
		"runbook": "RB-RESTART-BANK", "rationale": "bank-b stopped answering its health check"}, proposeTok)
	if code != http.StatusCreated || p["Runbook"] != "RB-RESTART-BANK" || p["Required"] != float64(2) {
		t.Fatalf("%d %v", code, p)
	}
	id := p["ID"].(string)

	code, out := call(t, srv, "POST", "/api/proposals/"+id+"/approve", "asha", nil, adminTok)
	if code != http.StatusOK || out["Status"] != "PENDING" || len(run.runs) != 0 {
		t.Fatalf("first approval: %d %v %v", code, out, run.runs)
	}
	if code, _ := call(t, srv, "POST", "/api/proposals/"+id+"/approve", "asha", nil, adminTok); code != http.StatusConflict {
		t.Fatalf("the same person twice: %d", code)
	}
	code, out = call(t, srv, "POST", "/api/proposals/"+id+"/approve", "ravi", nil, adminTok)
	if code != http.StatusOK || out["Status"] != "APPROVED" || len(run.runs) != 1 || run.runs[0] != "INC-1/RB-RESTART-BANK/asha+ravi" {
		t.Fatalf("second approval: %d %v %v", code, out, run.runs)
	}
}

func TestARunbookThatFailsIsReportedAsABadGateway(t *testing.T) {
	c, srv, _, inc := incidentConsole(t)
	c.Proposals.WithRunbooks(c.Incidents, c.Runbooks, failingRunner{})
	_, p := call(t, srv, "POST", "/api/proposals", "", map[string]any{"agent": "sre-1", "kind": "incident", "subjectId": inc.ID, "action": "RUN_RUNBOOK", "runbook": "RB-RESTART-BANK", "rationale": "x"}, proposeTok)
	id := p["ID"].(string)
	call(t, srv, "POST", "/api/proposals/"+id+"/approve", "asha", nil, adminTok)
	if code, _ := call(t, srv, "POST", "/api/proposals/"+id+"/approve", "ravi", nil, adminTok); code != http.StatusBadGateway {
		t.Fatalf("got %d", code)
	}
	if _, got := call(t, srv, "GET", "/api/proposals/"+id, "", nil, adminTok); got["Status"] != "FAILED" {
		t.Fatalf("%v", got)
	}
}

type failingRunner struct{}

func (failingRunner) RunRunbook(context.Context, string, runbook.Runbook, []string) (string, bool, error) {
	return "RB-RESTART-BANK stopped: restart_workload FAILED: forbidden", false, nil
}

func TestIncidentPagesAreOffWhenNotConfigured(t *testing.T) {
	_, srv := newConsole(t)
	for _, p := range []string{"/api/incidents", "/api/runbooks"} {
		if code, _ := call(t, srv, "GET", p, "", nil, "s3cret"); code != http.StatusNotFound {
			t.Errorf("%s: %d", p, code)
		}
	}
}
