package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/psp/app"
)

// fakeSwitch answers Pay with whatever reply says and remembers every request.
type fakeSwitch struct {
	openupiv1connect.UnimplementedSwitchServiceHandler
	mu    sync.Mutex
	reply func(n int, req *openupiv1.PayRequest) (*openupiv1.PayResponse, error)
	seen  []*openupiv1.PayRequest
	// status, when set, answers GetTxnStatus (and may return an error, such as not found).
	status func(txn string) (*openupiv1.GetTxnStatusResponse, error)

	// collect scripting
	collects []*openupiv1.CollectRequest
	responds []*openupiv1.RespondCollectRequest
	respond  func(*openupiv1.RespondCollectRequest) *openupiv1.RespondCollectResponse

	// mandate scripting
	mandates []*openupiv1.CreateMandateRequest
	mresp    []*openupiv1.RespondMandateRequest
	execs    []*openupiv1.ExecuteMandateRequest
	revokes  []*openupiv1.RevokeMandateRequest
	mrespond func(*openupiv1.RespondMandateRequest) *openupiv1.RespondMandateResponse
	execute  func(*openupiv1.ExecuteMandateRequest) *openupiv1.ExecuteMandateResponse
}

func (f *fakeSwitch) Pay(_ context.Context, r *connect.Request[openupiv1.PayRequest]) (*connect.Response[openupiv1.PayResponse], error) {
	f.mu.Lock()
	f.seen = append(f.seen, r.Msg)
	n := len(f.seen)
	f.mu.Unlock()
	resp, err := f.reply(n, r.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (f *fakeSwitch) GetTxnStatus(_ context.Context, r *connect.Request[openupiv1.GetTxnStatusRequest]) (*connect.Response[openupiv1.GetTxnStatusResponse], error) {
	f.mu.Lock()
	st := f.status
	f.mu.Unlock()
	if st != nil {
		resp, err := st(r.Msg.GetHeader().GetTxnId())
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(resp), nil
	}
	return connect.NewResponse(&openupiv1.GetTxnStatusResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}), nil
}

func setup(t *testing.T, reply func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error)) (*app.App, *fakeSwitch) {
	t.Helper()
	f := &fakeSwitch{reply: reply}
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(f))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a := app.New(app.Config{ID: "psp-test", Cell: 1, Timeout: 300 * time.Millisecond,
		Users: []app.User{{VPA: "alice@alpha", Name: "Alice"}}},
		openupiv1connect.NewSwitchServiceClient(http.DefaultClient, srv.URL), nil)
	return a, f
}

func ok(*openupiv1.PayRequest) *openupiv1.PayResponse {
	return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}
}

var good = app.Input{From: "alice@alpha", To: "bob@beta", Amount: "250.50", PIN: "1234", Note: "lunch"}

func TestParseAmount(t *testing.T) {
	for in, want := range map[string]int64{"250": 25000, "250.5": 25050, "250.50": 25050, "0.01": 1, ".5": 50, " 7 ": 700} {
		if got, err := app.ParseAmount(in); err != nil || got != want {
			t.Errorf("%q: got %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "abc", "0", "0.00", "-5", "+5", "1.234", "1e3", "1,000", "9999999999999999999999"} {
		if _, err := app.ParseAmount(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestPayReachesTheSwitchWithTheRightMessage(t *testing.T) {
	a, f := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil })
	p, err := a.Pay(context.Background(), good)
	if err != nil {
		t.Fatal(err)
	}
	if p.State != "SUCCESS" || p.Message != "Paid." {
		t.Fatalf("payment: %+v", p)
	}
	r := f.seen[0]
	if r.Amount.MinorUnits != 25050 || r.Amount.Currency != "INR" || r.Header.ParticipantId != "psp-test" ||
		r.Header.TxnId != p.TxnID || string(r.EncryptedPinBlock) != "1234" || r.Note != "lunch" {
		t.Fatalf("request: %+v", r)
	}
}

func TestInvalidInputNeverReachesTheSwitch(t *testing.T) {
	a, f := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil })
	for _, in := range []app.Input{
		{From: "alice@alpha", To: "bob@beta", Amount: "x", PIN: "1"},
		{From: "alice", To: "bob@beta", Amount: "5", PIN: "1"},
		{From: "alice@alpha", To: "bob@beta", Amount: "5"},
	} {
		if _, err := a.Pay(context.Background(), in); err == nil {
			t.Errorf("%+v accepted", in)
		}
	}
	if len(f.seen) != 0 {
		t.Fatalf("%d requests reached the switch", len(f.seen))
	}
}

func TestNoAnswerIsUnknownAndRetryReusesTheSameIds(t *testing.T) {
	a, f := setup(t, func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if n == 1 {
			time.Sleep(600 * time.Millisecond) // longer than the PSP's timeout
		}
		return ok(r), nil
	})
	p, err := a.Pay(context.Background(), good)
	if err != nil {
		t.Fatal(err)
	}
	if p.State != "UNKNOWN" || p.Error == "" || !strings.Contains(p.Message, "cannot pay twice") {
		t.Fatalf("after timeout: %+v", p)
	}
	p2, err := a.Retry(context.Background(), p.TxnID)
	if err != nil || p2.State != "SUCCESS" || p2.Error != "" {
		t.Fatalf("after retry: %+v %v", p2, err)
	}
	if len(f.seen) != 2 || f.seen[0].Header.TxnId != f.seen[1].Header.TxnId || f.seen[0].Header.MsgId != f.seen[1].Header.MsgId {
		t.Fatalf("retry changed the idempotency key: %v / %v", f.seen[0].Header, f.seen[1].Header)
	}
	if len(a.List()) != 1 {
		t.Fatalf("retry created a second payment")
	}
	if _, err := a.Retry(context.Background(), "nope"); err != app.ErrNotFound {
		t.Fatalf("retry unknown: %v", err)
	}
}

