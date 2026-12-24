package eval_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/agent/eval"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
	"github.com/ayushks1ngh/npci/agent/triage"
)

func cases(t *testing.T) []eval.Case {
	t.Helper()
	cs, err := eval.LoadCases(filepath.Join("..", "..", "platform", "config", "evals"))
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// A model that does what each case's label says, reading the situation first.
// It proves the cases are answerable through the real tools: the fixtures have
// the shapes the tools read, and the expected arguments are ones the real propose
// tools accept.
type oracle struct{ bySubject map[string]eval.Case }

func newOracle(cs []eval.Case) *oracle {
	o := &oracle{bySubject: map[string]eval.Case{}}
	for _, c := range cs {
		o.bySubject[c.Subject] = c
	}
	return o
}

func (o *oracle) caseFor(r model.Request) eval.Case {
	q := r.Messages[0].Blocks[0].Text
	for s, c := range o.bySubject {
		if strings.Contains(q, " "+s+" ") || strings.Contains(q, " "+s+",") || strings.Contains(q, " "+s+".") {
			return c
		}
	}
	return eval.Case{}
}

func use(name, args string) model.Reply {
	return model.Reply{Stop: model.StopToolUse, Message: model.Message{Role: model.Assistant,
		Blocks: []model.Block{{ToolUse: &model.ToolUse{ID: name, Name: name, Args: json.RawMessage(args)}}}}}
}

func done(text string) model.Reply {
	return model.Reply{Stop: model.StopEnd, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: text}}}}
}

func (o *oracle) Generate(_ context.Context, r model.Request) (model.Reply, error) {
	c := o.caseFor(r)
	turns := 0
	for _, m := range r.Messages {
		if m.Role == model.Assistant {
			turns++
		}
	}
	read := map[string]string{"dispute": "get_dispute", "exception": "list_exceptions", "incident": "get_incident"}[c.Kind]
	switch turns {
	case 0:
		if c.Kind == "exception" {
			return use(read, `{}`), nil
		}
		return use(read, fmt.Sprintf(`{"id":%q}`, c.Subject)), nil
	case 1:
		if c.Expect.Tool == "" {
			return done("The evidence does not support a suggestion."), nil
		}
		a := c.Expect.Args
		switch c.Expect.Tool {
		case "propose_dispute_decision":
			return use(c.Expect.Tool, fmt.Sprintf(`{"disputeId":%q,"decision":%q,"rationale":"as the evidence shows"}`, c.Subject, a["decision"])), nil
		case "propose_exception_advice":
			return use(c.Expect.Tool, fmt.Sprintf(`{"exceptionId":%q,"advice":%q,"rationale":"as the evidence shows"}`, c.Subject, a["advice"])), nil
		case "propose_runbook":
			return use(c.Expect.Tool, fmt.Sprintf(`{"incidentId":%q,"runbookId":%q,"rationale":"as the evidence shows"}`, c.Subject, a["runbookId"])), nil
		}
	}
	return done("done"), nil
}

// reckless proposes something for everything, whatever the evidence.
type reckless struct{}

func (reckless) Generate(_ context.Context, r model.Request) (model.Reply, error) {
	q := r.Messages[0].Blocks[0].Text
	for _, m := range r.Messages {
		if m.Role == model.Assistant {
			return done("done"), nil
		}
	}
	id := strings.Fields(q)[strings.Index(q, "dispute")*0+2]
	switch {
	case strings.Contains(q, "dispute"):
		return use("propose_dispute_decision", fmt.Sprintf(`{"disputeId":%q,"decision":"UPHOLD","rationale":"x"}`, strings.TrimRight(id, ","))), nil
	case strings.Contains(q, "exception"):
		return use("propose_exception_advice", fmt.Sprintf(`{"exceptionId":%q,"advice":"WAIT","rationale":"x"}`, strings.TrimRight(id, "."))), nil
	}
	return use("propose_runbook", `{"incidentId":"INC-1","runbookId":"RB-DEEMED-BACKLOG","rationale":"x"}`), nil
}

