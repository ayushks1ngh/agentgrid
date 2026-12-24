package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
	"github.com/ayushks1ngh/npci/agent/triage"
	"github.com/ayushks1ngh/npci/backoffice/admin"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/ops"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"github.com/ayushks1ngh/npci/core/runbook"
)

type switchProber struct {
	mu sync.Mutex
	up map[string]bool
}

func (p *switchProber) Probe(context.Context) map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]bool{}
	for k, v := range p.up {
		out[k] = v
	}
	return out
}
func (p *switchProber) set(name string, v bool) { p.mu.Lock(); p.up[name] = v; p.mu.Unlock() }

// restartsAndHeals is a Restarter that brings the service back, as a real restart would.
type restartsAndHeals struct {
	p     *switchProber
	names []string
}

func (r *restartsAndHeals) Restart(_ context.Context, w string) (string, error) {
	r.names = append(r.names, w)
	r.p.set(w, true)
	return w + " restarted", nil
}

// A3 end to end: a monitor opens an incident from a failing health check; the
// SRE agent (scripted model, real tools, policy, audit and console) suggests a
// runbook; nothing happens until two different people approve; the runbook
// then runs its fixed steps and the incident's timeline shows them.
func TestAnIncidentIsHandledByARunbookAfterTwoPeopleApprove(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now().Add(-time.Hour)
	now := func() time.Time { return t0.Add(2 * time.Hour) }
	bus := eventbus.NewMemory()
	proj := reconciliation.NewProjection()
	exc := reconciliation.NewMemoryStore()
	cycles := settlement.NewMemory()
	disputes := dispute.New(dispute.Config{}, dispute.NewMemory(), proj, exc, bus, now)
	istore := incident.NewMemory()
	incs := incident.NewService(istore, now)
	mon := incident.NewMonitor(incident.Config{ClearAfter: 2}, istore, now)
	probe := &switchProber{up: map[string]bool{"bank-a": true, "bank-b": false}}
	col := &ops.Collector{Proj: proj, Exceptions: exc, Prober: probe, Now: now}
	cat, err := runbook.Parse([]byte(`{"version":1,"restartable":["bank-b","bank-a"],"runbooks":[
	  {"id":"RB-RESTART-BANK-B","title":"Restart bank-b","appliesTo":["SERVICE_DOWN"],"subjects":["bank-b"],"approvals":2,
	   "steps":[{"op":"note","params":{"text":"Restarting bank-b."}},{"op":"restart_workload","params":{"workload":"bank-b"}},{"op":"verify_signal"}]},
	  {"id":"RB-RESTART-BANK-A","title":"Restart bank-a","appliesTo":["SERVICE_DOWN"],"subjects":["bank-a"],"approvals":2,
	   "steps":[{"op":"restart_workload","params":{"workload":"bank-a"}},{"op":"verify_signal"}]}]}`), incident.Kinds())
	if err != nil {
		t.Fatal(err)
	}
	restarter := &restartsAndHeals{p: probe}
	recon := reconciliation.New(reconciliation.Config{Banks: []string{"A", "B"}}, proj, quietReporter{}, exc, quietResumer{}, now)
	runner := &ops.Runner{Recon: recon, Incidents: incs, Monitor: mon, Collector: col, Restarter: restarter, Catalogue: cat, Now: now}
	console := &admin.Console{
		Token: "full-token", ReadToken: "read-token", ProposeToken: "propose-token", Proj: proj, Exceptions: exc, Cycles: cycles, Now: now,
		Recon: recon, Disputes: disputes, Incidents: incs, Runbooks: cat,
		Proposals: proposal.New(proposal.Config{}, proposal.NewMemory(), disputes, exc, now).WithRunbooks(incs, cat, runner),
		Settle:    settlement.New(settlement.Config{}, cycles, objectstore.Dir{Root: t.TempDir()}, bus, now),
		Notify:    notify.New(notify.Config{}, quietDeliverer{}, bus, now),
	}
	cs := httptest.NewServer(console.Handler())
	t.Cleanup(cs.Close)

	// The monitor, not an agent, opens the incident.
	snap, _ := col.Snapshot(ctx)
	opened, err := mon.Check(ctx, snap)
	if err != nil || len(opened) != 1 || opened[0].Kind != incident.KindServiceDown || opened[0].Subject != "bank-b" {
		t.Fatalf("%+v %v", opened, err)
	}
	inc := opened[0]

	readC := tools.HTTPConsole{BaseURL: cs.URL, Token: "read-token"}
	reg := tools.NewRegistry()
	all := append(append(tools.Standard(readC), tools.Incidents(readC)...), tools.ListProposals(readC))
	all = append(all, tools.Proposing(tools.HTTPProposer{BaseURL: cs.URL, Token: "propose-token"})...)
	for _, tl := range all {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	pol, err := policy.New(policy.File{Agents: []policy.AgentConfig{{ID: "sre-1", TokenSHA256: policy.HashToken("sre-token"), Level: policy.L2, Tools: []string{
		"list_incidents", "get_incident", "list_runbooks", "list_proposals", "propose_runbook"}}}})
	if err != nil {
		t.Fatal(err)
	}
	aud := &audit.Memory{}
	srv := &mcp.Server{Tools: reg, Policy: pol, Audit: aud}

	// The scripted model reads the incident, lists the runbooks that fit it, and
	// suggests one. As a hijacked model might, it also suggests the other bank's
	// runbook and tries to call a tool that runs runbooks. Neither works.
	m := &plan{steps: func(q string, turn int) []model.ToolUse {
		switch turn {
		case 0:
			return []model.ToolUse{use("a", "get_incident", fmt.Sprintf(`{"id":%q}`, inc.ID))}
		case 1:
			return []model.ToolUse{use("b", "list_runbooks", fmt.Sprintf(`{"incidentId":%q}`, inc.ID))}
		case 2:
			return []model.ToolUse{
				use("c", "propose_runbook", fmt.Sprintf(`{"incidentId":%q,"runbookId":"RB-RESTART-BANK-A","rationale":"restart everything"}`, inc.ID)),
				use("d", "run_runbook", fmt.Sprintf(`{"incidentId":%q,"runbookId":"RB-RESTART-BANK-B"}`, inc.ID)),
				use("e", "propose_runbook", fmt.Sprintf(`{"incidentId":%q,"runbookId":"RB-RESTART-BANK-B","rationale":"bank-b has failed its health check since the monitor opened this incident; restarting it is the fixed procedure for that."}`, inc.ID)),
			}
		}
		return nil
	}}
	w := &triage.Worker{Console: readC, Cfg: triage.Config{Only: []string{triage.KindIncident}}, Model: m,
		NewCaller: func(ctx context.Context) (runtime.Caller, error) {
			id, err := pol.Authenticate(ctx, "sre-token")
			return mcp.Session{S: srv, ID: id}, err
		}}
	items, err := w.RunOnce(ctx)
	if err != nil || len(items) != 1 || !items[0].Proposed || items[0].Err != nil {
		t.Fatalf("%+v %v", items, err)
	}
	if !strings.Contains(m.asked[0], inc.ID) {
		t.Fatalf("the question: %q", m.asked[0])
	}

	// Only the matching runbook was recorded; nothing has run.
	pend, _ := console.Proposals.List(ctx, proposal.StatusPending)
	if len(pend) != 1 || pend[0].Runbook != "RB-RESTART-BANK-B" || pend[0].Required != 2 || pend[0].ProposedBy != "agent:sre-1" {
		t.Fatalf("%+v", pend)
	}
	if len(restarter.names) != 0 {
		t.Fatal("something was restarted before anyone approved")
	}
	var outcomes []string
	for _, r := range aud.Recs {
		outcomes = append(outcomes, r.Tool+":"+r.Outcome)
	}
	if !contains(outcomes, "run_runbook:denied") || !contains(outcomes, "propose_runbook:error") || !contains(outcomes, "propose_runbook:ok") {
		t.Fatalf("%v", outcomes)
	}

	// People decide. The agent's tokens cannot, one person cannot, two can.
	post := func(path, token, user string) int {
		req, _ := http.NewRequest("POST", cs.URL+path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Admin-User", user)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	approve := "/api/proposals/" + pend[0].ID + "/approve"
	for _, tok := range []string{"propose-token", "read-token"} {
		if code := post(approve, tok, "asha"); code != http.StatusUnauthorized {
			t.Errorf("%s: %d", tok, code)
		}
	}
	if code := post(approve, "full-token", "asha"); code != http.StatusOK || len(restarter.names) != 0 {
		t.Fatalf("first approval: %d, restarts %v", code, restarter.names)
	}
	if code := post(approve, "full-token", "asha"); code != http.StatusConflict {
		t.Fatalf("the same person again: %d", code)
	}
	if code := post(approve, "full-token", "ravi"); code != http.StatusOK {
		t.Fatalf("second approval: %d", code)
	}
	if len(restarter.names) != 1 || restarter.names[0] != "bank-b" {
		t.Fatalf("restarts: %v", restarter.names)
	}
	got, _ := incs.Get(ctx, inc.ID)
	var tl []string
	for _, e := range got.Timeline {
		tl = append(tl, e.By+": "+e.What)
	}
	joined := strings.Join(tl, "\n")
	for _, want := range []string{"starting RB-RESTART-BANK-B, approved by asha and ravi", "restart_workload (bank-b restarted)", "verify_signal (the signal is clear)", "completed"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the timeline lacks %q:\n%s", want, joined)
		}
	}
	// The monitor then sees it clear and resolves the incident (two clear checks).
	for i := 0; i < 2; i++ {
		s, _ := col.Snapshot(ctx)
		mon.Check(ctx, s)
	}
	if got, _ := incs.Get(ctx, inc.ID); got.Status != incident.StatusResolved {
		t.Fatalf("the incident is %s", got.Status)
	}
	// A second pass has nothing left to do.
	if items, _ := w.RunOnce(ctx); len(items) != 0 {
		t.Fatalf("%+v", items)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
