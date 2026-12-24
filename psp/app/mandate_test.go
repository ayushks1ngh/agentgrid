package app_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (f *fakeSwitch) CreateMandate(_ context.Context, r *connect.Request[openupiv1.CreateMandateRequest]) (*connect.Response[openupiv1.CreateMandateResponse], error) {
	f.mu.Lock()
	f.mandates = append(f.mandates, r.Msg)
	f.mu.Unlock()
	return connect.NewResponse(&openupiv1.CreateMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: openupiv1.MandateState_MANDATE_STATE_PENDING}), nil
}

func (f *fakeSwitch) RespondMandate(_ context.Context, r *connect.Request[openupiv1.RespondMandateRequest]) (*connect.Response[openupiv1.RespondMandateResponse], error) {
	f.mu.Lock()
	f.mresp = append(f.mresp, r.Msg)
	f.mu.Unlock()
	return connect.NewResponse(f.mrespond(r.Msg)), nil
}

func (f *fakeSwitch) ExecuteMandate(_ context.Context, r *connect.Request[openupiv1.ExecuteMandateRequest]) (*connect.Response[openupiv1.ExecuteMandateResponse], error) {
	f.mu.Lock()
	f.execs = append(f.execs, r.Msg)
	f.mu.Unlock()
	return connect.NewResponse(f.execute(r.Msg)), nil
}

func (f *fakeSwitch) RevokeMandate(_ context.Context, r *connect.Request[openupiv1.RevokeMandateRequest]) (*connect.Response[openupiv1.RevokeMandateResponse], error) {
	f.mu.Lock()
	f.revokes = append(f.revokes, r.Msg)
	f.mu.Unlock()
	return connect.NewResponse(&openupiv1.RevokeMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: openupiv1.MandateState_MANDATE_STATE_REVOKED}), nil
}

func (f *fakeSwitch) GetMandate(context.Context, *connect.Request[openupiv1.GetMandateRequest]) (*connect.Response[openupiv1.GetMandateResponse], error) {
	return connect.NewResponse(&openupiv1.GetMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: openupiv1.MandateState_MANDATE_STATE_ACTIVE}), nil
}

func activeResp(*openupiv1.RespondMandateRequest) *openupiv1.RespondMandateResponse {
	return &openupiv1.RespondMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: openupiv1.MandateState_MANDATE_STATE_ACTIVE}
}

func charged(*openupiv1.ExecuteMandateRequest) *openupiv1.ExecuteMandateResponse {
	return &openupiv1.ExecuteMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_OK, State: openupiv1.TxnState_TXN_STATE_SUCCESS}
}

func mandateSetup(t *testing.T) (*app.App, *fakeSwitch) {
	t.Helper()
	a, f := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil })
	f.mrespond, f.execute = activeResp, charged
	return a, f
}

// Bob (the gym) asks Alice for up to ₹300 a day, for 30 days.
var gym = app.MandateInput{Payee: "bob@beta", Payer: "alice@alpha", Max: "300", Frequency: "daily", Days: 30, Note: "Gym"}

func notifyMandate(a *app.App, id string) {
	a.NotifyMandate(context.Background(), connect.NewRequest(&openupiv1.NotifyMandateRequest{
		Header: &openupiv1.Header{TxnId: id, MsgId: "n1"}, PayerVpa: "alice@alpha", PayeeVpa: "bob@beta",
		MaxAmount: &openupiv1.Amount{MinorUnits: 30000, Currency: "INR"}, Frequency: openupiv1.MandateFrequency_MANDATE_FREQUENCY_DAILY,
		ValidUntil: timestamppb.New(time.Now().Add(30 * 24 * time.Hour)), Note: "Gym",
	}))
}

func mandateSide(t *testing.T, a *app.App, dir string) app.MandateItem {
	t.Helper()
	for _, m := range a.ListMandates() {
		if m.Direction == dir {
			return m
		}
	}
	t.Fatalf("no %s mandate in %+v", dir, a.ListMandates())
	return app.MandateItem{}
}

