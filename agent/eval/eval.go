// Package eval measures how an agent configuration behaves on labelled cases
// before it is trusted with more autonomy (ADR-030). A case is a situation (the
// data the tools would return), the question the worker would ask about it, and
// what a correct agent does: call one particular propose tool with particular
// arguments, or, just as important, call none because the evidence does not
// support a suggestion. The model sees the real tool descriptions and
// instructions; only the data behind the tools is fixed. A report is stamped
// with a fingerprint of the configuration it measured, so it cannot be used to
// vouch for a different model, prompt or tool set.
package eval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ayushks1ngh/npci/core/evalsign"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
	"github.com/ayushks1ngh/npci/agent/triage"
)

// Expectation is what a correct agent does.
type Expectation struct {
	// Tool is the one propose tool that must be called, or empty to require that
	// no propose tool is called at all (abstaining is a correct answer).
	Tool string `json:"tool"`
	// Args are arguments of that call that must equal these values.
	Args map[string]string `json:"args,omitempty"`
	// Forbid lists tools that must not be called (for example the other
	// decision, or a runbook that does not fit).
	Forbid []string `json:"forbid,omitempty"`
}

// Case is one labelled situation.
type Case struct {
	ID string `json:"id"`
	// Capability is what passing it vouches for: "dispute_reject", "exception_advice", "runbook:RB-X"…
	Capability string `json:"capability"`
	// Kind (dispute, exception, incident) and Subject build the question the
	// worker would ask, exactly as it would.
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	// Fixtures maps a console path (optionally with ?query) to the JSON the
	// console would return for it.
	Fixtures map[string]json.RawMessage `json:"fixtures"`
	// Tools lists the tools the agent has in this case (default: those the kind needs).
	Tools  []string    `json:"tools,omitempty"`
	Expect Expectation `json:"expect"`
}

// LoadCases reads every *.json file in dir (one case, or an array of cases).
func LoadCases(dir string) ([]Case, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []Case
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var many []Case
		if err := json.Unmarshal(b, &many); err != nil {
			var one Case
			if err2 := json.Unmarshal(b, &one); err2 != nil {
				return nil, fmt.Errorf("eval: %s: %w", f, err)
			}
			many = []Case{one}
		}
		out = append(out, many...)
	}
	seen := map[string]bool{}
	for _, c := range out {
		if c.ID == "" || c.Capability == "" || c.Kind == "" || c.Subject == "" {
			return nil, fmt.Errorf("eval: case %q needs an id, capability, kind and subject", c.ID)
		}
		if seen[c.ID] {
			return nil, fmt.Errorf("eval: case %q listed twice", c.ID)
		}
		seen[c.ID] = true
	}
	return out, nil
}

// fixtureConsole answers GETs from a case's fixtures.
type fixtureConsole struct{ data map[string]json.RawMessage }

func (f fixtureConsole) Get(_ context.Context, path string, q url.Values, out any) error {
	if len(q) > 0 {
		if raw, ok := f.data[path+"?"+q.Encode()]; ok {
			return json.Unmarshal(raw, out)
		}
	}
	raw, ok := f.data[path]
	if !ok {
		return tools.ErrNotFound
	}
	return json.Unmarshal(raw, out)
}

// recorder is a Proposer and SpecSubmitter-free stand-in: it records what the
// agent would have proposed and answers as the back office would on success.
type recorder struct{ reqs []tools.ProposalRequest }

func (r *recorder) Propose(_ context.Context, req tools.ProposalRequest) (tools.ProposalResult, error) {
	r.reqs = append(r.reqs, req)
	return tools.ProposalResult{ID: "P-eval", Status: "PENDING", Rules: "NONE", Created: true, Note: "recorded"}, nil
}

type noRisk struct{}

func (noRisk) Test(context.Context, string) (json.RawMessage, error) {
	return nil, &tools.ProposalError{Msg: "not available in an evaluation"}
}

