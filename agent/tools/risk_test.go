package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/agent/policy"
)

type fakeTester struct {
	got []string
	out json.RawMessage
	err error
}

func (f *fakeTester) Test(_ context.Context, rules string) (json.RawMessage, error) {
	f.got = append(f.got, rules)
	return f.out, f.err
}

func TestRiskToolsReadTestAndProposeWithoutTakingTheAgentFromTheModel(t *testing.T) {
	c := &fakeConsole{data: map[string]string{
		"/api/risk/rules":        `{"version":3,"rules":[{"id":"huge","match":{"amount_over":1000},"decline":"LIMIT_EXCEEDED"}],"raw":{"x":1}}`,
		"/api/risk/replay-stats": `{"Replayed":500,"AmountP90":1200}`,
	}}
	ft := &fakeTester{out: json.RawMessage(`{"NewlyDeclined":4}`)}
	ts := Risk(c, ft)
	for _, x := range ts {
		if x.Effect != policy.Read {
			t.Errorf("%s is %s", x.Name, x.Effect)
		}
	}
	ctx := WithAgent(context.Background(), "risk-1")
	out, err := tool(t, ts, "get_risk_rules").Run(ctx, nil)
	if b, _ := json.Marshal(out); err != nil || !strings.Contains(string(b), `"version":3`) || !strings.Contains(string(b), "huge") || strings.Contains(string(b), `"raw"`) {
		t.Fatalf("%s %v", b, err)
	}
	if out, err := tool(t, ts, "get_replay_stats").Run(ctx, nil); err != nil || !strings.Contains(string(out.(json.RawMessage)), "500") {
		t.Fatalf("%v %v", out, err)
	}
	if out, err := tool(t, ts, "backtest_risk_rules").Run(ctx, json.RawMessage(`{"rules":"{\"version\":4}"}`)); err != nil || !strings.Contains(string(out.(json.RawMessage)), "NewlyDeclined") || ft.got[0] != `{"version":4}` {
		t.Fatalf("%v %v %v", out, err, ft.got)
	}
	for _, args := range []string{`{}`, `{"rules":""}`, `{"rules":"{}","extra":1}`} {
		if _, err := tool(t, ts, "backtest_risk_rules").Run(ctx, json.RawMessage(args)); !errors.Is(err, ErrBadArgs) {
			t.Errorf("%s: %v", args, err)
		}
	}
	if len(ft.got) != 1 {
		t.Fatal("bad arguments reached the back office")
	}

	// The propose tool takes the agent from the call, and nothing else from the model.
	p := &fakeProposer{}
	pr := tool(t, Proposing(p), "propose_risk_rules")
	if pr.Effect != policy.Propose {
		t.Fatal(pr.Effect)
	}
	if _, err := pr.Run(ctx, json.RawMessage(`{"rules":"{\"version\":4}","rationale":"badbank is 40% of declines"}`)); err != nil {
		t.Fatal(err)
	}
	r := p.got[0]
	if r.Agent != "risk-1" || r.Kind != "risk" || r.SubjectID != "risk-rules" || r.Action != "PUBLISH_RISK_RULES" || r.Payload != `{"version":4}` {
		t.Fatalf("%+v", r)
	}
	for _, args := range []string{`{"rules":"{}","rationale":"x","agent":"other"}`, `{"rules":"{}","rationale":"x","evidence":"{}"}`, `{"rationale":"x"}`} {
		if _, err := pr.Run(ctx, json.RawMessage(args)); !errors.Is(err, ErrBadArgs) {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func TestHTTPRiskTesterUsesTheProposalTokenAndReportsParseErrors(t *testing.T) {
	var gotAuth, gotPath, gotBody string
	status, reply := 200, `{"NewlyDeclined":1}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.Method+" "+r.URL.Path
		b := make([]byte, 4096)
		n, _ := r.Body.Read(b)
		gotBody = string(b[:n])
		w.WriteHeader(status)
		w.Write([]byte(reply))
	}))
	defer srv.Close()
	h := HTTPRiskTester{BaseURL: srv.URL, Token: "ptok"}
	out, err := h.Test(context.Background(), `{"version":4}`)
	if err != nil || string(out) != reply || gotAuth != "Bearer ptok" || gotPath != "POST /api/risk/review" || !strings.Contains(gotBody, `"rules":"{\"version\":4}"`) {
		t.Fatalf("%s %v %q %q %q", out, err, gotAuth, gotPath, gotBody)
	}
	status, reply = 400, `{"error":"riskreview: invalid rules: risk: rule b has no conditions"}`
	var pe *ProposalError
	if _, err = h.Test(context.Background(), "x"); !errors.As(err, &pe) || !strings.Contains(pe.Msg, "no conditions") {
		t.Fatalf("%v", err)
	}
	status, reply = 502, `{"error":"a switch answered 503 with secret details"}`
	if _, err = h.Test(context.Background(), "x"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("%v", err)
	}
}