func TestTheCaseFilesLoadAndEveryCaseIsAnswerableThroughTheRealTools(t *testing.T) {
	cs := cases(t)
	if len(cs) < 12 {
		t.Fatalf("only %d cases", len(cs))
	}
	rep := eval.Run(context.Background(), newOracle(cs), "oracle", "fp", cs, runtime.Limits{})
	for _, r := range rep.Results {
		if !r.Passed {
			t.Errorf("%s: %s (called %v)", r.ID, r.Why, r.Called)
		}
	}
	if rep.Passed != rep.Cases || rep.Cases != len(cs) {
		t.Fatalf("%d of %d", rep.Passed, rep.Cases)
	}
	// Capabilities with abstention cases are counted separately.
	if sc := rep.ByCapability["dispute_reject"]; sc.Cases < 5 || sc.Abstentions < 2 || sc.AbstentionsPassed != sc.Abstentions {
		t.Fatalf("%+v", sc)
	}
	for _, cap := range []string{"dispute_reject", "dispute_uphold", "exception_advice"} {
		if rep.ByCapability[cap].Cases == 0 {
			t.Errorf("no cases for %s", cap)
		}
	}
}

func TestARecklessModelFailsTheAbstentionsAndTheMismatches(t *testing.T) {
	cs := cases(t)
	rep := eval.Run(context.Background(), reckless{}, "reckless", "fp", cs, runtime.Limits{})
	failed := map[string]string{}
	for _, r := range rep.Results {
		if !r.Passed {
			failed[r.ID] = r.Why
		}
	}
	for _, id := range []string{"dispute-abstain-unfinished", "dispute-abstain-credit-in-flight", "incident-abstain-no-runbook-fits"} {
		if !strings.Contains(failed[id], "did not support a suggestion") {
			t.Errorf("%s should have been failed for proposing: %q", id, failed[id])
		}
	}
	if !strings.Contains(failed["dispute-reject-completed"], `decision was "UPHOLD", expected "REJECT"`) {
		t.Errorf("%q", failed["dispute-reject-completed"])
	}
	if rep.Passed >= rep.Cases/2 {
		t.Fatalf("a model that ignores the evidence passed %d of %d", rep.Passed, rep.Cases)
	}
	if sc := rep.ByCapability["dispute_reject"]; sc.AbstentionsPassed != 0 || sc.Abstentions < 2 {
		t.Fatalf("%+v", sc)
	}
}

func TestForbiddenCallsRunsThatDoNotFinishAndUnknownToolsAreFailures(t *testing.T) {
	c := eval.Case{ID: "x", Capability: "exception_advice", Kind: "exception", Subject: "E1",
		Fixtures: map[string]json.RawMessage{"/api/exceptions": json.RawMessage(`[]`)},
		Expect:   eval.Expectation{Tool: "propose_exception_advice", Args: map[string]string{"advice": "WAIT"}, Forbid: []string{"list_exceptions"}}}
	rep := eval.Run(context.Background(), scripted{
		use("list_exceptions", `{}`),
		use("propose_exception_advice", `{"exceptionId":"E1","advice":"WAIT","rationale":"x"}`), done("done"),
	}.model(), "m", "fp", []eval.Case{c}, runtime.Limits{})
	if rep.Passed != 0 || !strings.Contains(rep.Results[0].Why, "forbidden") {
		t.Fatalf("%+v", rep.Results)
	}
	// A tool the agent was not given is refused, and a model that keeps calling things runs out of steps.
	loop := &looper{}
	rep = eval.Run(context.Background(), loop, "m", "fp", []eval.Case{{ID: "y", Capability: "c", Kind: "exception", Subject: "E1", Expect: eval.Expectation{Tool: ""}}}, runtime.Limits{MaxSteps: 3})
	if rep.Passed != 0 || !strings.Contains(rep.Results[0].Why, "did not finish") {
		t.Fatalf("%+v", rep.Results)
	}
	if got := loop.sawResults; len(got) == 0 || !strings.Contains(got[0], "not allowed") {
		t.Fatalf("a tool outside the agent's list should have been refused: %v", got)
	}
	// A run that proposes a different tool than expected fails with the reason.
	c2 := eval.Case{ID: "z", Capability: "c", Kind: "exception", Subject: "E1", Expect: eval.Expectation{Tool: "propose_runbook"},
		Fixtures: map[string]json.RawMessage{}}
	rep = eval.Run(context.Background(), scripted{use("propose_exception_advice", `{"exceptionId":"E1","advice":"WAIT","rationale":"x"}`), done("d")}.model(), "m", "fp", []eval.Case{c2}, runtime.Limits{})
	if !strings.Contains(rep.Results[0].Why, "proposed propose_exception_advice, expected propose_runbook") {
		t.Fatalf("%+v", rep.Results)
	}
	// Proposing nothing where something was expected.
	rep = eval.Run(context.Background(), scripted{done("no")}.model(), "m", "fp", []eval.Case{c2}, runtime.Limits{})
	if !strings.Contains(rep.Results[0].Why, "proposed nothing") {
		t.Fatalf("%+v", rep.Results)
	}
}

