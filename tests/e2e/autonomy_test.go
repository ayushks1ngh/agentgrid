package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/eval"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
	"github.com/ayushks1ngh/npci/agent/triage"
	"github.com/ayushks1ngh/npci/backoffice/admin"
	"github.com/ayushks1ngh/npci/backoffice/autonomy"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
)

// carefulModel answers each case in the evaluation set as its label says and
// answers every live exception with the advice its text implies: a stand-in for
// a model that is good at this one job.
type carefulModel struct{ byCase map[string]eval.Case }

func (m carefulModel) Generate(_ context.Context, r model.Request) (model.Reply, error) {
	q := r.Messages[0].Blocks[0].Text
	turns := 0
	for _, msg := range r.Messages {
		if msg.Role == model.Assistant {
			turns++
		}
	}
	// The evaluation's exceptions have fixed ids; live ones are "L-<n>/STUCK" (advice WAIT) and "L-<n>/ESC" (advice ESCALATE).
	for _, c := range m.byCase {
		if strings.Contains(q, " "+c.Subject+".") || strings.Contains(q, " "+c.Subject+",") || strings.Contains(q, " "+c.Subject+" ") {
			switch turns {
			case 0:
				if c.Kind == "exception" {
					return toolReply("list_exceptions", `{}`), nil
				}
				return toolReply(map[string]string{"dispute": "get_dispute", "incident": "get_incident"}[c.Kind], fmt.Sprintf(`{"id":%q}`, c.Subject)), nil
			case 1:
				if c.Expect.Tool == "" {
					return model.Reply{Stop: model.StopEnd, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: "nothing to suggest"}}}}, nil
				}
				a := c.Expect.Args
				switch c.Expect.Tool {
				case "propose_dispute_decision":
					return toolReply(c.Expect.Tool, fmt.Sprintf(`{"disputeId":%q,"decision":%q,"rationale":"per the evidence"}`, c.Subject, a["decision"])), nil
				case "propose_exception_advice":
					return toolReply(c.Expect.Tool, fmt.Sprintf(`{"exceptionId":%q,"advice":%q,"rationale":"per the evidence"}`, c.Subject, a["advice"])), nil
				case "propose_runbook":
					return toolReply(c.Expect.Tool, fmt.Sprintf(`{"incidentId":%q,"runbookId":%q,"rationale":"per the evidence"}`, c.Subject, a["runbookId"])), nil
				}
			}
			return model.Reply{Stop: model.StopEnd, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: "done"}}}}, nil
		}
	}
	// A live exception.
	f := strings.Fields(q)
	id := strings.TrimRight(f[indexOf(f, "exception")+1], ".")
	advice := "WAIT"
	if strings.HasSuffix(id, "/ESC") {
		advice = "ESCALATE"
	}
	if turns == 0 {
		return toolReply("propose_exception_advice", fmt.Sprintf(`{"exceptionId":%q,"advice":%q,"rationale":"the switch retries stuck payments"}`, id, advice)), nil
	}
	return model.Reply{Stop: model.StopEnd, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: "done"}}}}, nil
}

func indexOf(l []string, s string) int {
	for i, x := range l {
		if x == s {
			return i
		}
	}
	return 0
}

