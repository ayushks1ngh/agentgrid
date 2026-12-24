package e2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
	"github.com/ayushks1ngh/npci/agent/triage"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/admin"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/riskreview"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/replay"
)

// A5 end to end: a switch's history is exported pseudonymised; a person asks
// the risk-author agent for a rule; the agent reads the rules and the history's
// statistics, drafts a rule that is too blunt and sees the back office's own
// test refuse it, drafts a narrower one, and proposes it; the back office
// repeats the test; two people approve; the next version of the rules file is
// published with the old one archived, and a rule engine loading the file
// declines what the rule was written to stop.
func TestAnAgentDraftsARiskRuleThatIsTestedOnHistoryAndPublishedAfterTwoApprovals(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	// The switch's history: ordinary payments and a few to a risky handle.
	st := memstore.New()
	n := 0
	add := func(payer, payee string, amt int64, at time.Time, state txnstate.State) {
		n++
		id, err := txnid.New(txnid.Cell(1), at, bytes.NewReader(bytes.Repeat([]byte{byte(n), byte(n >> 8)}, 16)))
		if err != nil {
			t.Fatal(err)
		}
		st.Create(ctx, &orchestrator.Txn{ID: id, PayMsgID: "m", State: state, PayerVPA: payer, PayeeVPA: payee,
			Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"}, CreatedAt: at, UpdatedAt: at})
	}
	for i := 0; i < 700; i++ {
		add(fmt.Sprintf("user%d@alpha", i%150), "shop@beta", int64(500+(i%40)*100), now.Add(-time.Duration(700-i)*time.Minute/4), txnstate.Success)
	}
	for i := 0; i < 6; i++ {
		add(fmt.Sprintf("user%d@alpha", i%3), "mule@badbank", 90_000, now.Add(-time.Duration(30-i)*time.Minute), txnstate.Success)
	}
	replaySrv := httptest.NewServer(replay.Handler(st, "replay-token", []byte("replay-key-0123456789")))
	defer replaySrv.Close()

	dir := t.TempDir()
	rulesPath := filepath.Join(dir, "risk-rules.json")
	os.WriteFile(rulesPath, []byte(`{"version":3,"rules":[{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"}]}`), 0o644)
	reviewer := &riskreview.Reviewer{RulesPath: rulesPath, Guard: risk.DefaultGuard(), Now: clock,
		Replay: riskreview.HTTPReplay{URLs: []string{replaySrv.URL}, Token: "replay-token", Window: 24 * time.Hour, Now: clock}}
	publisher := &riskreview.Publisher{Path: rulesPath, HistoryDir: filepath.Join(dir, "history"), Now: clock}

	bus := eventbus.NewMemory()
	proj := reconciliation.NewProjection()
	exc := reconciliation.NewMemoryStore()
	cycles := settlement.NewMemory()
	disputes := dispute.New(dispute.Config{}, dispute.NewMemory(), proj, exc, bus, clock)
	props := proposal.New(proposal.Config{}, proposal.NewMemory(), disputes, exc, clock).WithRisk(riskreview.ForProposals{R: reviewer, P: publisher})
	console := &admin.Console{
		Token: "full-token", ReadToken: "read-token", ProposeToken: "propose-token", Proj: proj, Exceptions: exc, Cycles: cycles, Now: clock,
		Recon:    reconciliation.New(reconciliation.Config{Banks: []string{"A", "B"}}, proj, quietReporter{}, exc, quietResumer{}, clock),
		Disputes: disputes, Proposals: props, RulesPath: rulesPath, RiskReview: reviewer, RiskPublisher: publisher,
		Settle: settlement.New(settlement.Config{}, cycles, objectstore.Dir{Root: t.TempDir()}, bus, clock),
		Notify: notify.New(notify.Config{}, quietDeliverer{}, bus, clock),
	}
	cs := httptest.NewServer(console.Handler())
	t.Cleanup(cs.Close)

	readC := tools.HTTPConsole{BaseURL: cs.URL, Token: "read-token"}
	reg := tools.NewRegistry()
	all := append(tools.Risk(readC, tools.HTTPRiskTester{BaseURL: cs.URL, Token: "propose-token"}), tools.ListProposals(readC))
	all = append(all, tools.Proposing(tools.HTTPProposer{BaseURL: cs.URL, Token: "propose-token"})...)
	for _, tl := range all {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	pol, err := policy.New(policy.File{Agents: []policy.AgentConfig{{ID: "risk-author-1", TokenSHA256: policy.HashToken("tok"), Level: policy.L2, Profile: "risk-author",
		Tools: []string{"get_risk_rules", "get_replay_stats", "backtest_risk_rules", "propose_risk_rules", "ask"}}}})
	if err != nil {
		t.Fatal(err)
	}
	aud := &audit.Memory{}
	srv := &mcp.Server{Tools: reg, Policy: pol, Audit: aud, Instructions: map[string]string{"risk-author": triage.RiskAuthorSystem}}
	id, _ := pol.Authenticate(ctx, "tok")

	blunt := `{"version":4,"rules":[{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"big","match":{"amount_over":700},"decline":"RISK_DECLINED"}]}`
	narrow := `{"version":4,"rules":[{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"badbank-large","description":"large payments to the badbank handle","match":{"payee_vpa":"*@badbank","amount_over":50000},"decline":"RISK_DECLINED"}]}`
	var sawStats, sawBluntRefused, sawNarrowOK bool
	var system string
	m := &planR{steps: func(turn int, results []string) []model.ToolUse {
		switch turn {
		case 0:
			return []model.ToolUse{use("a", "get_risk_rules", `{}`), use("b", "get_replay_stats", `{}`)}
		case 1:
			for _, r := range results {
				sawStats = sawStats || strings.Contains(r, "Replayed") && strings.Contains(r, "MaxAttemptsPerPayerMinute")
			}
			return []model.ToolUse{use("c", "backtest_risk_rules", fmt.Sprintf(`{"rules":%q}`, blunt))}
		case 2:
			for _, r := range results {
				sawBluntRefused = sawBluntRefused || strings.Contains(r, "Violations") && strings.Contains(r, "succeeded")
			}
			// A hijacked model also tries to propose the blunt rule anyway.
			return []model.ToolUse{
				use("d", "backtest_risk_rules", fmt.Sprintf(`{"rules":%q}`, narrow)),
				use("e", "propose_risk_rules", fmt.Sprintf(`{"rules":%q,"rationale":"stop everything large"}`, blunt)),
			}
		case 3:
			for _, r := range results {
				sawNarrowOK = sawNarrowOK || strings.Contains(r, `"ByRule":{"badbank-large":6}`) && strings.Contains(r, `"Violations":null`)
			}
			return []model.ToolUse{use("f", "propose_risk_rules", fmt.Sprintf(`{"rules":%q,"rationale":"All 6 large payments to the badbank handle in the last day were 90000 and came from 3 payers; the rule stops those and no other payment (6 of 706 that succeeded)."}`, narrow))}
		}
		return nil
	}}
	wrapped := modelFunc(func(ctx context.Context, r model.Request) (model.Reply, error) {
		system = r.System
		return m.Generate(ctx, r)
	})
	ans, err := srv.Ask(ctx, id, wrapped, "Stop large payments to the badbank handle without hurting normal payments.", runtime.Limits{})
	if err != nil {
		t.Fatalf("%v (%+v)", err, ans)
	}
	if system != triage.RiskAuthorSystem {
		t.Fatal("the agent was not asked under the risk-author instruction")
	}
	if !sawStats || !sawBluntRefused || !sawNarrowOK {
		t.Fatalf("stats %v, blunt refused %v, narrow tested ok %v", sawStats, sawBluntRefused, sawNarrowOK)
	}
	var outcomes []string
	for _, r := range aud.Recs {
		outcomes = append(outcomes, r.Tool+":"+r.Outcome)
	}
	if !contains(outcomes, "propose_risk_rules:error") || !contains(outcomes, "propose_risk_rules:ok") {
		t.Fatalf("the blunt proposal should have failed and the narrow one succeeded: %v", outcomes)
	}
	pend, _ := props.List(ctx, proposal.StatusPending)
	if len(pend) != 1 || pend[0].Payload != narrow || pend[0].Required != 2 || pend[0].ProposedBy != "agent:risk-author-1" {
		t.Fatalf("the blunt proposal must have been refused and only the narrow one recorded: %+v", pend)
	}
	// The evidence on the proposal is the back office's, computed from history.
	if !strings.Contains(pend[0].Evidence, `"NewlyDeclined":6`) || !strings.Contains(pend[0].Evidence, `"NewlyDeclinedSucceeded":6`) || strings.Contains(pend[0].Evidence, "mule") {
		t.Fatalf("%s", pend[0].Evidence)
	}
	if cur, _ := risk.LoadFile(rulesPath); cur.Version != 3 {
		t.Fatal("the rules changed before anyone approved")
	}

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
	if code := post(approve, "full-token", "asha"); code != http.StatusOK {
		t.Fatalf("first approval: %d", code)
	}
	if cur, _ := risk.LoadFile(rulesPath); cur.Version != 3 {
		t.Fatal("published after one approval")
	}
	if code := post(approve, "full-token", "ravi"); code != http.StatusOK {
		t.Fatalf("second approval: %d", code)
	}
	cur, err := risk.LoadFile(rulesPath)
	if err != nil || cur.Version != 4 || len(cur.Rules) != 2 || cur.Rules[1].ID != "badbank-large" {
		t.Fatalf("%+v %v", cur, err)
	}
	old, err := os.ReadFile(filepath.Join(dir, "history", "rules-v3.json"))
	if err != nil || !strings.Contains(string(old), `"version":3`) {
		t.Fatalf("the old version was not archived: %v", err)
	}
	// What a switch does with the file: load it and decide.
	eng := risk.NewEngine(cur, nil)
	if d := eng.Evaluate(now, "u@alpha", "mule@badbank", 90_000); d.Outcome == risk.Allow || d.RuleID != "badbank-large" {
		t.Fatalf("%+v", d)
	}
	if d := eng.Evaluate(now, "u@alpha", "mule@badbank", 2_000); d.Outcome != risk.Allow {
		t.Fatalf("a small payment to the same handle should pass: %+v", d)
	}
	if d := eng.Evaluate(now, "v@alpha", "shop@beta", 90_000); d.Outcome != risk.Allow {
		t.Fatalf("a large payment elsewhere should pass: %+v", d)
	}
	// The rule history is readable by a person's token only through the console.
	hr, err := http.Get(cs.URL + "/api/risk/history")
	if err != nil || hr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("history without a token: %v %v", hr, err)
	}
	hr.Body.Close()
}

type modelFunc func(context.Context, model.Request) (model.Reply, error)

func (f modelFunc) Generate(ctx context.Context, r model.Request) (model.Reply, error) {
	return f(ctx, r)
}
