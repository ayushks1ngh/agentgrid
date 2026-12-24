package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
)

type console map[string]string

func (c console) Get(_ context.Context, path string, _ url.Values, out any) error {
	s, ok := c[path]
	if !ok {
		return tools.ErrNotFound
	}
	return json.Unmarshal([]byte(s), out)
}

type env struct {
	srv *Server
	pol *policy.Static
	aud *audit.Memory
	ts  *httptest.Server
}

func setup(t *testing.T) *env {
	t.Helper()
	pol, err := policy.New(policy.File{Agents: []policy.AgentConfig{
		{ID: "explainer", TokenSHA256: policy.HashToken("tok"), Level: policy.L1, Tools: []string{"get_transaction"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	for _, tl := range tools.Standard(console{"/api/txns/T1": `{"TxnID":"T1","State":"SUCCESS","Remitter":"alice@alpha"}`}) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{pol: pol, aud: &audit.Memory{}}
	e.srv = &Server{Tools: reg, Policy: pol, Audit: e.aud, Now: func() time.Time { return time.Unix(1, 0) }}
	e.ts = httptest.NewServer(e.srv)
	t.Cleanup(e.ts.Close)
	return e
}

func (e *env) post(t *testing.T, token, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", e.ts.URL, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func call(name, args string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
}

func resultText(t *testing.T, out map[string]any) (string, bool) {
	t.Helper()
	res, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", out)
	}
	c := res["content"].([]any)[0].(map[string]any)
	return c["text"].(string), res["isError"].(bool)
}

func TestInitializeAndList(t *testing.T) {
	e := setup(t)
	code, out := e.post(t, "tok", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if code != 200 || out["result"].(map[string]any)["protocolVersion"] == nil {
		t.Fatal(code, out)
	}
	_, out = e.post(t, "tok", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	list := out["result"].(map[string]any)["tools"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "get_transaction" {
		t.Fatalf("an agent sees only the tools it may call: %v", list)
	}
}

func TestCallRoundTripAndAudit(t *testing.T) {
	e := setup(t)
	_, out := e.post(t, "tok", call("get_transaction", `{"id":"T1"}`))
	text, isErr := resultText(t, out)
	if isErr || !strings.Contains(text, `"state":"SUCCESS"`) || strings.Contains(text, "alice") {
		t.Fatal(text)
	}
	if len(e.aud.Recs) != 1 {
		t.Fatalf("%+v", e.aud.Recs)
	}
	r := e.aud.Recs[0]
	if r.Agent != "explainer" || r.Tool != "get_transaction" || r.Outcome != "ok" || r.ArgsSHA256 != audit.Digest([]byte(`{"id":"T1"}`)) {
		t.Fatalf("%+v", r)
	}
	if b, _ := json.Marshal(r); strings.Contains(string(b), "T1") && !strings.Contains(string(b), "argsSha256") {
		t.Fatal("the arguments themselves must not be logged")
	}
}

func TestUnauthenticated(t *testing.T) {
	e := setup(t)
	for _, tok := range []string{"", "wrong"} {
		if code, _ := e.post(t, tok, call("get_transaction", `{"id":"T1"}`)); code != 401 {
			t.Errorf("%q: %d", tok, code)
		}
	}
	if len(e.aud.Recs) != 0 {
		t.Fatal("nothing ran")
	}
}

func TestToolNotOnTheListIsDeniedAndAudited(t *testing.T) {
	e := setup(t)
	_, out := e.post(t, "tok", call("list_disputes", `{}`))
	if out["error"] == nil {
		t.Fatalf("%v", out)
	}
	if len(e.aud.Recs) != 1 || e.aud.Recs[0].Outcome != "denied" {
		t.Fatalf("%+v", e.aud.Recs)
	}
	_, out = e.post(t, "tok", call("drop_database", `{}`))
	if out["error"] == nil || e.aud.Recs[1].Outcome != "denied" {
		t.Fatalf("%v %+v", out, e.aud.Recs)
	}
}

func TestKillSwitchStopsTheNextCallWithoutRestart(t *testing.T) {
	e := setup(t)
	if code, _ := e.post(t, "tok", call("get_transaction", `{"id":"T1"}`)); code != 200 {
		t.Fatal(code)
	}
	e.pol.KillAll()
	if code, _ := e.post(t, "tok", call("get_transaction", `{"id":"T1"}`)); code != 503 {
		t.Fatalf("killed: %d", code)
	}
	e.pol.ResumeAll()
	if code, _ := e.post(t, "tok", call("get_transaction", `{"id":"T1"}`)); code != 200 {
		t.Fatalf("resumed: %d", code)
	}
}

// A failing audit sink must withhold the result.
type brokenSink struct{}

func (brokenSink) Write(audit.Record) error { return errors.New("disk full") }

func TestNoAuditNoResult(t *testing.T) {
	e := setup(t)
	e.srv.Audit = brokenSink{}
	_, out := e.post(t, "tok", call("get_transaction", `{"id":"T1"}`))
	if out["error"] == nil {
		t.Fatalf("an unaudited call succeeded: %v", out)
	}
	if _, ok := out["result"]; ok {
		t.Fatal("result leaked")
	}
}

func TestToolErrorsAreResultsNotProtocolErrors(t *testing.T) {
	e := setup(t)
	_, out := e.post(t, "tok", call("get_transaction", `{"id":"missing"}`))
	text, isErr := resultText(t, out)
	if !isErr || text != "not found" {
		t.Fatal(text, isErr)
	}
	_, out = e.post(t, "tok", call("get_transaction", `{"id":1}`))
	if _, isErr := resultText(t, out); !isErr {
		t.Fatal("bad arguments must be an error result")
	}
	if e.aud.Recs[0].Outcome != "error" {
		t.Fatalf("%+v", e.aud.Recs)
	}
}

func TestProtocolErrors(t *testing.T) {
	e := setup(t)
	for body, code := range map[string]float64{
		`not json`: -32700,
		`{"jsonrpc":"1.0","id":1,"method":"ping"}`:                   -32600,
		`{"jsonrpc":"2.0","id":1,"method":"nope"}`:                   -32601,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`: -32602,
	} {
		_, out := e.post(t, "tok", body)
		if out["error"] == nil || out["error"].(map[string]any)["code"] != code {
			t.Errorf("%s: %v", body, out)
		}
	}
	// A notification gets no reply.
	req, _ := http.NewRequest("POST", e.ts.URL, strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	req.Header.Set("Authorization", "Bearer tok")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := http.Get(e.ts.URL); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatal(resp.StatusCode)
	}
}

func TestStdio(t *testing.T) {
	e := setup(t)
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n\n" + call("get_transaction", `{"id":"T1"}`) + "\n")
	var out bytes.Buffer
	if err := e.srv.ServeStdio(context.Background(), "tok", in, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], "SUCCESS") {
		t.Fatalf("%q", out.String())
	}
	if err := e.srv.ServeStdio(context.Background(), "wrong", strings.NewReader(""), &out); !errors.Is(err, policy.ErrUnauthenticated) {
		t.Fatal(err)
	}
	// Killed mid-session: the next call is refused.
	e.pol.KillAll()
	var out2 bytes.Buffer
	e.srv.ServeStdio(context.Background(), "tok", strings.NewReader(call("get_transaction", `{"id":"T1"}`)+"\n"), &out2)
	if out2.Len() != 0 { // authentication itself fails while killed
		t.Fatalf("%q", out2.String())
	}
}

type scripted struct {
	replies []model.Reply
	n       int
}

func (s *scripted) Generate(context.Context, model.Request) (model.Reply, error) {
	s.n++
	return s.replies[s.n-1], nil
}

func TestAskIsAuthorisedAuditedAndUsesTheAgentsTools(t *testing.T) {
	e := setup(t)
	// "explainer" has get_transaction but not "ask" yet.
	id := policy.Identity{ID: "explainer", Level: policy.L1}
	m := &scripted{}
	if _, err := e.srv.Ask(context.Background(), id, m, "q", runtime.Limits{}); !errors.Is(err, policy.ErrDenied) {
		t.Fatalf("%v", err)
	}
	if m.n != 0 || e.aud.Recs[0].Tool != "ask" || e.aud.Recs[0].Outcome != "denied" {
		t.Fatalf("model must not be called: %d %+v", m.n, e.aud.Recs)
	}

	pol, _ := policy.New(policy.File{Agents: []policy.AgentConfig{{ID: "explainer", TokenSHA256: policy.HashToken("tok"), Level: policy.L1,
		Tools: []string{"get_transaction", "ask"}}}})
	e.srv.Policy = pol
	e.aud.Recs = nil
	m = &scripted{replies: []model.Reply{
		{Stop: model.StopToolUse, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{ToolUse: &model.ToolUse{ID: "1", Name: "get_transaction", Args: json.RawMessage(`{"id":"T1"}`)}}}}},
		{Stop: model.StopToolUse, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{ToolUse: &model.ToolUse{ID: "2", Name: "list_disputes", Args: json.RawMessage(`{}`)}}}}},
		{Stop: model.StopEnd, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: "done"}}}},
	}}
	ans, err := e.srv.Ask(context.Background(), id, m, "what is T1?", runtime.Limits{})
	if err != nil || ans.Text != "done" {
		t.Fatalf("%+v %v", ans, err)
	}
	var got []string
	for _, r := range e.aud.Recs {
		got = append(got, r.Tool+":"+r.Outcome)
	}
	// The question, an allowed call, and a call outside the allow-list that the policy refused.
	if strings.Join(got, ",") != "ask:ok,get_transaction:ok,list_disputes:denied" {
		t.Fatal(got)
	}
	if b, _ := json.Marshal(e.aud.Recs); strings.Contains(string(b), "what is T1") {
		t.Fatal("the question itself must not be logged")
	}
	if specs := (Session{S: e.srv, ID: id}).Specs(context.Background()); len(specs) != 1 || specs[0].Name != "get_transaction" {
		t.Fatalf("the model is shown only the agent's tools: %+v", specs)
	}
}

func TestAskWithoutAuditDoesNotCallTheModel(t *testing.T) {
	e := setup(t)
	pol, _ := policy.New(policy.File{Agents: []policy.AgentConfig{{ID: "explainer", TokenSHA256: policy.HashToken("tok"), Level: policy.L1, Tools: []string{"ask"}}}})
	e.srv.Policy, e.srv.Audit = pol, brokenSink{}
	m := &scripted{}
	if _, err := e.srv.Ask(context.Background(), policy.Identity{ID: "explainer", Level: policy.L1}, m, "q", runtime.Limits{}); !errors.Is(err, ErrAuditUnavailable) || m.n != 0 {
		t.Fatalf("%v %d", err, m.n)
	}
}

type blocker struct{ release, started chan struct{} }

func (b blocker) Generate(context.Context, model.Request) (model.Reply, error) {
	b.started <- struct{}{}
	<-b.release
	return model.Reply{Stop: model.StopEnd, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: "ok"}}}}, nil
}

type failing struct{ err error }

func (f failing) Generate(context.Context, model.Request) (model.Reply, error) {
	return model.Reply{}, f.err
}

func askSetup(t *testing.T, m model.Model) (*env, *httptest.Server, *AskHandler) {
	t.Helper()
	e := setup(t)
	pol, _ := policy.New(policy.File{Agents: []policy.AgentConfig{
		{ID: "explainer", TokenSHA256: policy.HashToken("tok"), Level: policy.L1, Tools: []string{"get_transaction", "ask"}},
		{ID: "reader", TokenSHA256: policy.HashToken("rd"), Level: policy.L1, Tools: []string{"get_transaction"}},
	}})
	e.srv.Policy = pol
	e.pol = pol
	h := &AskHandler{Server: e.srv, Model: m, MaxConcurrent: 1}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return e, ts, h
}

func askPost(t *testing.T, url, token, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	io.Copy(&sb, resp.Body)
	return resp.StatusCode, sb.String()
}

func TestAskEndpoint(t *testing.T) {
	m := &scripted{replies: []model.Reply{{Stop: model.StopEnd, Usage: model.Usage{InputTokens: 4, OutputTokens: 2},
		Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: "All good."}}}}}}
	_, ts, _ := askSetup(t, m)
	code, body := askPost(t, ts.URL, "tok", `{"question":"status of T1?"}`)
	if code != 200 || !strings.Contains(body, `"answer":"All good."`) || !strings.Contains(body, `"toolCalls":[]`) || !strings.Contains(body, `"input":4`) {
		t.Fatal(code, body)
	}
	for body, want := range map[string]int{`{}`: 400, `{"question":"  "}`: 400, `nonsense`: 400, `{"question":"` + strings.Repeat("x", 9000) + `"}`: 400} {
		if code, _ := askPost(t, ts.URL, "tok", body); code != want {
			t.Errorf("%.20s: %d", body, code)
		}
	}
	if code, _ := askPost(t, ts.URL, "wrong", `{"question":"q"}`); code != 401 {
		t.Errorf("bad credential: %d", code)
	}
	if code, _ := askPost(t, ts.URL, "rd", `{"question":"q"}`); code != 403 {
		t.Errorf("an agent without ask: %d", code)
	}
	if resp, _ := http.Get(ts.URL); resp.StatusCode != 405 {
		t.Errorf("GET: %d", resp.StatusCode)
	}
}

func TestAskKillSwitch(t *testing.T) {
	e, ts, _ := askSetup(t, &scripted{})
	e.pol.KillAll()
	if code, _ := askPost(t, ts.URL, "tok", `{"question":"q"}`); code != 503 {
		t.Fatal(code)
	}
}

func TestAskModelErrorsAreNotPassedOn(t *testing.T) {
	_, ts, _ := askSetup(t, failing{errors.New("sk-ant-SECRET upstream said no")})
	code, body := askPost(t, ts.URL, "tok", `{"question":"q"}`)
	if code != 502 || strings.Contains(body, "SECRET") {
		t.Fatal(code, body)
	}
	_, ts, _ = askSetup(t, failing{runtime.ErrRefused})
	if code, _ := askPost(t, ts.URL, "tok", `{"question":"q"}`); code != 422 {
		t.Fatal(code)
	}
}

func TestAskConcurrencyLimit(t *testing.T) {
	b := blocker{release: make(chan struct{}), started: make(chan struct{}, 2)}
	_, ts, _ := askSetup(t, b)
	done := make(chan int)
	go func() { c, _ := askPost(t, ts.URL, "tok", `{"question":"slow"}`); done <- c }()
	<-b.started
	if code, _ := askPost(t, ts.URL, "tok", `{"question":"second"}`); code != 429 {
		t.Fatalf("second question while one runs: %d", code)
	}
	close(b.release)
	if c := <-done; c != 200 {
		t.Fatal(c)
	}
	if code, _ := askPost(t, ts.URL, "tok", `{"question":"third"}`); code != 200 {
		t.Fatalf("after it finished: %d", code)
	}
}
