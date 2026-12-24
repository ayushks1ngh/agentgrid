package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var t0 = time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)

type noResumer struct{}

func (noResumer) Resume(context.Context, string) error { return nil }

type noReporter struct{}

func (noReporter) Report(context.Context, string, time.Time, time.Time) ([]reconciliation.BankEntry, error) {
	return nil, nil
}

type noDeliverer struct{}

func (noDeliverer) Deliver(context.Context, string, *openupiv1.NotifyStatusRequest) error { return nil }

func newConsole(t *testing.T) (*Console, *httptest.Server) {
	t.Helper()
	bus := eventbus.NewMemory()
	proj := reconciliation.NewProjection()
	exc := reconciliation.NewMemoryStore()
	cycles := settlement.NewMemory()
	now := func() time.Time { return t0.Add(time.Hour) }
	c := &Console{
		Token: "s3cret", Proj: proj, Exceptions: exc, Cycles: cycles, Now: now,
		Recon:    reconciliation.New(reconciliation.Config{Banks: []string{"A", "B"}}, proj, noReporter{}, exc, noResumer{}, now),
		Disputes: dispute.New(dispute.Config{}, dispute.NewMemory(), proj, exc, bus, now),
		Settle:   settlement.New(settlement.Config{}, cycles, objectstore.Dir{Root: t.TempDir()}, bus, now),
		Notify:   notify.New(notify.Config{}, noDeliverer{}, bus, now),
	}
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return c, srv
}

func addTxn(c *Console, id string, st openupiv1.TxnState, amt int64) {
	b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: id, Seq: 1, To: st, At: timestamppb.New(t0), RemitterBank: "A", BeneficiaryBank: "B",
		Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"}})
	c.Proj.Handle(context.Background(), eventbus.Message{Value: b})
}