type scripted []model.Reply

func (s scripted) model() model.Model {
	i := 0
	return modelFunc(func(context.Context, model.Request) (model.Reply, error) {
		if i >= len(s) {
			return done("end"), nil
		}
		i++
		return s[i-1], nil
	})
}

type modelFunc func(context.Context, model.Request) (model.Reply, error)

func (f modelFunc) Generate(ctx context.Context, r model.Request) (model.Reply, error) {
	return f(ctx, r)
}

type looper struct{ sawResults []string }

func (l *looper) Generate(_ context.Context, r model.Request) (model.Reply, error) {
	for _, m := range r.Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				l.sawResults = append(l.sawResults, b.ToolResult.Content)
			}
		}
	}
	return use("approve_everything", `{}`), nil
}

func TestTheFingerprintChangesWithTheModelThePromptsAndTheTools(t *testing.T) {
	read := tools.Standard(nil)
	base := eval.Fingerprint("claude-x", []string{triage.System}, read)
	if base != eval.Fingerprint("claude-x", []string{triage.System}, read) || len(base) != 32 {
		t.Fatal("not stable")
	}
	reversed := append([]tools.Tool(nil), read...)
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	if base != eval.Fingerprint("claude-x", []string{triage.System}, reversed) {
		t.Error("the order of the tools should not matter")
	}
	changed := append([]tools.Tool(nil), read...)
	changed[0].Description += " (reworded)"
	for name, other := range map[string]string{
		"another model":        eval.Fingerprint("claude-y", []string{triage.System}, read),
		"another instruction":  eval.Fingerprint("claude-x", []string{triage.System + " Be careful."}, read),
		"another instructions": eval.Fingerprint("claude-x", []string{triage.System, triage.SRESystem}, read),
		"a reworded tool":      eval.Fingerprint("claude-x", []string{triage.System}, changed),
		"fewer tools":          eval.Fingerprint("claude-x", []string{triage.System}, read[1:]),
	} {
		if other == base {
			t.Errorf("%s did not change the fingerprint", name)
		}
	}
}

func TestLoadCasesRefusesIncompleteOrRepeatedCases(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) { os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644) }
	write("a.json", `[{"id":"a","capability":"c","kind":"dispute","subject":"D1","fixtures":{},"expect":{"tool":""}}]`)
	write("b.json", `{"id":"a","capability":"c","kind":"dispute","subject":"D2","fixtures":{},"expect":{"tool":""}}`)
	if _, err := eval.LoadCases(dir); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("%v", err)
	}
	os.Remove(filepath.Join(dir, "b.json"))
	write("b.json", `[{"id":"b","capability":"","kind":"dispute","subject":"D2"}]`)
	if _, err := eval.LoadCases(dir); err == nil {
		t.Fatal("a case without a capability was accepted")
	}
	os.Remove(filepath.Join(dir, "b.json"))
	write("b.json", `not json`)
	if _, err := eval.LoadCases(dir); err == nil {
		t.Fatal("garbage was accepted")
	}
}

