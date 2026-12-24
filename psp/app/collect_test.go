package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Expiries in these tests are relative to the real clock: the app under test uses it, so a fixed instant would one day be in the past.

func (f *fakeSwitch) Collect(_ context.Context, r *connect.Request[openupiv1.CollectRequest]) (*connect.Response[openupiv1.CollectResponse], error) {
	f.mu.Lock()
	f.collects = append(f.collects, r.Msg)
	f.mu.Unlock()
	return connect.NewResponse(&openupiv1.CollectResponse{
		Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: openupiv1.CollectState_COLLECT_STATE_PENDING,
		ExpiresAt: timestamppb.New(time.Now().Add(30 * time.Minute)),
	}), nil
}

func (f *fakeSwitch) RespondCollect(_ context.Context, r *connect.Request[openupiv1.RespondCollectRequest]) (*connect.Response[openupiv1.RespondCollectResponse], error) {
	f.mu.Lock()
	f.responds = append(f.responds, r.Msg)
	f.mu.Unlock()
	return connect.NewResponse(f.respond(r.Msg)), nil
}

func (f *fakeSwitch) GetCollectStatus(context.Context, *connect.Request[openupiv1.GetCollectStatusRequest]) (*connect.Response[openupiv1.GetCollectStatusResponse], error) {
	return connect.NewResponse(&openupiv1.GetCollectStatusResponse{
		State: openupiv1.CollectState_COLLECT_STATE_APPROVED, PaymentTxnId: "pay1", PaymentState: openupiv1.TxnState_TXN_STATE_SUCCESS,
	}), nil
}

func approved() *openupiv1.RespondCollectResponse {
	return &openupiv1.RespondCollectResponse{State: openupiv1.CollectState_COLLECT_STATE_APPROVED, PaymentTxnId: "pay1",
		PaymentState: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}
}

func notifyCollect(a *app.App, id string) {
	a.NotifyCollect(context.Background(), connect.NewRequest(&openupiv1.NotifyCollectRequest{
		Header: &openupiv1.Header{TxnId: id, MsgId: "n1"}, PayerVpa: "alice@alpha", PayeeVpa: "bob@beta",
		Amount: &openupiv1.Amount{MinorUnits: 10000, Currency: "INR"}, Note: "dinner", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	}))
}

func collectSetup(t *testing.T, respond func(*openupiv1.RespondCollectRequest) *openupiv1.RespondCollectResponse) (*app.App, *fakeSwitch) {
	t.Helper()
	a, f := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil })
	f.respond = respond
	return a, f
}

var ask = app.CollectInput{Payee: "bob@beta", Payer: "alice@alpha", Amount: "100", Note: "dinner", TTL: 1800}

func TestRequestMoneyReachesTheSwitchAndShowsPending(t *testing.T) {
	a, f := collectSetup(t, nil)
	it, err := a.RequestMoney(context.Background(), ask)
	if err != nil {
		t.Fatal(err)
	}
	if it.State != "PENDING" || it.Direction != "outgoing" || !strings.Contains(it.Message, "Waiting for alice@alpha") {
		t.Fatalf("item: %+v", it)
	}
	r := f.collects[0]
	if r.PayerVpa != "alice@alpha" || r.PayeeVpa != "bob@beta" || r.Amount.MinorUnits != 10000 || r.TtlSeconds != 1800 ||
		r.Header.TxnId != it.ID || r.Header.ParticipantId != "psp-test" {
		t.Fatalf("request: %+v", r)
	}
}

func TestBadRequestsNeverReachTheSwitch(t *testing.T) {
	a, f := collectSetup(t, nil)
	for _, in := range []app.CollectInput{
		{Payee: "bob@beta", Payer: "bob@beta", Amount: "5"},
		{Payee: "bob", Payer: "alice@alpha", Amount: "5"},
		{Payee: "bob@beta", Payer: "alice@alpha", Amount: "zero"},
	} {
		if _, err := a.RequestMoney(context.Background(), in); err == nil {
			t.Errorf("%+v accepted", in)
		}
	}
	if len(f.collects) != 0 {
		t.Fatalf("%d requests reached the switch", len(f.collects))
	}
}

// One PSP serves both people, so the requester's copy and the payer's copy
// share a collect id. Both must exist side by side (this failed in the demo).
func TestOnePSPHoldsBothSidesOfTheSameRequest(t *testing.T) {
	a, _ := collectSetup(t, nil)
	it, _ := a.RequestMoney(context.Background(), ask)
	notifyCollect(a, it.ID)
	notifyCollect(a, it.ID) // delivered twice by the switch's retry: still one copy
	items := a.ListCollects()
	if len(items) != 2 {
		t.Fatalf("want an outgoing and an incoming copy, got %+v", items)
	}
	dirs := map[string]bool{}
	for _, c := range items {
		dirs[c.Direction] = true
		if c.ID != it.ID || c.Key == "" {
			t.Fatalf("item: %+v", c)
		}
	}
	if !dirs["incoming"] || !dirs["outgoing"] || items[0].Key == items[1].Key {
		t.Fatalf("sides: %+v", items)
	}
}