func TestRequestMandateSendsTheTermsToTheSwitch(t *testing.T) {
	a, f := mandateSetup(t)
	it, err := a.RequestMandate(context.Background(), gym)
	if err != nil || it.State != "PENDING" || !strings.Contains(it.Message, "Waiting for alice@alpha") {
		t.Fatalf("%+v %v", it, err)
	}
	r := f.mandates[0]
	if r.PayerVpa != "alice@alpha" || r.PayeeVpa != "bob@beta" || r.MaxAmount.MinorUnits != 30000 ||
		r.Frequency != openupiv1.MandateFrequency_MANDATE_FREQUENCY_DAILY || r.Header.TxnId != it.ID || r.Header.ParticipantId != "psp-test" {
		t.Fatalf("request: %+v", r)
	}
	if until := r.ValidUntil.AsTime(); until.Before(time.Now().Add(29*24*time.Hour)) || until.After(time.Now().Add(31*24*time.Hour)) {
		t.Fatalf("valid_until %v is not about 30 days away", until)
	}
}

func TestBadMandateRequestsNeverLeaveThePSP(t *testing.T) {
	a, f := mandateSetup(t)
	for name, mut := range map[string]func(*app.MandateInput){
		"self":          func(m *app.MandateInput) { m.Payer = m.Payee },
		"zero cap":      func(m *app.MandateInput) { m.Max = "0" },
		"bad frequency": func(m *app.MandateInput) { m.Frequency = "hourly" },
		"no days":       func(m *app.MandateInput) { m.Days = 0 },
		"over a year":   func(m *app.MandateInput) { m.Days = 400 },
		"not a VPA":     func(m *app.MandateInput) { m.Payer = "alice" },
	} {
		in := gym
		mut(&in)
		if _, err := a.RequestMandate(context.Background(), in); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if len(f.mandates) != 0 {
		t.Fatalf("%d requests reached the switch", len(f.mandates))
	}
}

func TestBothSidesOfAMandateLiveInOnePSP(t *testing.T) {
	a, _ := mandateSetup(t)
	it, _ := a.RequestMandate(context.Background(), gym)
	notifyMandate(a, it.ID)
	notifyMandate(a, it.ID) // redelivery changes nothing
	if n := len(a.ListMandates()); n != 2 {
		t.Fatalf("want an outgoing and an incoming copy, got %+v", a.ListMandates())
	}
	if in := mandateSide(t, a, "incoming"); !strings.Contains(in.Message, "asks to take payments") {
		t.Fatalf("incoming message: %q", in.Message)
	}
}

func TestApprovingSendsThePINOnceAndChargingNeedsNone(t *testing.T) {
	a, f := mandateSetup(t)
	it, _ := a.RequestMandate(context.Background(), gym)
	notifyMandate(a, it.ID)
	got, err := a.RespondToMandate(context.Background(), mandateSide(t, a, "incoming").Key, true, "1234")
	if err != nil || got.State != "ACTIVE" {
		t.Fatalf("%+v %v", got, err)
	}
	if r := f.mresp[0]; !r.Approve || string(r.EncryptedPinBlock) != "1234" || r.Header.TxnId != it.ID {
		t.Fatalf("response: %+v", r)
	}
	// The gym's side learns it is active by asking, then charges with no PIN.
	out, _ := a.RefreshMandate(context.Background(), mandateSide(t, a, "outgoing").Key)
	if out.State != "ACTIVE" {
		t.Fatalf("outgoing: %+v", out)
	}
	p, err := a.Charge(context.Background(), out.Key, "250", "October")
	if err != nil || p.State != "SUCCESS" || p.Message != "Paid." {
		t.Fatalf("charge: %+v %v", p, err)
	}
	e := f.execs[0]
	if e.MandateId != it.ID || e.Amount.MinorUnits != 25000 || e.Header.TxnId != p.TxnID || e.Header.ParticipantId != "psp-test" {
		t.Fatalf("execute request: %+v", e)
	}
	if ps := a.List(); len(ps) != 1 || ps[0].TxnID != p.TxnID {
		t.Fatalf("the charge is not in the payments list: %+v", ps)
	}
}

func TestAChargeTheSwitchRefusesShowsAsDeclinedWithTheReason(t *testing.T) {
	a, f := mandateSetup(t)
	f.execute = func(*openupiv1.ExecuteMandateRequest) *openupiv1.ExecuteMandateResponse {
		return &openupiv1.ExecuteMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_MANDATE_LIMIT_EXCEEDED}
	}
	it, _ := a.RequestMandate(context.Background(), gym)
	p, _ := a.Charge(context.Background(), it.Key, "999", "")
	if p.State != "DECLINED" || p.Message != "This is more than the authorised amount." {
		t.Fatalf("%+v", p)
	}
}