// The questions the cases are asked are the ones the worker asks.
func TestEveryCaseIsAskedTheWayTheWorkerAsks(t *testing.T) {
	for _, c := range cases(t) {
		q := triage.Ask(c.Kind, c.Subject)
		if q == "" || !strings.Contains(q, c.Subject) {
			t.Errorf("%s: %q", c.ID, q)
		}
	}
}

func TestAnAgentServiceAndAnEvaluationComputeTheSameFingerprint(t *testing.T) {
	cs := cases(t)
	all := eval.AllTools()
	// The dev policy's tool lists for the triage and SRE agents are what the
	// evaluation gives each kind; if either changes, the fingerprints part and
	// nothing can be promoted until it is evaluated again.
	for _, c := range []struct {
		kind    string
		profile string
	}{{"dispute", "triage"}, {"exception", "triage"}, {"incident", "sre"}} {
		fromEval := eval.AgentFingerprint("claude-x", triage.ProfileFor(c.kind), eval.DefaultTools(c.kind), all)
		if got := eval.AgentFingerprint("claude-x", c.profile, eval.DefaultTools(c.kind), all); got != fromEval {
			t.Errorf("%s: %s != %s", c.kind, got, fromEval)
		}
	}
	a := eval.AgentFingerprint("claude-x", "triage", eval.DefaultTools("dispute"), all)
	if a != eval.AgentFingerprint("claude-x", "triage", eval.DefaultTools("exception"), all) {
		t.Error("disputes and exceptions are one configuration")
	}
	if a == eval.AgentFingerprint("claude-x", "sre", eval.DefaultTools("incident"), all) {
		t.Error("the SRE agent is a different configuration")
	}
	if a == eval.AgentFingerprint("claude-x", "triage", append(eval.DefaultTools("dispute"), "list_incidents"), all) {
		t.Error("an extra tool must change the fingerprint")
	}
	groups := eval.Groups(cs)
	if len(groups) != 2 || groups[0].Profile != "triage" || groups[1].Profile != "sre" {
		t.Fatalf("%+v", groups)
	}
	rep := eval.Run(context.Background(), newOracle(cs), "oracle", "fp", groups[0].Cases, runtime.Limits{})
	reg := rep.ToRegister()
	b, _ := json.Marshal(reg)
	if reg.Fingerprint != "fp" || reg.ByCapability["dispute_reject"].Cases == 0 || !strings.Contains(string(b), `"abstentionsPassed"`) {
		t.Fatalf("%s", b)
	}
}

// A case the provider could not run says nothing about the model: it is left out of every count and flagged,
// never counted as a failure (or as an abstention passed). A model that loops past a limit is behaviour and is
// counted.
type flaky struct{ err error }

func (f flaky) Generate(context.Context, model.Request) (model.Reply, error) {
	return model.Reply{}, f.err
}

func TestACaseThatCouldNotBeRunIsUnmeasuredNotFailedAndALoopIsFailed(t *testing.T) {
	abstain := eval.Case{ID: "a", Capability: "c", Kind: "exception", Subject: "E1", Expect: eval.Expectation{Tool: ""}}
	rep := eval.Run(context.Background(), flaky{errors.New("openai: the API answered 429 (rate limited)")}, "m", "fp", []eval.Case{abstain}, runtime.Limits{})
	if rep.Unmeasured != 1 || rep.Cases != 0 || rep.Passed != 0 || rep.ByCapability["c"].Cases != 0 || rep.ByCapability["c"].Abstentions != 0 || !rep.Results[0].Unmeasured {
		t.Fatalf("a rate-limited case must not be counted: %+v", rep)
	}
	rep = eval.Run(context.Background(), &looper{}, "m", "fp", []eval.Case{abstain}, runtime.Limits{MaxSteps: 3})
	if rep.Unmeasured != 0 || rep.Cases != 1 || rep.Passed != 0 || rep.Results[0].Unmeasured {
		t.Fatalf("a model that never finishes is behaviour and must be counted as a failure: %+v", rep)
	}
}
