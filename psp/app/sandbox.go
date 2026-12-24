package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
)

// Test mode (ADR-048). A shop's test key makes test orders, and every payment
// or refund for a test order goes to this simulated switch inside the PSP,
// never to the real one. The payer's address picks the outcome, so a shop can
// try each path its code must handle:
//
//	success@sandbox   paid at once (any other address too)
//	decline@sandbox   declined by the bank
//	nofunds@sandbox   declined: not enough money
//	slow@sandbox      pending, then paid after SlowFor
//	deemed@sandbox    no answer (DEEMED), then paid after DeemedFor
//	PIN 0000          wrong PIN
const (
	SandboxSlowFor   = 10 * time.Second
	SandboxDeemedFor = 30 * time.Second
)

type sandboxTxn struct {
	state openupiv1.TxnState
	code  openupiv1.ResponseCode
	then  openupiv1.TxnState // the state after settle
	at    time.Time
	wait  time.Duration
}

type sandboxSwitch struct {
	openupiv1connect.UnimplementedSwitchServiceHandler
	now func() time.Time
	mu  sync.Mutex
	txn map[string]*sandboxTxn
}

func (s *sandboxSwitch) Pay(_ context.Context, r *connect.Request[openupiv1.PayRequest]) (*connect.Response[openupiv1.PayResponse], error) {
	id := r.Msg.GetHeader().GetTxnId()
	s.mu.Lock()
	defer s.mu.Unlock()
	t, seen := s.txn[id]
	if !seen { // the same (txn, msg) again returns the first answer, as the real switch does
		t = s.outcome(r.Msg)
		s.txn[id] = t
	}
	st, code := s.settle(t)
	return connect.NewResponse(&openupiv1.PayResponse{Header: r.Msg.Header, State: st, Code: code}), nil
}

func (s *sandboxSwitch) GetTxnStatus(_ context.Context, r *connect.Request[openupiv1.GetTxnStatusRequest]) (*connect.Response[openupiv1.GetTxnStatusResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.txn[r.Msg.GetHeader().GetTxnId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	st, code := s.settle(t)
	return connect.NewResponse(&openupiv1.GetTxnStatusResponse{Header: r.Msg.Header, State: st, Code: code}), nil
}

func (s *sandboxSwitch) outcome(p *openupiv1.PayRequest) *sandboxTxn {
	ok := openupiv1.TxnState_TXN_STATE_SUCCESS
	t := &sandboxTxn{state: ok, code: openupiv1.ResponseCode_RESPONSE_CODE_OK, at: s.now()}
	if string(p.GetEncryptedPinBlock()) == "0000" {
		t.state, t.code = openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN
		return t
	}
	switch strings.ToLower(strings.SplitN(p.GetPayerVpa(), "@", 2)[0]) {
	case "decline":
		t.state, t.code = openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.ResponseCode_RESPONSE_CODE_RISK_DECLINED
	case "nofunds":
		t.state, t.code = openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS
	case "slow":
		t.state, t.code, t.then, t.wait = openupiv1.TxnState_TXN_STATE_DEBIT_HELD, openupiv1.ResponseCode_RESPONSE_CODE_OK, ok, SandboxSlowFor
	case "deemed":
		t.state, t.code, t.then, t.wait = openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED, ok, SandboxDeemedFor
	}
	return t
}

// settle moves a waiting payment on once its time has come. Caller holds s.mu.
func (s *sandboxSwitch) settle(t *sandboxTxn) (openupiv1.TxnState, openupiv1.ResponseCode) {
	if t.wait > 0 && s.now().Sub(t.at) >= t.wait {
		t.state, t.code, t.wait = t.then, openupiv1.ResponseCode_RESPONSE_CODE_OK, 0
	}
	return t.state, t.code
}

// handlerTransport serves requests in process, so the simulated switch needs no port.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	t.h.ServeHTTP(w, r)
	return w.Result(), nil
}

func newSandboxClient(now func() time.Time) openupiv1connect.SwitchServiceClient {
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(&sandboxSwitch{now: now, txn: map[string]*sandboxTxn{}}))
	return openupiv1connect.NewSwitchServiceClient(&http.Client{Transport: handlerTransport{mux}}, "http://sandbox.invalid")
}

type sandboxCtx struct{}

// inSandbox marks a context: the payments made under it go to the simulated switch.
func inSandbox(ctx context.Context) context.Context {
	return context.WithValue(ctx, sandboxCtx{}, true)
}

func isSandbox(ctx context.Context) bool { v, _ := ctx.Value(sandboxCtx{}).(bool); return v }

// switchFor is the switch a payment talks to.
func (a *App) switchFor(sandbox bool) openupiv1connect.SwitchServiceClient {
	if sandbox {
		return a.sandboxc
	}
	return a.switchc
}