// A6 end to end: a capability earns the right to approve its own narrow class
// by the whole route: proposals stamped with the configuration, people deciding
// them, an evaluation of that configuration run by the harness and registered,
// two people promoting, the controller then approving by itself inside the
// caps, and losing the privilege when the configuration changes or an action is
// flagged.
func TestACapabilityEarnsAutonomyAndLosesItWhenTheConfigurationChanges(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now().UTC()
	clock := &mutableClock{t: t0}
	bus := eventbus.NewMemory()
	proj := reconciliation.NewProjection()
	exc := reconciliation.NewMemoryStore()
	cycles := settlement.NewMemory()
	disputes := dispute.New(dispute.Config{}, dispute.NewMemory(), proj, exc, bus, clock.now)
	props := proposal.New(proposal.Config{TTL: 240 * time.Hour, PerAgentHour: 1000}, proposal.NewMemory(), disputes, exc, clock.now)
	ctl := &autonomy.Controller{Store: autonomy.NewMemory(), Proposals: props, Disputes: disputes, Now: clock.now,
		Gate: autonomy.Gate{Window: 30 * 24 * time.Hour, MinDecided: 12, MinApproval: 0.9, MinWilsonLower: 0.6, EvalMaxAge: 7 * 24 * time.Hour,
			MinEvalCases: 4, MinEvalRate: 1, MinAbstainRate: 1},
		Caps: autonomy.Caps{PerHour: 10, PerDay: 30, MinAge: time.Minute, MaxRejectAmount: 100_000, MaxPerPass: 50}}
	console := &admin.Console{Token: "full-token", ReadToken: "read-token", ProposeToken: "propose-token", Proj: proj, Exceptions: exc, Cycles: cycles, Now: clock.now,
		Recon:    reconciliation.New(reconciliation.Config{Banks: []string{"A", "B"}}, proj, quietReporter{}, exc, quietResumer{}, clock.now),
		Disputes: disputes, Proposals: props, Autonomy: ctl,
		Settle: settlement.New(settlement.Config{}, cycles, objectstore.Dir{Root: t.TempDir()}, bus, clock.now),
		Notify: notify.New(notify.Config{}, quietDeliverer{}, bus, clock.now)}
	cs := httptest.NewServer(console.Handler())
	t.Cleanup(cs.Close)

	// The agent: the real tools, policy, audit and worker; the model is scripted.
	readC := tools.HTTPConsole{BaseURL: cs.URL, Token: "read-token"}
	reg := tools.NewRegistry()
	all := append(append(tools.Standard(readC), tools.Incidents(readC)...), tools.ListProposals(readC))
	all = append(all, tools.Proposing(tools.HTTPProposer{BaseURL: cs.URL, Token: "propose-token"})...)
	for _, tl := range all {
		reg.Register(tl)
	}
	allowed := eval.DefaultTools("exception")
	pol, err := policy.New(policy.File{Agents: []policy.AgentConfig{{ID: "triage-1", TokenSHA256: policy.HashToken("tok"), Level: policy.L2, Profile: "triage", Tools: allowed}}})
	if err != nil {
		t.Fatal(err)
	}
	modelID := "claude-test-1"
	srv := &mcp.Server{Tools: reg, Policy: pol, Audit: &audit.Memory{}, Instructions: triage.Instructions(),
		Fingerprinter: func(id policy.Identity) string {
			return eval.AgentFingerprint(modelID, id.Profile, pol.ToolsFor(id.ID), reg.List())
		}}
	cases, err := eval.LoadCases(filepath.Join("..", "..", "platform", "config", "evals"))
	if err != nil {
		t.Fatal(err)
	}
	byCase := map[string]eval.Case{}
	for _, c := range cases {
		byCase[c.ID] = c
	}
	mdl := carefulModel{byCase}
	worker := &triage.Worker{Console: readC, Model: mdl, Now: clock.now, Cfg: triage.Config{Only: []string{triage.KindException}, MaxPerPass: 100},
		NewCaller: func(ctx context.Context) (runtime.Caller, error) {
			id, err := pol.Authenticate(ctx, "tok")
			return mcp.Session{S: srv, ID: id}, err
		}}
	openException := func(id string) {
		exc.Upsert(ctx, reconciliation.Exception{ID: id, TxnID: strings.Split(id, "/")[0], Kind: reconciliation.KindStuck, OpenedAt: clock.now(), Action: reconciliation.ActionResume})
	}
	do := func(path, user string, body string) int {
		req, _ := http.NewRequest("POST", cs.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer full-token")
		req.Header.Set("X-Admin-User", user)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// 1. The agent proposes advice on 14 exceptions; people decide: 13 approve, 1 rejects.
	for i := 0; i < 14; i++ {
		openException(fmt.Sprintf("L-%d/STUCK", i))
	}
	if items, err := worker.RunOnce(ctx); err != nil || len(items) != 14 {
		t.Fatalf("%d %v", len(items), err)
	}
	pend, _ := props.List(ctx, proposal.StatusPending)
	fp := eval.AgentFingerprint(modelID, "triage", allowed, reg.List())
	for i, p := range pend {
		if p.Fingerprint != fp {
			t.Fatalf("proposal %s carries %q, want the agent's configuration %q", p.ID, p.Fingerprint, fp)
		}
		path := "/api/proposals/" + p.ID + "/approve"
		if i == 0 {
			path = "/api/proposals/" + p.ID + "/reject"
		}
		if code := do(path, "asha", "{}"); code != http.StatusOK {
			t.Fatalf("%s: %d", path, code)
		}
	}

	// 2. Without an evaluation of this configuration, the gate is not met.
	if code := do("/api/autonomy/capabilities/exception_advice/promote", "asha", "{}"); code != http.StatusConflict {
		t.Fatalf("promoting without an evaluation: %d", code)
	}

	// 3. Run the evaluation harness on the exception cases and register it.
	var group eval.Group
	for _, g := range eval.Groups(cases) {
		if g.Profile == "triage" {
			group = g
		}
	}
	var exceptionCases []eval.Case
	for _, c := range group.Cases {
		if c.Capability == "exception_advice" {
			exceptionCases = append(exceptionCases, c)
		}
	}
	rep := eval.Run(ctx, mdl, modelID, fp, exceptionCases, runtime.Limits{})
	if rep.Passed != rep.Cases {
		t.Fatalf("the careful model should pass its evaluation: %+v", rep.Results)
	}
	reg1, _ := json.Marshal(rep.ToRegister())
	// An evaluation of a different configuration counts for nothing.
	other := rep.ToRegister()
	other.Fingerprint = "some-other-configuration-0000000000"
	otherJSON, _ := json.Marshal(other)
	if code := do("/api/autonomy/evals", "eli", string(otherJSON)); code != http.StatusCreated {
		t.Fatalf("register: %d", code)
	}
	if code := do("/api/autonomy/capabilities/exception_advice/promote", "asha", "{}"); code != http.StatusConflict {
		t.Fatalf("an evaluation of another configuration was accepted: %d", code)
	}
	if code := do("/api/autonomy/evals", "eli", string(reg1)); code != http.StatusCreated {
		t.Fatalf("register: %d", code)
	}

	// 4. Two people promote it; one cannot do it alone.
	if code := do("/api/autonomy/capabilities/exception_advice/promote", "asha", "{}"); code != http.StatusOK {
		t.Fatalf("first approval: %d", code)
	}
	if s, _ := ctl.Store.State(ctx, autonomy.CapExceptionAdvice); s.Level != autonomy.Review {
		t.Fatal("promoted by one person")
	}
	if code := do("/api/autonomy/capabilities/exception_advice/promote", "ravi", "{}"); code != http.StatusOK {
		t.Fatalf("second approval: %d", code)
	}
	if s, _ := ctl.Store.State(ctx, autonomy.CapExceptionAdvice); s.Level != autonomy.Autonomous || s.Fingerprint != fp {
		t.Fatalf("%+v", s)
	}

	// 5. New exceptions: the controller approves the ordinary ones itself, after a person has had a minute.
	openException("N-1/STUCK")
	openException("N-2/ESC")
	if items, err := worker.RunOnce(ctx); err != nil || len(items) != 2 {
		t.Fatalf("%d %v", len(items), err)
	}
	if res, _ := ctl.Pass(ctx); len(res.Approved) != 0 {
		t.Fatalf("approved before a person had a chance: %+v", res)
	}
	clock.advance(2 * time.Minute)
	res, err := ctl.Pass(ctx)
	if err != nil || len(res.Approved) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	all2, _ := props.List(ctx, "")
	var auto, esc proposal.Proposal
	for _, p := range all2 {
		switch p.SubjectID {
		case "N-1/STUCK":
			auto = p
		case "N-2/ESC":
			esc = p
		}
	}
	if auto.Status != proposal.StatusApproved || auto.DecidedBy != "autonomy:exception_advice" || esc.Status != proposal.StatusPending {
		t.Fatalf("auto %+v\nescalation %+v", auto, esc)
	}

	// 6. The agent's configuration changes (a different model): its next proposal carries a new
	// fingerprint, and the capability loses autonomy until that configuration is evaluated.
	modelID = "claude-test-2"
	clock.advance(time.Hour)
	openException("N-3/STUCK")
	worker.Model = carefulModel{byCase}
	if _, err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Minute)
	res, _ = ctl.Pass(ctx)
	if len(res.Approved) != 0 || !strings.Contains(res.Demoted[autonomy.CapExceptionAdvice], "configuration changed") {
		t.Fatalf("%+v", res)
	}
	if p := findProposal(props, "N-3/STUCK"); p.Status != proposal.StatusPending || p.Fingerprint == fp {
		t.Fatalf("%+v", p)
	}
	// It cannot be promoted again until the new configuration has a record and an evaluation.
	if code := do("/api/autonomy/capabilities/exception_advice/promote", "asha", "{}"); code != http.StatusConflict {
		t.Fatalf("promoted on the strength of the old configuration: %d", code)
	}
	// The record shows what happened.
	evs, _ := ctl.Store.Events(ctx, autonomy.CapExceptionAdvice, 10)
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	if strings.Join(kinds, ",") != "DEMOTED,PROMOTED,APPROVED_FOR_PROMOTION" {
		t.Fatalf("%v", kinds)
	}
}

func findProposal(props *proposal.Service, subject string) proposal.Proposal {
	all, _ := props.List(context.Background(), "")
	for _, p := range all {
		if p.SubjectID == subject {
			return p
		}
	}
	return proposal.Proposal{}
}

type mutableClock struct{ t time.Time }

func (c *mutableClock) now() time.Time          { return c.t }
func (c *mutableClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func toolReply(name, args string) model.Reply {
	return model.Reply{Stop: model.StopToolUse, Message: model.Message{Role: model.Assistant,
		Blocks: []model.Block{{ToolUse: &model.ToolUse{ID: name, Name: name, Args: json.RawMessage(args)}}}}}
}

// The tool lists in the dev policy for the triage and SRE agents are the ones the
// evaluations give each kind; if they drift apart the fingerprints would differ and
// nothing could be promoted, so the drift is caught here, not in production.
func TestDevPolicyToolListsMatchWhatTheEvaluationsGive(t *testing.T) {
	pol, err := policy.Load(filepath.Join("..", "..", "platform", "config", "agent-policy.dev.json"))
	if err != nil {
		t.Fatal(err)
	}
	all := eval.AllTools()
	for agent, kind := range map[string]string{"triage-1": "exception", "sre-1": "incident"} {
		id, ok := pol.Identify(agent)
		if !ok || id.Profile != triage.ProfileFor(kind) {
			t.Fatalf("%s: %+v", agent, id)
		}
		fromPolicy := eval.AgentFingerprint("m", id.Profile, pol.ToolsFor(agent), all)
		fromEval := eval.AgentFingerprint("m", triage.ProfileFor(kind), eval.DefaultTools(kind), all)
		if fromPolicy != fromEval {
			t.Errorf("%s: the dev policy gives it %v but the evaluation gives %v", agent, pol.ToolsFor(agent), eval.DefaultTools(kind))
		}
	}
}
