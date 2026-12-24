package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/agent/model"
)

type fakeAPI struct {
	mu      sync.Mutex
	status  []int    // one per call, then 200
	replies []string // one per call, the last repeats
	bodies  []map[string]any
	auth    []string
	calls   int
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var m map[string]any
	json.Unmarshal(b, &m)
	f.mu.Lock()
	i := f.calls
	f.calls++
	f.bodies = append(f.bodies, m)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	st := 200
	if i < len(f.status) {
		st = f.status[i]
	}
	reply := `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`
	if len(f.replies) > 0 {
		reply = f.replies[min(i, len(f.replies)-1)]
	}
	f.mu.Unlock()
	w.WriteHeader(st)
	if st != 200 {
		io.WriteString(w, `{"error":"secret internal detail with nvapi-LEAKME"}`)
		return
	}
	io.WriteString(w, reply)
}

func newTest(t *testing.T, f *fakeAPI, mutate func(*Config)) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg := Config{APIKey: "nvapi-SECRETKEY", BaseURL: srv.URL + "/v1", Model: "m-1", Timeout: 5 * time.Second}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func q(text string) model.Request {
	return model.Request{Messages: []model.Message{{Role: model.User, Blocks: []model.Block{{Text: text}}}}}
}

func TestTheRequestCarriesTheSystemMessagesToolsAndTheKeyAndNothingElseIsAdded(t *testing.T) {
	f := &fakeAPI{}
	c := newTest(t, f, func(c *Config) {
		c.ExtraBody = map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}, "model": "evil", "tools": "evil"}
	})
	req := model.Request{System: "be brief", Messages: []model.Message{
		{Role: model.User, Blocks: []model.Block{{Text: "why pending?"}}},
		{Role: model.Assistant, Blocks: []model.Block{{Text: "looking"}, {ToolUse: &model.ToolUse{ID: "c1", Name: "list_payments", Args: json.RawMessage(`{"status":"pending"}`)}}}},
		{Role: model.User, Blocks: []model.Block{{ToolResult: &model.ToolResult{ID: "c1", Content: "txn=abc"}}, {ToolResult: &model.ToolResult{ID: "c2", Content: "bad", IsError: true}}}},
	}, Tools: []model.ToolSpec{{Name: "list_payments", Description: "d", Schema: json.RawMessage(`{"type":"object","properties":{}}`)}}}
	if _, err := c.Generate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	b := f.bodies[0]
	if f.auth[0] != "Bearer nvapi-SECRETKEY" || b["model"] != "m-1" || b["temperature"] != 0.0 || b["stream"] != false || b["tool_choice"] != "auto" {
		t.Fatalf("%v %v", f.auth, b)
	}
	if tools, _ := b["tools"].([]any); len(tools) != 1 {
		t.Fatalf("an extra replaced the tools: %v", b["tools"])
	}
	if kw, _ := b["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Fatalf("the provider's own switch was not passed: %v", b)
	}
	ms := b["messages"].([]any)
	roles := []string{}
	for _, m := range ms {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool,tool" {
		t.Fatalf("roles %v", roles)
	}
	asst := ms[2].(map[string]any)
	tc := asst["tool_calls"].([]any)[0].(map[string]any)
	if asst["content"] != "looking" || tc["id"] != "c1" || tc["function"].(map[string]any)["arguments"] != `{"status":"pending"}` {
		t.Fatalf("%v", asst)
	}
	if ms[3].(map[string]any)["tool_call_id"] != "c1" || ms[4].(map[string]any)["content"] != "ERROR: bad" {
		t.Fatalf("%v %v", ms[3], ms[4])
	}
	// No tools means none are sent.
	f2 := &fakeAPI{}
	if _, err := newTest(t, f2, nil).Generate(context.Background(), q("hi")); err != nil {
		t.Fatal(err)
	}
	if _, has := f2.bodies[0]["tools"]; has || f2.bodies[0]["tool_choice"] != nil {
		t.Fatalf("%v", f2.bodies[0])
	}
}