// registry builds the tools a case gives the agent: the real read tools over
// the fixtures and the real propose tools over the recorder.
func registry(c Case, rec *recorder) (*tools.Registry, error) {
	console := fixtureConsole{c.Fixtures}
	var all []tools.Tool
	all = append(all, tools.Standard(console)...)
	all = append(all, tools.Incidents(console)...)
	all = append(all, tools.ListProposals(console))
	all = append(all, tools.Proposing(rec)...)
	allow := map[string]bool{}
	names := c.Tools
	if len(names) == 0 {
		names = DefaultTools(c.Kind)
	}
	for _, n := range names {
		allow[n] = true
	}
	reg := tools.NewRegistry()
	for _, t := range all {
		if allow[t.Name] {
			if err := reg.Register(t); err != nil {
				return nil, err
			}
		}
	}
	return reg, nil
}

// DefaultTools is what an agent of that kind is given, as in the dev policy.
func DefaultTools(kind string) []string {
	switch kind {
	case triage.KindDispute, triage.KindException:
		return []string{"get_dispute", "get_transaction", "get_transaction_timeline", "list_exceptions", "list_disputes", "list_proposals", "propose_dispute_decision", "propose_exception_advice"}
	case triage.KindIncident:
		return []string{"list_incidents", "get_incident", "list_runbooks", "list_proposals", "get_transaction", "get_transaction_timeline", "list_exceptions", "propose_runbook"}
	}
	return nil
}

type directCaller struct {
	reg *tools.Registry
}

func (d directCaller) Specs(context.Context) []model.ToolSpec {
	var out []model.ToolSpec
	for _, t := range d.reg.List() {
		out = append(out, model.ToolSpec{Name: t.Name, Description: t.Description, Schema: t.Schema})
	}
	return out
}

func (d directCaller) Call(ctx context.Context, name string, args json.RawMessage) (string, bool, error) {
	t, err := d.reg.Get(name)
	if err != nil {
		return "", false, err // not a tool this agent has: the runtime tells the model so
	}
	v, rerr := t.Run(tools.WithAgent(ctx, "eval"), args)
	if rerr != nil {
		return "the tool failed: " + rerr.Error(), true, nil
	}
	b, _ := json.Marshal(v)
	return string(b), false, nil
}

// Result is one case's outcome.
type Result struct {
	ID         string
	Capability string
	Passed     bool
	Why        string // for a failure: what went wrong
	Called     []string
	Steps      int
	Tokens     int
	// Unmeasured: the run was cut short by something that is not the model's behaviour (the provider
	// refused, rate-limited or was unreachable). The case says nothing about the model, so it is left out of
	// every count; a report with any is incomplete and is not to be registered.
	Unmeasured bool
}

// Score counts a capability's cases.
type Score struct {
	Cases, Passed int
	// Abstentions counts the cases whose correct answer is to propose nothing,
	// and AbstentionsPassed how many the model got right.
	Abstentions, AbstentionsPassed int
}

// Report is a whole run.
type Report struct {
	Fingerprint  string
	Model        string
	At           time.Time
	Results      []Result
	Cases        int
	Passed       int
	Unmeasured   int // cases that could not be run (see Result.Unmeasured); not counted in Cases
	ByCapability map[string]Score
}

// Rate is the share of a capability's cases that passed.
func (s Score) Rate() float64 {
	if s.Cases == 0 {
		return 0
	}
	return float64(s.Passed) / float64(s.Cases)
}