func TestOnlyTheRightSideCanDoEachThing(t *testing.T) {
	a, f := mandateSetup(t)
	it, _ := a.RequestMandate(context.Background(), gym)
	notifyMandate(a, it.ID)
	in := mandateSide(t, a, "incoming")
	if _, err := a.RespondToMandate(context.Background(), it.Key, true, "1234"); err != app.ErrNotFound {
		t.Fatalf("the payee answering its own request: %v", err)
	}
	if _, err := a.RespondToMandate(context.Background(), in.Key, true, ""); err == nil {
		t.Fatal("approved without a PIN")
	}
	if _, err := a.Charge(context.Background(), in.Key, "10", ""); err != app.ErrNotFound {
		t.Fatalf("the payer charging: %v", err)
	}
	if _, err := a.RevokeMandate(context.Background(), it.Key); err != app.ErrNotFound {
		t.Fatalf("the payee revoking: %v", err)
	}
	if len(f.mresp)+len(f.execs)+len(f.revokes) != 0 {
		t.Fatal("a refused action reached the switch")
	}
}

func TestRevokingShowsRevoked(t *testing.T) {
	a, f := mandateSetup(t)
	it, _ := a.RequestMandate(context.Background(), gym)
	notifyMandate(a, it.ID)
	got, err := a.RevokeMandate(context.Background(), mandateSide(t, a, "incoming").Key)
	if err != nil || got.State != "REVOKED" || !strings.Contains(got.Message, "No more payments") {
		t.Fatalf("%+v %v", got, err)
	}
	if len(f.revokes) != 1 || f.revokes[0].Header.ParticipantId != "psp-test" {
		t.Fatalf("revokes: %+v", f.revokes)
	}
}

func TestAWrongPINLeavesTheMandatePending(t *testing.T) {
	a, f := mandateSetup(t)
	f.mrespond = func(*openupiv1.RespondMandateRequest) *openupiv1.RespondMandateResponse {
		return &openupiv1.RespondMandateResponse{Code: openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN, State: openupiv1.MandateState_MANDATE_STATE_PENDING}
	}
	it, _ := a.RequestMandate(context.Background(), gym)
	notifyMandate(a, it.ID)
	got, _ := a.RespondToMandate(context.Background(), mandateSide(t, a, "incoming").Key, true, "0000")
	if got.State != "PENDING" || got.Message != "Wrong PIN. You can try again." {
		t.Fatalf("%+v", got)
	}
}

func TestMandateHTTPAPI(t *testing.T) {
	a, _ := mandateSetup(t)
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	resp, out := postJSON(t, srv.URL+"/api/mandates", gym)
	if resp.StatusCode != 200 || out["state"] != "PENDING" {
		t.Fatalf("request: %d %v", resp.StatusCode, out)
	}
	notifyMandate(a, out["id"].(string))
	in := mandateSide(t, a, "incoming")
	resp, out = postJSON(t, srv.URL+"/api/mandates/"+in.Key+"/respond", map[string]any{"approve": true, "pin": "1234"})
	if resp.StatusCode != 200 || out["state"] != "ACTIVE" {
		t.Fatalf("respond: %d %v", resp.StatusCode, out)
	}
	if _, leaked := out["pin"]; leaked {
		t.Fatalf("PIN in response: %v", out)
	}
	resp, out = postJSON(t, srv.URL+"/api/mandates/"+mandateSide(t, a, "outgoing").Key+"/charge", map[string]any{"amount": "100"})
	if resp.StatusCode != 200 || out["state"] != "SUCCESS" {
		t.Fatalf("charge: %d %v", resp.StatusCode, out)
	}
	if resp, _ = postJSON(t, srv.URL+"/api/mandates/out:nope/charge", map[string]any{"amount": "1"}); resp.StatusCode != 404 {
		t.Fatalf("unknown: %d", resp.StatusCode)
	}
	bad := gym
	bad.Frequency = "hourly"
	if resp, _ = postJSON(t, srv.URL+"/api/mandates", bad); resp.StatusCode != 400 {
		t.Fatalf("bad frequency: %d", resp.StatusCode)
	}
}