func incomingOf(t *testing.T, a *app.App) app.CollectItem {
	t.Helper()
	for _, c := range a.ListCollects() {
		if c.Direction == "incoming" {
			return c
		}
	}
	t.Fatal("no incoming request")
	return app.CollectItem{}
}

func TestApprovingSendsThePINAndShowsPaid(t *testing.T) {
	a, f := collectSetup(t, func(*openupiv1.RespondCollectRequest) *openupiv1.RespondCollectResponse { return approved() })
	it, _ := a.RequestMoney(context.Background(), ask)
	notifyCollect(a, it.ID)
	in := incomingOf(t, a)
	if !strings.Contains(in.Message, "asking you for money") {
		t.Fatalf("incoming message: %q", in.Message)
	}
	got, err := a.RespondToCollect(context.Background(), in.Key, true, "1234")
	if err != nil || got.State != "APPROVED" || got.PaymentState != "SUCCESS" || got.Message != "Approved and paid." {
		t.Fatalf("%+v %v", got, err)
	}
	r := f.responds[0]
	if !r.Approve || string(r.EncryptedPinBlock) != "1234" || r.Header.TxnId != it.ID {
		t.Fatalf("response sent: %+v", r)
	}
	// The requester's own copy catches up by asking the switch.
	var out app.CollectItem
	for _, c := range a.ListCollects() {
		if c.Direction == "outgoing" {
			out, _ = a.RefreshCollect(context.Background(), c.Key)
		}
	}
	if out.State != "APPROVED" || out.PaymentState != "SUCCESS" {
		t.Fatalf("requester copy: %+v", out)
	}
}

func TestAWrongPINLeavesItPendingWithAReason(t *testing.T) {
	a, _ := collectSetup(t, func(*openupiv1.RespondCollectRequest) *openupiv1.RespondCollectResponse {
		return &openupiv1.RespondCollectResponse{State: openupiv1.CollectState_COLLECT_STATE_PENDING, Code: openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN}
	})
	it, _ := a.RequestMoney(context.Background(), ask)
	notifyCollect(a, it.ID)
	got, _ := a.RespondToCollect(context.Background(), incomingOf(t, a).Key, true, "0000")
	if got.State != "PENDING" || got.Message != "Wrong PIN. You can try again." {
		t.Fatalf("%+v", got)
	}
}

func TestApprovingWithoutAPINAndUnknownKeysAreRefused(t *testing.T) {
	a, f := collectSetup(t, func(*openupiv1.RespondCollectRequest) *openupiv1.RespondCollectResponse { return approved() })
	it, _ := a.RequestMoney(context.Background(), ask)
	notifyCollect(a, it.ID)
	if _, err := a.RespondToCollect(context.Background(), incomingOf(t, a).Key, true, ""); err == nil {
		t.Fatal("approved without a PIN")
	}
	if _, err := a.RespondToCollect(context.Background(), "in:nope", false, ""); err != app.ErrNotFound {
		t.Fatalf("unknown: %v", err)
	}
	// The requester's own copy cannot be answered by the requester.
	for _, c := range a.ListCollects() {
		if c.Direction == "outgoing" {
			if _, err := a.RespondToCollect(context.Background(), c.Key, true, "1234"); err != app.ErrNotFound {
				t.Fatalf("answering your own request: %v", err)
			}
		}
	}
	if len(f.responds) != 0 {
		t.Fatalf("%d responses reached the switch", len(f.responds))
	}
}

func TestCollectHTTPAPI(t *testing.T) {
	a, _ := collectSetup(t, func(*openupiv1.RespondCollectRequest) *openupiv1.RespondCollectResponse { return approved() })
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	resp, out := postJSON(t, srv.URL+"/api/collects", ask)
	if resp.StatusCode != 200 || out["state"] != "PENDING" {
		t.Fatalf("request: %d %v", resp.StatusCode, out)
	}
	notifyCollect(a, out["id"].(string))
	var key string
	for _, c := range a.ListCollects() {
		if c.Direction == "incoming" {
			key = c.Key
		}
	}
	resp, out = postJSON(t, srv.URL+"/api/collects/"+key+"/respond", map[string]any{"approve": true, "pin": "1234"})
	if resp.StatusCode != 200 || out["state"] != "APPROVED" {
		t.Fatalf("respond: %d %v", resp.StatusCode, out)
	}
	if _, leaked := out["pin"]; leaked {
		t.Fatalf("PIN in response: %v", out)
	}
	if resp, _ = postJSON(t, srv.URL+"/api/collects/in:nope/respond", map[string]any{"approve": false}); resp.StatusCode != 404 {
		t.Fatalf("unknown: %d", resp.StatusCode)
	}
	if resp, _ = postJSON(t, srv.URL+"/api/collects", app.CollectInput{Payee: "a@b", Payer: "a@b", Amount: "1"}); resp.StatusCode != 400 {
		t.Fatalf("self request: %d", resp.StatusCode)
	}
}

func postJSON(t *testing.T, url string, body any) (*http.Response, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}