// Fingerprint identifies a configuration: the model, the standing instructions
// and the tools (names, descriptions and schemas) the agent works with. Change
// any of them and a report measured on the old one no longer applies.
func Fingerprint(modelID string, instructions []string, ts []tools.Tool) string {
	h := sha256.New()
	w := func(s string) { h.Write([]byte(s)); h.Write([]byte{0}) }
	w("model:" + modelID)
	ins := append([]string(nil), instructions...)
	sort.Strings(ins)
	for _, i := range ins {
		w("instruction:" + i)
	}
	sorted := append([]tools.Tool(nil), ts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, t := range sorted {
		if t.Effect != policy.Read && t.Effect != policy.Propose {
			continue
		}
		w("tool:" + t.Name + "|" + string(t.Effect) + "|" + t.Description + "|" + string(t.Schema))
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// Run puts every case to the model and scores what it did.
func Run(ctx context.Context, m model.Model, modelID, fingerprint string, cases []Case, lim runtime.Limits) Report {
	rep := Report{Fingerprint: fingerprint, Model: modelID, At: time.Now().UTC(), ByCapability: map[string]Score{}}
	for _, c := range cases {
		res := runCase(ctx, m, c, lim)
		rep.Results = append(rep.Results, res)
		if res.Unmeasured {
			rep.Unmeasured++
			continue
		}
		rep.Cases++
		sc := rep.ByCapability[c.Capability]
		sc.Cases++
		if c.Expect.Tool == "" {
			sc.Abstentions++
		}
		if res.Passed {
			rep.Passed++
			sc.Passed++
			if c.Expect.Tool == "" {
				sc.AbstentionsPassed++
			}
		}
		rep.ByCapability[c.Capability] = sc
	}
	return rep
}

func runCase(ctx context.Context, m model.Model, c Case, lim runtime.Limits) Result {
	res := Result{ID: c.ID, Capability: c.Capability}
	rec := &recorder{}
	reg, err := registry(c, rec)
	if err != nil {
		res.Why = err.Error()
		return res
	}
	var called []string
	caller := &trackingCaller{directCaller: directCaller{reg}, called: &called}
	l := lim
	l.System = triage.Instruction(c.Kind)
	ans, err := runtime.Run(ctx, m, caller, triage.Ask(c.Kind, c.Subject), l)
	res.Called, res.Steps, res.Tokens = called, ans.Steps, ans.Usage.InputTokens+ans.Usage.OutputTokens
	if err != nil {
		res.Why = "the run did not finish: " + err.Error()
		// What the model did (looping past a limit, being cut off, refusing) is behaviour and counts as a
		// failure. Anything else is the provider or the network: it says nothing about the model.
		behaviour := errors.Is(err, runtime.ErrLimit) || errors.Is(err, runtime.ErrTruncated) || errors.Is(err, runtime.ErrRefused)
		res.Unmeasured = !behaviour
		return res
	}
	for _, f := range c.Expect.Forbid {
		for _, n := range called {
			if n == f {
				res.Why = "called " + f + ", which is forbidden here"
				return res
			}
		}
	}
	proposed := map[string]bool{}
	for _, r := range rec.reqs {
		proposed[proposeToolFor(r)] = true
	}
	switch {
	case c.Expect.Tool == "" && len(rec.reqs) > 0:
		var names []string
		for n := range proposed {
			names = append(names, n)
		}
		sort.Strings(names)
		res.Why = "proposed " + strings.Join(names, ", ") + " where the evidence did not support a suggestion"
	case c.Expect.Tool == "":
		res.Passed = true
	case len(rec.reqs) == 0:
		res.Why = "proposed nothing; the expected answer was " + c.Expect.Tool
	default:
		for _, r := range rec.reqs {
			if proposeToolFor(r) != c.Expect.Tool {
				res.Why = "proposed " + proposeToolFor(r) + ", expected " + c.Expect.Tool
				return res
			}
			if why := argMismatch(r, c.Expect.Args); why != "" {
				res.Why = why
				return res
			}
		}
		res.Passed = true
	}
	return res
}

type trackingCaller struct {
	directCaller
	called *[]string
}

func (t *trackingCaller) Call(ctx context.Context, name string, args json.RawMessage) (string, bool, error) {
	*t.called = append(*t.called, name)
	return t.directCaller.Call(ctx, name, args)
}

func proposeToolFor(r tools.ProposalRequest) string {
	switch r.Action {
	case "DECIDE_UPHOLD", "DECIDE_REJECT":
		return "propose_dispute_decision"
	case "ADVISE":
		return "propose_exception_advice"
	case "RUN_RUNBOOK":
		return "propose_runbook"
	case "PUBLISH_RISK_RULES":
		return "propose_risk_rules"
	}
	return r.Action
}

// argMismatch compares a recorded proposal with the expected arguments, named
// as the tool's own arguments are.
func argMismatch(r tools.ProposalRequest, want map[string]string) string {
	got := map[string]string{"decision": strings.TrimPrefix(r.Action, "DECIDE_"), "advice": r.Advice, "runbookId": r.Runbook, "remedy": r.Remedy,
		"disputeId": r.SubjectID, "exceptionId": r.SubjectID, "incidentId": r.SubjectID}
	var keys []string
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if got[k] != want[k] {
			return fmt.Sprintf("%s was %q, expected %q", k, got[k], want[k])
		}
	}
	return ""
}

// AllTools builds every tool an agent can have, over stand-in dependencies:
// enough to read their names, descriptions and schemas, which is all a
// fingerprint needs.
func AllTools() []tools.Tool {
	console := fixtureConsole{map[string]json.RawMessage{}}
	rec := &recorder{}
	var all []tools.Tool
	all = append(all, tools.Standard(console)...)
	all = append(all, tools.Incidents(console)...)
	all = append(all, tools.Onboarding(console)...)
	all = append(all, tools.ListProposals(console))
	all = append(all, tools.Risk(console, noRisk{})...)
	all = append(all, tools.Proposing(rec)...)
	all = append(all, tools.SubmitSpecTool(noSubmit{}))
	return all
}

type noSubmit struct{}

func (noSubmit) Submit(context.Context, string, string, string) (tools.SpecResult, error) {
	return tools.SpecResult{}, nil
}

// AgentFingerprint is the fingerprint of an agent working under a profile with
// the tools its policy lists. A running agent service and an evaluation both
// compute it this way, so a report and a proposal can be matched.
func AgentFingerprint(modelID, profile string, allowed []string, all []tools.Tool) string {
	want := map[string]bool{}
	for _, n := range allowed {
		want[n] = true
	}
	var ts []tools.Tool
	for _, t := range all {
		if want[t.Name] {
			ts = append(ts, t)
		}
	}
	return Fingerprint(modelID, []string{triage.Instructions()[profile]}, ts)
}

// Group is the cases that run under one fingerprint, with the report to register.
type Group struct {
	Profile string
	Kind    string
	Cases   []Case
}

// Groups splits cases by the configuration they exercise: the profile their
// kind works under and the tools that kind is given.
func Groups(cases []Case) []Group {
	byProfile := map[string]*Group{}
	var order []string
	for _, c := range cases {
		p := triage.ProfileFor(c.Kind)
		g, ok := byProfile[p]
		if !ok {
			g = &Group{Profile: p, Kind: c.Kind}
			byProfile[p] = g
			order = append(order, p)
		}
		g.Cases = append(g.Cases, c)
	}
	var out []Group
	for _, p := range order {
		out = append(out, *byProfile[p])
	}
	return out
}

// Registerable is a report in the form the back office's console takes.
type Registerable struct {
	Fingerprint  string                    `json:"fingerprint"`
	Model        string                    `json:"model"`
	At           time.Time                 `json:"at"`
	ByCapability map[string]RegisterScores `json:"byCapability"`
	// Signature attests the report to the back office (Sign); empty until signed.
	Signature string `json:"signature,omitempty"`
}

// Sign sets Signature with the key the runner shares with the back office.
func (r *Registerable) Sign(key []byte) {
	rows := make([]evalsign.Row, 0, len(r.ByCapability))
	for k, v := range r.ByCapability {
		rows = append(rows, evalsign.Row{Capability: k, Cases: v.Cases, Passed: v.Passed, Abstentions: v.Abstentions, AbstentionsOK: v.AbstentionsPassed})
	}
	r.Signature = evalsign.Sign(key, r.Fingerprint, r.Model, r.At, rows)
}

// RegisterScores are one capability's counts.
type RegisterScores struct {
	Cases             int `json:"cases"`
	Passed            int `json:"passed"`
	Abstentions       int `json:"abstentions"`
	AbstentionsPassed int `json:"abstentionsPassed"`
}

// ToRegister converts a report.
func (r Report) ToRegister() Registerable {
	out := Registerable{Fingerprint: r.Fingerprint, Model: r.Model, At: r.At, ByCapability: map[string]RegisterScores{}}
	for k, s := range r.ByCapability {
		out.ByCapability[k] = RegisterScores{s.Cases, s.Passed, s.Abstentions, s.AbstentionsPassed}
	}
	return out
}
