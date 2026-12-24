package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/agent/model"
)

// fakeAPI answers /v1/messages from a queue and keeps each request body.
type fakeAPI struct {
	bodies  []map[string]any
	headers []http.Header
	replies []string
	status  int
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var m map[string]any
	json.Unmarshal(b, &m)
	f.bodies = append(f.bodies, m)
	f.headers = append(f.headers, r.Header.Clone())
	if f.status != 0 {
		w.WriteHeader(f.status)
		w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"secret-sk-ant-123 leaked"}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(f.replies[len(f.bodies)-1]))
}

func newClient(t *testing.T, f *fakeAPI, mutate func(*Config)) *Client {
	t.Helper()
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	cfg := Config{APIKey: "sk-ant-test", BaseURL: ts.URL}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const toolUseReply = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"tool_use","stop_sequence":null,
 "usage":{"input_tokens":11,"output_tokens":7},
 "content":[{"type":"thinking","thinking":"","signature":"sig-abc"},
            {"type":"text","text":"Let me look."},
            {"type":"tool_use","id":"toolu_1","name":"get_transaction","input":{"id":"T1"}}]}`

const endReply = `{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"end_turn","stop_sequence":null,
 "usage":{"input_tokens":30,"output_tokens":9},"content":[{"type":"text","text":"It succeeded."}]}`

var spec = model.ToolSpec{Name: "get_transaction", Description: "Get a payment",
	Schema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`)}

func TestRequestShapeAndRoundTrip(t *testing.T) {
	f := &fakeAPI{replies: []string{toolUseReply, endReply}}
	c := newClient(t, f, nil)
	req := model.Request{System: "sys", Tools: []model.ToolSpec{spec},
		Messages: []model.Message{{Role: model.User, Blocks: []model.Block{{Text: "what happened to T1?"}}}}}

	rep, err := c.Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Stop != model.StopToolUse || rep.Usage.InputTokens != 11 || rep.Usage.OutputTokens != 7 {
		t.Fatalf("%+v", rep)
	}
	var use *model.ToolUse
	for _, b := range rep.Message.Blocks {
		if b.ToolUse != nil {
			use = b.ToolUse
		}
	}
	if use == nil || use.ID != "toolu_1" || use.Name != "get_transaction" || string(use.Args) != `{"id":"T1"}` {
		t.Fatalf("%+v", rep.Message.Blocks)
	}

	b0 := f.bodies[0]
	if b0["model"] != "claude-opus-5-5" || b0["max_tokens"].(float64) != 4096 {
		t.Fatalf("%v", b0)
	}
	if oc := b0["output_config"].(map[string]any); oc["effort"] != "medium" {
		t.Fatalf("%v", oc)
	}
	// Settings the Claude 5 family rejects must not be sent.
	for _, k := range []string{"thinking", "temperature", "top_p", "top_k", "tool_choice"} {
		if _, ok := b0[k]; ok {
			t.Errorf("%s must not be sent", k)
		}
	}
	tool := b0["tools"].([]any)[0].(map[string]any)
	sch := tool["input_schema"].(map[string]any)
	if tool["name"] != "get_transaction" || sch["additionalProperties"] != false || sch["required"].([]any)[0] != "id" {
		t.Fatalf("%v", tool)
	}
	if sys := b0["system"].([]any)[0].(map[string]any); sys["text"] != "sys" {
		t.Fatalf("%v", b0["system"])
	}
	if f.headers[0].Get("X-Api-Key") != "sk-ant-test" {
		t.Fatal("api key header")
	}

	// Second turn: the assistant turn goes back whole (reasoning block included),
	// then the tool result in a user turn.
	req.Messages = append(req.Messages, rep.Message, model.Message{Role: model.User,
		Blocks: []model.Block{{ToolResult: &model.ToolResult{ID: "toolu_1", Content: `{"state":"SUCCESS"}`}}}})
	rep2, err := c.Generate(context.Background(), req)
	if err != nil || rep2.Stop != model.StopEnd || rep2.Message.Blocks[0].Text != "It succeeded." {
		t.Fatalf("%+v %v", rep2, err)
	}
	msgs := f.bodies[1]["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("%d messages", len(msgs))
	}
	asst := msgs[1].(map[string]any)
	types := []string{}
	for _, b := range asst["content"].([]any) {
		types = append(types, b.(map[string]any)["type"].(string))
	}
	if asst["role"] != "assistant" || strings.Join(types, ",") != "thinking,text,tool_use" {
		t.Fatalf("the assistant turn must come back unchanged: %v", asst)
	}
	if sig := asst["content"].([]any)[0].(map[string]any)["signature"]; sig != "sig-abc" {
		t.Fatalf("signature lost: %v", sig)
	}
	res := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if msgs[2].(map[string]any)["role"] != "user" || res["type"] != "tool_result" || res["tool_use_id"] != "toolu_1" || res["content"] == nil {
		t.Fatalf("%v", msgs[2])
	}
}