func notify(a *app.App, txn string, seq int64, st openupiv1.TxnState) {
	a.NotifyStatus(context.Background(), connect.NewRequest(&openupiv1.NotifyStatusRequest{
		Header: &openupiv1.Header{TxnId: txn}, State: st, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, Seq: seq}))
}

func TestCallbacksOutOfOrderAndDuplicatesAreHarmless(t *testing.T) {
	// The switch never answered; the PSP learns the result by callbacks alone.
	a, _ := setup(t, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return nil, connect.NewError(connect.CodeUnavailable, nil)
	})
	p, _ := a.Pay(context.Background(), good)
	if p.State != "UNKNOWN" {
		t.Fatalf("setup: %+v", p)
	}
	notify(a, p.TxnID, 6, openupiv1.TxnState_TXN_STATE_SUCCESS)
	notify(a, p.TxnID, 3, openupiv1.TxnState_TXN_STATE_DEBIT_HELD) // late and older
	notify(a, p.TxnID, 6, openupiv1.TxnState_TXN_STATE_SUCCESS)    // duplicate
	notify(a, "unknown-txn", 1, openupiv1.TxnState_TXN_STATE_SUCCESS)
	got := a.List()[0]
	if got.State != "SUCCESS" || got.Seq != 6 || got.Message != "Paid." {
		t.Fatalf("after callbacks: %+v", got)
	}
}

func TestLateEarlyCallbackDoesNotReplaceTheSwitchsFinalAnswer(t *testing.T) {
	a, _ := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil })
	p, _ := a.Pay(context.Background(), good) // answered SUCCESS directly, no seq
	notify(a, p.TxnID, 2, openupiv1.TxnState_TXN_STATE_VALIDATED)
	if got := a.List()[0]; got.State != "SUCCESS" {
		t.Fatalf("a late VALIDATED overwrote SUCCESS: %+v", got)
	}
}

func TestRefreshAsksTheSwitch(t *testing.T) {
	a, _ := setup(t, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DEEMED, Code: openupiv1.ResponseCode_RESPONSE_CODE_DEEMED}, nil
	})
	p, _ := a.Pay(context.Background(), good)
	if p.State != "DEEMED" || !strings.Contains(p.Message, "Do not pay again") {
		t.Fatalf("deemed: %+v", p)
	}
	p, err := a.Refresh(context.Background(), p.TxnID)
	if err != nil || p.State != "SUCCESS" {
		t.Fatalf("refresh: %+v %v", p, err)
	}
}

func TestHTTPAPI(t *testing.T) {
	a, _ := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil })
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	post := func(path string, body any) (*http.Response, map[string]any) {
		b, _ := json.Marshal(body)
		resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}
	resp, out := post("/api/payments", good)
	if resp.StatusCode != 200 || out["state"] != "SUCCESS" {
		t.Fatalf("pay: %d %v", resp.StatusCode, out)
	}
	if _, leaked := out["pin"]; leaked || strings.Contains(out["message"].(string), "1234") {
		t.Fatalf("PIN leaked into the response: %v", out)
	}
	if resp, _ := post("/api/payments", app.Input{From: "a@b", To: "c@d", Amount: "-1", PIN: "1"}); resp.StatusCode != 400 {
		t.Fatalf("bad amount: %d", resp.StatusCode)
	}
	if resp, _ := post("/api/payments/nope/retry", nil); resp.StatusCode != 404 {
		t.Fatalf("retry unknown: %d", resp.StatusCode)
	}
	list, _ := http.Get(srv.URL + "/api/payments")
	var ps []map[string]any
	json.NewDecoder(list.Body).Decode(&ps)
	list.Body.Close()
	if len(ps) != 1 {
		t.Fatalf("list: %v", ps)
	}
	page, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	if page.StatusCode != 200 {
		t.Fatalf("page: %d", page.StatusCode)
	}
}

// The people-facing handler serves the page and the API and none of the protocol.
func TestUIHandlerServesThePageAndTheAPIButNotTheCallbackService(t *testing.T) {
	a, _ := setup(t, nil)
	srv := httptest.NewServer(a.UIHandler())
	defer srv.Close()
	for path, want := range map[string]int{"/api/config": 200, "/": 200, "/openupi.v1.PspCallbackService/NotifyStatus": 404, "/openupi.v1.Anything": 404} {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if path == "/api/config" || path == "/" {
			resp, _ = http.Get(srv.URL + path)
			resp.Body.Close()
		}
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}
	full := httptest.NewServer(a.Handler())
	defer full.Close()
	resp, _ := http.Post(full.URL+"/openupi.v1.PspCallbackService/NotifyStatus", "application/json", strings.NewReader("{}"))
	resp.Body.Close()
	if resp.StatusCode == 404 {
		t.Fatal("the full handler should serve the callback service")
	}
}

func TestThePagesAreServed(t *testing.T) {
	a, _ := setup(t, nil)
	srv := httptest.NewServer(a.UIHandler())
	defer srv.Close()
	for path, must := range map[string]string{"/app": `id="mform"`, "/merchant": `id="oform"`, "/merchant.html": `id="oform"`} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), must) {
			t.Errorf("%s: %d, missing %s", path, resp.StatusCode, must)
		}
	}
}

func (f *fakeSwitch) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.seen) }