func TestRepliesBecomeTextToolUsesAndTheRightStop(t *testing.T) {
	cases := map[string]struct {
		body string
		stop model.Stop
		tool string
		text string
	}{
		"tool call":      {`{"choices":[{"message":{"content":null,"tool_calls":[{"id":"x1","type":"function","function":{"name":"get_payment","arguments":"{\"txn_id\":\"ab\"}"}}]},"finish_reason":"tool_calls"}]}`, model.StopToolUse, "get_payment", ""},
		"empty args":     {`{"choices":[{"message":{"tool_calls":[{"id":"x1","type":"function","function":{"name":"spending_summary","arguments":""}}]},"finish_reason":"tool_calls"}]}`, model.StopToolUse, "spending_summary", ""},
		"text":           {`{"choices":[{"message":{"content":"all fine"},"finish_reason":"stop"}]}`, model.StopEnd, "", "all fine"},
		"cut off":        {`{"choices":[{"message":{"content":"par"},"finish_reason":"length"}]}`, model.StopMaxTokens, "", "par"},
		"filtered":       {`{"choices":[{"message":{"content":""},"finish_reason":"content_filter"}]}`, model.StopRefused, "", ""},
		"reasoning drop": {`{"choices":[{"message":{"content":"answer","reasoning_content":"SECRET CHAIN OF THOUGHT"},"finish_reason":"stop"}]}`, model.StopEnd, "", "answer"},
	}
	for name, c := range cases {
		rep, err := newTest(t, &fakeAPI{replies: []string{c.body}}, nil).Generate(context.Background(), q("x"))
		if err != nil || rep.Stop != c.stop {
			t.Errorf("%s: %v %v", name, rep.Stop, err)
			continue
		}
		var text, tool, args string
		for _, b := range rep.Message.Blocks {
			text += b.Text
			if b.ToolUse != nil {
				tool, args = b.ToolUse.Name, string(b.ToolUse.Args)
			}
		}
		if text != c.text || tool != c.tool || (tool != "" && !json.Valid([]byte(args))) || strings.Contains(text, "CHAIN") {
			t.Errorf("%s: text %q tool %q args %q", name, text, tool, args)
		}
	}
	rep, _ := newTest(t, &fakeAPI{}, nil).Generate(context.Background(), q("x"))
	if rep.Usage.InputTokens != 3 || rep.Usage.OutputTokens != 1 {
		t.Fatalf("usage %+v", rep.Usage)
	}
	if _, err := newTest(t, &fakeAPI{replies: []string{`{"choices":[{"message":{"content":"x"},"finish_reason":"weird"}]}`}}, nil).Generate(context.Background(), q("x")); err == nil {
		t.Fatal("an unexpected finish reason must be an error")
	}
	for _, bad := range []string{`nope`, `{"choices":[]}`} {
		if _, err := newTest(t, &fakeAPI{replies: []string{bad}}, nil).Generate(context.Background(), q("x")); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

func TestErrorsNeverCarryTheKeyTheBodyOrTheAddress(t *testing.T) {
	for _, st := range []int{400, 401, 403, 500, 503} {
		_, err := newTest(t, &fakeAPI{status: []int{st, st, st}}, func(c *Config) { c.Retries = -1 }).Generate(context.Background(), q("x"))
		if err == nil || strings.Contains(err.Error(), "LEAKME") || strings.Contains(err.Error(), "SECRETKEY") || strings.Contains(err.Error(), "secret internal") {
			t.Errorf("%d: %v", st, err)
		}
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c, _ := New(Config{APIKey: "nvapi-SECRETKEY", BaseURL: url + "/v1", Model: "m", Retries: -1})
	if _, err := c.Generate(context.Background(), q("x")); err == nil || strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "SECRETKEY") {
		t.Fatalf("a server that is down: %v", err)
	}
}

func TestRateLimitsAndServerErrorsAreRetriedButARefusedRequestIsNot(t *testing.T) {
	fast := func(c *Config) { c.Retries = 2 }
	f := &fakeAPI{status: []int{429, 503}}
	start := time.Now()
	if _, err := newTest(t, f, fast).Generate(context.Background(), q("x")); err != nil || f.calls != 3 {
		t.Fatalf("a 429 then a 503 then success: %v after %d calls", err, f.calls)
	}
	if time.Since(start) < 3*time.Second {
		t.Fatalf("the retries did not pause: %v", time.Since(start))
	}
	f2 := &fakeAPI{status: []int{400}}
	if _, err := newTest(t, f2, fast).Generate(context.Background(), q("x")); err == nil || f2.calls != 1 {
		t.Fatalf("a 400 must not be retried: %v, %d calls", err, f2.calls)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := newTest(t, &fakeAPI{status: []int{429, 429, 429}}, fast).Generate(ctx, q("x")); err == nil {
		t.Fatal("a cancelled context must stop the retries")
	}
}

func TestNewValidatesAndRefusesToSendTheKeyInTheClear(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no key": {BaseURL: "https://x/v1", Model: "m"}, "no model": {APIKey: "k", BaseURL: "https://x/v1"}, "no url": {APIKey: "k", Model: "m"},
		"plain http": {APIKey: "k", BaseURL: "http://api.example.com/v1", Model: "m"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for _, ok := range []string{"https://integrate.api.nvidia.com/v1", "http://localhost:11434/v1", "http://127.0.0.1:8000/v1"} {
		if _, err := New(Config{APIKey: "k", BaseURL: ok, Model: "m"}); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	c, _ := New(Config{APIKey: "k", BaseURL: "https://x/v1/", Model: "m"})
	if c.url != "https://x/v1/chat/completions" || c.cfg.MaxTokens != 2048 || c.cfg.Retries != 2 {
		t.Fatalf("%+v", c)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("LLM_API_KEY", "k")
	t.Setenv("LLM_BASE_URL", "https://api.example.com/v1")
	t.Setenv("LLM_MODEL", "m")
	t.Setenv("LLM_MAX_TOKENS", "512")
	t.Setenv("LLM_RETRIES", "0")
	t.Setenv("LLM_EXTRA_BODY", `{"chat_template_kwargs":{"enable_thinking":false}}`)
	c, err := FromEnv()
	if err != nil || c.cfg.MaxTokens != 512 || c.cfg.Retries != 0 || c.cfg.ExtraBody["chat_template_kwargs"] == nil {
		t.Fatalf("%+v %v", c, err)
	}
	for k, v := range map[string]string{"LLM_MAX_TOKENS": "x", "LLM_TIMEOUT": "soon", "LLM_RETRIES": "99", "LLM_EXTRA_BODY": "[1]"} {
		t.Setenv(k, v)
		if _, err := FromEnv(); err == nil {
			t.Errorf("%s=%s was accepted", k, v)
		}
		t.Setenv(k, "")
	}
}

// A server that redirects must not be followed: the key is in the request, and a redirect would carry it somewhere
// the operator never chose.
func TestARedirectIsAFailureAndTheKeyIsNotSentOn(t *testing.T) {
	hits := 0
	var got string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; got = r.Header.Get("Authorization") }))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	c, _ := New(Config{APIKey: "nvapi-SECRETKEY", BaseURL: redir.URL + "/v1", Model: "m", Retries: -1})
	if _, err := c.Generate(context.Background(), q("x")); err == nil || hits != 0 || got != "" {
		t.Fatalf("a redirect was followed (hits %d, header %q, err %v)", hits, got, err)
	}
}

func TestRequestsAreSpacedWhenAMinimumIntervalIsSet(t *testing.T) {
	f := &fakeAPI{}
	c := newTest(t, f, func(c *Config) { c.MinInterval = 300 * time.Millisecond })
	start := time.Now()
	for i := 0; i < 3; i++ {
		if _, err := c.Generate(context.Background(), q("x")); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d < 550*time.Millisecond {
		t.Fatalf("three requests took %v; with a 300ms interval they need at least 600ms", d)
	}
	if _, err := newTest(t, &fakeAPI{}, nil).Generate(context.Background(), q("x")); err != nil {
		t.Fatal(err) // no pacing by default
	}
}

type retryAfterAPI struct {
	mu    sync.Mutex
	calls int
	times []time.Time
}

func (r *retryAfterAPI) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.calls++
	r.times = append(r.times, time.Now())
	n := r.calls
	r.mu.Unlock()
	if n == 1 {
		w.Header().Set("Retry-After", "4")
		w.WriteHeader(429)
		return
	}
	io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
}

func TestARetryAfterFromTheProviderIsHonoured(t *testing.T) {
	r := &retryAfterAPI{}
	srv := httptest.NewServer(r)
	defer srv.Close()
	c, _ := New(Config{APIKey: "k", BaseURL: srv.URL + "/v1", Model: "m", Retries: 1})
	if _, err := c.Generate(context.Background(), q("x")); err != nil || r.calls != 2 {
		t.Fatalf("%v after %d calls", err, r.calls)
	}
	if gap := r.times[1].Sub(r.times[0]); gap < 4*time.Second {
		t.Fatalf("the provider asked for 4 seconds and the retry came after %v", gap)
	}
}