func TestMessagesWithoutOpaqueAreBuiltFromBlocks(t *testing.T) {
	f := &fakeAPI{replies: []string{endReply}}
	c := newClient(t, f, nil)
	_, err := c.Generate(context.Background(), model.Request{Messages: []model.Message{
		{Role: model.User, Blocks: []model.Block{{Text: "q"}}},
		{Role: model.Assistant, Blocks: []model.Block{{ToolUse: &model.ToolUse{ID: "a", Name: "get_transaction", Args: json.RawMessage(`{"id":"T1"}`)}}}},
		{Role: model.User, Blocks: []model.Block{{ToolResult: &model.ToolResult{ID: "a", Content: "boom", IsError: true}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	msgs := f.bodies[0]["messages"].([]any)
	tu := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	tr := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if tu["type"] != "tool_use" || tu["id"] != "a" || tr["is_error"] != true {
		t.Fatalf("%v", msgs)
	}
	if _, ok := f.bodies[0]["system"]; ok {
		t.Fatal("empty system must be omitted")
	}
}

func TestStopReasons(t *testing.T) {
	for reason, want := range map[string]model.Stop{
		"end_turn": model.StopEnd, "stop_sequence": model.StopEnd, "max_tokens": model.StopMaxTokens, "refusal": model.StopRefused,
	} {
		f := &fakeAPI{replies: []string{`{"id":"m","type":"message","role":"assistant","model":"x","stop_reason":"` + reason + `","usage":{"input_tokens":1,"output_tokens":1},"content":[]}`}}
		rep, err := newClient(t, f, nil).Generate(context.Background(), model.Request{Messages: []model.Message{{Role: model.User, Blocks: []model.Block{{Text: "q"}}}}})
		if err != nil || rep.Stop != want {
			t.Errorf("%s: %v %v", reason, rep.Stop, err)
		}
	}
	f := &fakeAPI{replies: []string{`{"id":"m","type":"message","role":"assistant","model":"x","stop_reason":"pause_turn","usage":{"input_tokens":1,"output_tokens":1},"content":[]}`}}
	if _, err := newClient(t, f, nil).Generate(context.Background(), model.Request{Messages: []model.Message{{Role: model.User, Blocks: []model.Block{{Text: "q"}}}}}); err == nil {
		t.Fatal("an unexpected stop reason must be an error")
	}
}

func TestAPIErrorsDoNotLeakBodies(t *testing.T) {
	f := &fakeAPI{status: 500}
	c := newClient(t, f, func(c *Config) { c.Timeout = 0 })
	// 500s are retried by the SDK; it still must come back as a short error.
	_, err := c.Generate(context.Background(), model.Request{Messages: []model.Message{{Role: model.User, Blocks: []model.Block{{Text: "q"}}}}})
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "500") {
		t.Fatalf("%v", err)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Error("no key accepted")
	}
	if _, err := New(Config{APIKey: "k", Effort: "ludicrous"}); err == nil {
		t.Error("bad effort accepted")
	}
	c, err := New(Config{APIKey: "k"})
	if err != nil || c.cfg.Model != DefaultModel || c.cfg.Effort != DefaultEffort {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "k")
	t.Setenv("ANTHROPIC_MAX_TOKENS", "lots")
	if _, err := FromEnv(); err == nil {
		t.Error("bad max tokens accepted")
	}
	t.Setenv("ANTHROPIC_MAX_TOKENS", "2048")
	t.Setenv("ANTHROPIC_MODEL", "claude-sonnet-5-5")
	if c, err := FromEnv(); err != nil || c.cfg.MaxTokens != 2048 || c.cfg.Model != "claude-sonnet-5-5" {
		t.Fatalf("%+v %v", c, err)
	}
}