func call(t *testing.T, srv *httptest.Server, method, path, user string, body any, token string) (int, map[string]any) {
	t.Helper()
	var rd *strings.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	} else {
		rd = strings.NewReader("")
	}
	req, _ := http.NewRequest(method, srv.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if user != "" {
		req.Header.Set("X-Admin-User", user)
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

func TestTheAPIRefusesRequestsWithoutTheToken(t *testing.T) {
	_, srv := newConsole(t)
	for _, tok := range []string{"", "wrong"} {
		if code, _ := call(t, srv, "GET", "/api/overview", "", nil, tok); code != http.StatusUnauthorized {
			t.Fatalf("token %q: got %d", tok, code)
		}
	}
	if code, _ := call(t, srv, "GET", "/api/overview", "", nil, "s3cret"); code != http.StatusOK {
		t.Fatalf("got %d", code)
	}
}

func TestAConsoleWithNoTokenConfiguredRefusesEveryone(t *testing.T) {
	c, srv := newConsole(t)
	c.Token = ""
	if code, _ := call(t, srv, "GET", "/api/overview", "", nil, ""); code != http.StatusUnauthorized {
		t.Fatalf("got %d", code)
	}
}

func TestChangesNeedANamedUser(t *testing.T) {
	_, srv := newConsole(t)
	if code, _ := call(t, srv, "POST", "/api/settlement/close", "", nil, "s3cret"); code != http.StatusBadRequest {
		t.Fatalf("got %d", code)
	}
}

func TestThePageLoadsWithoutAToken(t *testing.T) {
	_, srv := newConsole(t)
	resp, err := http.Get(srv.URL + "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
}

func TestOverviewAndTransactionList(t *testing.T) {
	c, srv := newConsole(t)
	addTxn(c, "t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	addTxn(c, "t2", openupiv1.TxnState_TXN_STATE_DEEMED, 700)
	_, o := call(t, srv, "GET", "/api/overview", "", nil, "s3cret")
	if o["txns"].(float64) != 2 {
		t.Fatalf("%v", o)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/txns?state="+openupiv1.TxnState_TXN_STATE_DEEMED.String(), nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, _ := http.DefaultClient.Do(req)
	var list []map[string]any
	json.NewDecoder(resp.Body).Decode(&list)
	if len(list) != 1 || list[0]["TxnID"] != "t2" {
		t.Fatalf("%v", list)
	}
	if code, _ := call(t, srv, "GET", "/api/txns/nope", "", nil, "s3cret"); code != http.StatusNotFound {
		t.Fatalf("got %d", code)
	}
}

func TestDisputeLifecycleThroughTheAPIKeepsMakerChecker(t *testing.T) {
	c, srv := newConsole(t)
	addTxn(c, "t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	code, d := call(t, srv, "POST", "/api/disputes", "maker", map[string]string{"txnId": "t1", "reason": "OTHER"}, "s3cret")
	if code != 200 {
		t.Fatalf("raise: %d %v", code, d)
	}
	id := d["ID"].(string)
	if code, _ := call(t, srv, "POST", "/api/disputes/"+id+"/triage", "maker", nil, "s3cret"); code != 200 {
		t.Fatalf("triage: %d", code)
	}
	// The person who raised it cannot decide it.
	if code, _ := call(t, srv, "POST", "/api/disputes/"+id+"/decide", "maker", map[string]string{"outcome": "REJECT"}, "s3cret"); code != http.StatusConflict {
		t.Fatalf("same person: got %d", code)
	}
	if code, out := call(t, srv, "POST", "/api/disputes/"+id+"/decide", "checker", map[string]string{"outcome": "REJECT", "note": "no case"}, "s3cret"); code != 200 || out["Status"] != "REJECTED" {
		t.Fatalf("decide: %d %v", code, out)
	}
	if code, _ := call(t, srv, "GET", "/api/disputes/nope", "", nil, "s3cret"); code != http.StatusNotFound {
		t.Fatalf("got %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/disputes", "maker", map[string]string{"txnId": "ghost", "reason": "OTHER"}, "s3cret"); code != http.StatusNotFound {
		t.Fatalf("unknown txn: got %d", code)
	}
}

func TestReconcileAndCloseRun(t *testing.T) {
	c, srv := newConsole(t)
	addTxn(c, "t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	if code, _ := call(t, srv, "POST", "/api/reconcile", "ops", nil, "s3cret"); code != 200 {
		t.Fatalf("reconcile: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/settlement/close", "ops", nil, "s3cret"); code != 200 {
		t.Fatalf("close: %d", code)
	}
}

// The read-only token reads and nothing else: it is the credential the agent plane holds.
func TestReadTokenCannotChangeAnything(t *testing.T) {
	c, srv := newConsole(t)
	c.ReadToken = "read-only"
	addTxn(c, "T1", openupiv1.TxnState_TXN_STATE_SUCCESS, 100)

	if code, _ := call(t, srv, "GET", "/api/txns/T1", "", nil, "read-only"); code != 200 {
		t.Fatalf("read with the read token: %d", code)
	}
	for _, p := range []struct{ method, path string }{
		{"POST", "/api/reconcile"}, {"POST", "/api/settlement/close"}, {"POST", "/api/exceptions/auto-resolve"},
		{"POST", "/api/disputes"}, {"POST", "/api/disputes/D1/decide"}, {"POST", "/api/risk/backtest"},
	} {
		if code, _ := call(t, srv, p.method, p.path, "ops1", map[string]string{}, "read-only"); code != 401 {
			t.Errorf("%s %s with the read token: %d", p.method, p.path, code)
		}
	}
	if code, _ := call(t, srv, "GET", "/api/txns/T1", "", nil, "wrong"); code != 401 {
		t.Fatal(code)
	}
	// With no read token configured, an empty credential must not match an empty token.
	c.ReadToken = ""
	if code, _ := call(t, srv, "GET", "/api/txns/T1", "", nil, ""); code != 401 {
		t.Fatalf("empty: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/api/txns/T1", "", nil, "s3cret"); code != 200 {
		t.Fatalf("full token: %d", code)
	}
}

func TestStepsEndpoint(t *testing.T) {
	c, srv := newConsole(t)
	addTxn(c, "T1", openupiv1.TxnState_TXN_STATE_SUCCESS, 100)
	code, _ := call(t, srv, "GET", "/api/txns/T1/steps", "", nil, "s3cret")
	if code != 200 {
		t.Fatal(code)
	}
	if code, _ := call(t, srv, "GET", "/api/txns/nope/steps", "", nil, "s3cret"); code != 404 {
		t.Fatal(code)
	}
	if code, _ := call(t, srv, "GET", "/api/txns/T1/steps", "", nil, ""); code != 401 {
		t.Fatal(code)
	}
}

// ADR-093: a payment an AI agent asked for shows its agent, and the list can show only those.
func TestTheConsoleShowsWhichAgentAskedForAPayment(t *testing.T) {
	c, srv := newConsole(t)
	addTxn(c, "t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: "t2", Seq: 1, To: openupiv1.TxnState_TXN_STATE_SUCCESS, At: timestamppb.New(t0), AgentId: "agt_grocery",
		Amount: &openupiv1.Amount{MinorUnits: 4000, Currency: "INR"}})
	c.Proj.Handle(context.Background(), eventbus.Message{Value: b})
	get := func(path string) []map[string]any {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer s3cret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var list []map[string]any
		json.NewDecoder(resp.Body).Decode(&list)
		return list
	}
	if all := get("/api/txns"); len(all) != 2 {
		t.Fatalf("all: %v", all)
	}
	only := get("/api/txns?agent=only")
	if len(only) != 1 || only[0]["TxnID"] != "t2" || only[0]["Agent"] != "agt_grocery" {
		t.Fatalf("agent payments: %v", only)
	}
	if _, one := call(t, srv, "GET", "/api/txns/t1", "", nil, "s3cret"); one["Agent"] != nil {
		t.Fatalf("an ordinary payment names an agent: %v", one)
	}
}
