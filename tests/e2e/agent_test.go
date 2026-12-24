package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	anthropicadapter "github.com/ayushks1ngh/npci/adapters/anthropic"
	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/tools"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/admin"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type quietReporter struct{}

func (quietReporter) Report(context.Context, string, time.Time, time.Time) ([]reconciliation.BankEntry, error) {
	return nil, nil
}

type quietResumer struct{}

func (quietResumer) Resume(context.Context, string) error { return nil }

type quietDeliverer struct{}

func (quietDeliverer) Deliver(context.Context, string, *openupiv1.NotifyStatusRequest) error {
	return nil
}

// The agent plane against the real console: the MCP tools read what the back
// office holds, through a token that cannot change anything.
func TestAgentToolsReadTheRealConsole(t *testing.T) {
	t0 := time.Now().Add(-time.Hour)
	now := func() time.Time { return t0.Add(2 * time.Hour) }
	bus := eventbus.NewMemory()
	proj := reconciliation.NewProjection()
	exc := reconciliation.NewMemoryStore()
	cycles := settlement.NewMemory()
	console := &admin.Console{
		Token: "full-token", ReadToken: "read-token", Proj: proj, Exceptions: exc, Cycles: cycles, Now: now,
		Recon:    reconciliation.New(reconciliation.Config{Banks: []string{"A", "B"}}, proj, quietReporter{}, exc, quietResumer{}, now),
		Disputes: dispute.New(dispute.Config{}, dispute.NewMemory(), proj, exc, bus, now),
		Settle:   settlement.New(settlement.Config{}, cycles, objectstore.Dir{Root: t.TempDir()}, bus, now),
		Notify:   notify.New(notify.Config{}, quietDeliverer{}, bus, now),
	}
	cs := httptest.NewServer(console.Handler())
	t.Cleanup(cs.Close)

	b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: "T-DEEMED", Seq: 1, To: openupiv1.TxnState_TXN_STATE_DEEMED, At: timestamppb.New(t0),
		RemitterBank: "A", BeneficiaryBank: "B", Amount: &openupiv1.Amount{MinorUnits: 7_500, Currency: "INR"}})
	proj.Handle(context.Background(), eventbus.Message{Value: b})

	reg := tools.NewRegistry()
	for _, tl := range tools.Standard(tools.HTTPConsole{BaseURL: cs.URL, Token: "read-token"}) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	pol, err := policy.New(policy.File{Agents: []policy.AgentConfig{{ID: "txn-explainer", TokenSHA256: policy.HashToken("agent-token"), Level: policy.L1,
		Tools: []string{"explain_transaction", "list_transactions", "get_transaction_timeline"}}}})
	if err != nil {
		t.Fatal(err)
	}
	aud := &audit.Memory{}
	as := httptest.NewServer(&mcp.Server{Tools: reg, Policy: pol, Audit: aud})
	t.Cleanup(as.Close)

	rpc := func(name, args string) string {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
		req, _ := http.NewRequest("POST", as.URL, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer agent-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
			Error *struct{ Message string }
		}
		json.NewDecoder(resp.Body).Decode(&out)
		if out.Error != nil || len(out.Result.Content) == 0 {
			return "ERROR " + string(mustJSON(out))
		}
		return out.Result.Content[0].Text
	}

	text := rpc("explain_transaction", `{"id":"T-DEEMED"}`)
	var e tools.Explanation
	if err := json.Unmarshal([]byte(text), &e); err != nil {
		t.Fatal(text)
	}
	if e.Transaction.State != "DEEMED" || e.Transaction.Amount != 7_500 || e.Final || !strings.Contains(e.SafeNextStep, "Do not pay again") {
		t.Fatalf("%+v", e)
	}
	if len(e.Timeline) != 1 || e.Timeline[0].To != "DEEMED" {
		t.Fatalf("the real console's steps: %+v", e.Timeline)
	}
	if !strings.Contains(rpc("list_transactions", `{"state":"DEEMED"}`), "T-DEEMED") {
		t.Fatal("list")
	}
	if got := rpc("explain_transaction", `{"id":"nope"}`); got != "not found" {
		t.Fatalf("%q", got)
	}
	if got := rpc("get_dispute", `{"id":"D1"}`); !strings.HasPrefix(got, "ERROR") {
		t.Fatalf("a tool the agent is not listed for must be refused: %q", got)
	}

	// The credential the tools hold cannot change anything, even through the same client.
	req, _ := http.NewRequest("POST", cs.URL+"/api/settlement/close", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer read-token")
	req.Header.Set("X-Admin-User", "agent")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 401 {
		t.Fatalf("read token on a POST: %v %v", resp, err)
	}
	if len(aud.Recs) != 4 {
		t.Fatalf("every call audited: %+v", aud.Recs)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// The whole path: question -> real Anthropic adapter -> (fake) Messages API asks
// for a tool -> runtime -> authorised, audited MCP tool -> real console -> back
// to the model -> answer. The fake API checks that the tool result it is sent
// is the real console's data, masked.
func TestAskThroughAdapterAndRealConsole(t *testing.T) {
	t0 := time.Now().Add(-time.Hour)
	now := func() time.Time { return t0.Add(2 * time.Hour) }
	bus := eventbus.NewMemory()
	proj := reconciliation.NewProjection()
	exc := reconciliation.NewMemoryStore()
	cycles := settlement.NewMemory()
	console := &admin.Console{
		Token: "full", ReadToken: "read", Proj: proj, Exceptions: exc, Cycles: cycles, Now: now,
		Recon:    reconciliation.New(reconciliation.Config{Banks: []string{"A", "B"}}, proj, quietReporter{}, exc, quietResumer{}, now),
		Disputes: dispute.New(dispute.Config{}, dispute.NewMemory(), proj, exc, bus, now),
		Settle:   settlement.New(settlement.Config{}, cycles, objectstore.Dir{Root: t.TempDir()}, bus, now),
		Notify:   notify.New(notify.Config{}, quietDeliverer{}, bus, now),
	}
	cs := httptest.NewServer(console.Handler())
	t.Cleanup(cs.Close)
	b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: "T-D", Seq: 1, To: openupiv1.TxnState_TXN_STATE_DEEMED, At: timestamppb.New(t0),
		RemitterBank: "bank-a", BeneficiaryBank: "bank-b", Amount: &openupiv1.Amount{MinorUnits: 9_900, Currency: "INR"}})
	proj.Handle(context.Background(), eventbus.Message{Value: b})

	// The fake Messages API: first asks for explain_transaction, then answers
	// from the tool result it was given.
	var turn int
	var toolResultSeen string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string
				Content []map[string]any
			}
		}
		json.NewDecoder(r.Body).Decode(&req)
		turn++
		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","model":"x","stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":5},
				"content":[{"type":"tool_use","id":"tu1","name":"explain_transaction","input":{"id":"T-D"}}]}`))
			return
		}
		last := req.Messages[len(req.Messages)-1]
		toolResultSeen = fmt.Sprint(last.Content[0]["content"])
		w.Write([]byte(`{"id":"m2","type":"message","role":"assistant","model":"x","stop_reason":"end_turn","usage":{"input_tokens":9,"output_tokens":3},
			"content":[{"type":"text","text":"It is deemed; do not pay again."}]}`))
	}))
	t.Cleanup(api.Close)
	mdl, err := anthropicadapter.New(anthropicadapter.Config{APIKey: "k", BaseURL: api.URL})
	if err != nil {
		t.Fatal(err)
	}

	reg := tools.NewRegistry()
	for _, tl := range tools.Standard(tools.HTTPConsole{BaseURL: cs.URL, Token: "read"}) {
		reg.Register(tl)
	}
	pol, _ := policy.New(policy.File{Agents: []policy.AgentConfig{{ID: "txn-explainer", TokenSHA256: policy.HashToken("agent"), Level: policy.L1,
		Tools: []string{"explain_transaction", "ask"}}}})
	aud := &audit.Memory{}
	srv := &mcp.Server{Tools: reg, Policy: pol, Audit: aud}
	ask := httptest.NewServer(&mcp.AskHandler{Server: srv, Model: mdl})
	t.Cleanup(ask.Close)

	req, _ := http.NewRequest("POST", ask.URL, strings.NewReader(`{"question":"What is going on with T-D?"}`))
	req.Header.Set("Authorization", "Bearer agent")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Answer    string
		Steps     int
		ToolCalls []string
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 || out.Answer != "It is deemed; do not pay again." || out.Steps != 2 || len(out.ToolCalls) != 1 {
		t.Fatalf("%d %+v", resp.StatusCode, out)
	}
	if !strings.Contains(toolResultSeen, "DEEMED") || !strings.Contains(toolResultSeen, "bank-a") || !strings.Contains(toolResultSeen, "Do not pay again") {
		t.Fatalf("the model was not given the console's data: %s", toolResultSeen)
	}
	if len(aud.Recs) != 2 || aud.Recs[0].Tool != "ask" || aud.Recs[1].Tool != "explain_transaction" || aud.Recs[1].Outcome != "ok" {
		t.Fatalf("%+v", aud.Recs)
	}
}
