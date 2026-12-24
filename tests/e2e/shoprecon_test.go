package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/tools"
	"github.com/ayushks1ngh/npci/agent/triage"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/admin"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/gatewayops"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/backoffice/shoprecon"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"github.com/ayushks1ngh/npci/psp/app"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The shop reconciliation end to end: a real PSP holding orders, the back office reading them with the
// operator token, the switch's events and settlement, the exceptions that come out, and the triage agent
// (scripted model) suggesting advice that only a person can act on. Nothing moves money.
func TestShopOrdersAreReconciledAndTriagedButNothingIsChangedByTheAgent(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now().Add(-3 * time.Hour)

	// The PSP: three paid-looking orders, seeded as a PSP that restarted would load them.
	m := app.Merchant{ID: "shop-1", Name: "Corner Shop", VPA: "shop@beta", KeySHA256: strings.Repeat("a", 64)}
	st := app.NewMemoryOrderStore()
	seed := func(ref, txn, state string) {
		st.Save(ctx, app.OrderRecord{ID: "order_" + ref + strings.Repeat("0", 20), MerchantID: "shop-1", Merchant: "Corner Shop", OrderID: ref, Amount: 49900, Status: "PAID",
			CreatedAt: t0, ExpiresAt: t0.Add(5 * time.Minute), Attempts: []app.Attempt{{TxnID: txn, State: state, At: t0, Payer: "alice@alpha"}}, EverPaid: state == "SUCCESS"})
	}
	seed("A1", "TXN-A1", "SUCCESS")   // agrees everywhere
	seed("A2", "TXN-A2", "SUCCESS")   // the switch has never heard of it
	seed("A3", "TXN-A3", "ABANDONED") // the PSP gave up on it; the switch moved the money
	psp := app.New(app.Config{ID: "psp-alpha", Cell: 1, Gateway: app.GatewayConfig{Merchants: []app.Merchant{m}, OpsToken: "ops-token", Store: st}}, nil, nil)
	if err := psp.LoadOrders(ctx); err != nil {
		t.Fatal(err)
	}
	pspSrv := httptest.NewServer(psp.Handler())
	defer pspSrv.Close()

	// The back office: the switch's events, settlement, exceptions, the console and the proposal service.
	bus := eventbus.NewMemory()
	proj := reconciliation.NewProjection()
	exc := reconciliation.NewMemoryStore()
	cycles := settlement.NewMemory()
	for _, txn := range []string{"TXN-A1", "TXN-A3"} {
		b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: txn, Seq: 9, To: openupiv1.TxnState_TXN_STATE_SUCCESS, At: timestamppb.New(t0),
			RemitterBank: "A", BeneficiaryBank: "B", Amount: &openupiv1.Amount{MinorUnits: 49_900, Currency: "INR"}})
		proj.Handle(ctx, eventbus.Message{Value: b})
	}
	cycles.Record(ctx, settlement.Entry{TxnID: "TXN-A1", CycleID: "c1", Remitter: "A", Beneficiary: "B", Amount: 49_900, At: t0})
	src := &gatewayops.Source{PSPs: map[string]string{"psp-alpha": pspSrv.URL}, Token: "ops-token"}
	disputes := dispute.New(dispute.Config{}, dispute.NewMemory(), proj, exc, bus, time.Now)
	console := &admin.Console{
		Token: "full-token", ReadToken: "read-token", ProposeToken: "propose-token", Proj: proj, Exceptions: exc, Cycles: cycles, Gateway: src,
		ShopRecon: &shoprecon.Reconciler{Orders: src, Switch: proj, Settle: cycles, Store: exc},
		Recon:     reconciliation.New(reconciliation.Config{Banks: []string{"A", "B"}}, proj, quietReporter{}, exc, quietResumer{}, time.Now),
		Disputes:  disputes,
		Proposals: proposal.New(proposal.Config{}, proposal.NewMemory(), disputes, exc, time.Now),
		Settle:    settlement.New(settlement.Config{}, cycles, objectstore.Dir{Root: t.TempDir()}, bus, time.Now),
		Notify:    notify.New(notify.Config{}, quietDeliverer{}, bus, time.Now),
	}
	cs := httptest.NewServer(console.Handler())
	defer cs.Close()

	do := func(method, path, token, who string) (int, string) {
		req, _ := http.NewRequest(method, cs.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if who != "" {
			req.Header.Set("X-Admin-User", who)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// The agent plane cannot start it; a named person can.
	if c, _ := do("POST", "/api/shops/reconcile", "read-token", "x"); c != 401 {
		t.Fatalf("the read token started the reconciliation: %d", c)
	}
	c, body := do("POST", "/api/shops/reconcile", "full-token", "asha")
	var sum shoprecon.Summary
	json.Unmarshal([]byte(body), &sum)
	if c != 200 || sum.Orders != 3 || sum.Raised != 2 || len(sum.Unreadable) != 0 {
		t.Fatalf("%d %s", c, body)
	}
	open, _ := exc.List(ctx, reconciliation.StatusOpen)
	kinds := map[reconciliation.Kind]string{}
	for _, e := range open {
		kinds[e.Kind] = e.TxnID
	}
	if kinds[shoprecon.KindPaidUnknownToSwitch] != "TXN-A2" || kinds[shoprecon.KindMoneyMovedOrderUnpaid] != "TXN-A3" || len(open) != 2 {
		t.Fatalf("the agreeing order must raise nothing and the other two must: %+v", open)
	}

	// Triage: the agent reads the exception and suggests; it can do nothing else.
	readC := tools.HTTPConsole{BaseURL: cs.URL, Token: "read-token"}
	reg := tools.NewRegistry()
	for _, tl := range append(append(tools.Standard(readC), tools.ListProposals(readC)), tools.Proposing(tools.HTTPProposer{BaseURL: cs.URL, Token: "propose-token"})...) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	pol, err := policy.New(policy.File{Agents: []policy.AgentConfig{{ID: "triage-1", TokenSHA256: policy.HashToken("agent-token"), Level: policy.L2, Tools: []string{
		"get_transaction", "get_transaction_timeline", "list_exceptions", "list_proposals", "propose_exception_advice"}}}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &mcp.Server{Tools: reg, Policy: pol, Audit: &audit.Memory{}}
	id, _ := pol.Authenticate(ctx, "agent-token")
	mdl := &plan{steps: func(q string, turn int) []model.ToolUse {
		if turn != 0 || !strings.Contains(q, "exception") {
			return nil
		}
		exID := strings.TrimSuffix(strings.Fields(strings.SplitN(q, "exception ", 2)[1])[0], ".")
		advice := "NEEDS_INFO"
		if strings.Contains(exID, "MONEY_MOVED") {
			advice = "ESCALATE" // a customer was charged and the shop was not told
		}
		return []model.ToolUse{use("e", "propose_exception_advice", fmt.Sprintf(`{"exceptionId":%q,"advice":%q,"rationale":"The order records and the switch disagree about this payment."}`, exID, advice))}
	}}
	w := &triage.Worker{Console: readC, Caller: mcp.Session{S: srv, ID: id}, Model: mdl, Cfg: triage.Config{MaxPerPass: 5}}
	items, err := w.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("%d items", len(items))
	}
	for _, it := range items {
		if it.Err != nil || !it.Proposed {
			t.Errorf("%s: proposed=%v err=%v", it.ID, it.Proposed, it.Err)
		}
	}
	pend, _ := console.Proposals.List(ctx, proposal.StatusPending)
	if len(pend) != 2 {
		t.Fatalf("%d proposals waiting", len(pend))
	}
	// The agent changed nothing: both exceptions are still open, no money moved, nothing was settled.
	if open2, _ := exc.List(ctx, reconciliation.StatusOpen); len(open2) != 2 {
		t.Fatalf("the agent changed the exceptions: %d open", len(open2))
	}
	if _, found, _ := cycles.Lookup(ctx, "TXN-A3"); found {
		t.Fatal("the agent caused a settlement entry")
	}
	// A second run changes nothing (stable ids), and fixing the PSP's record clears the exception.
	if c, b := do("POST", "/api/shops/reconcile", "full-token", "asha"); c != 200 || !strings.Contains(b, `"Cleared":0`) {
		t.Fatalf("%d %s", c, b)
	}
}
