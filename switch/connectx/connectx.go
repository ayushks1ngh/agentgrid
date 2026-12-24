// Package connectx adapts the orchestrator to ConnectRPC: a handler for the
// switch's edge service, and a client that lets the switch call a bank.
package connectx

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/switch/collect"
	"github.com/ayushks1ngh/npci/switch/lite"
	"github.com/ayushks1ngh/npci/switch/mandate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// SwitchHandler serves openupi.v1.SwitchService from an Orchestrator. It logs
// one line per payment: ids, state and code only, never VPAs, amounts or PINs.
func SwitchHandler(o *orchestrator.Orchestrator, log *slog.Logger) openupiv1connect.SwitchServiceHandler {
	return switchHandler{o: o, log: log}
}

// SwitchHandlerWithCollect is SwitchHandler plus the collect RPCs.
func SwitchHandlerWithCollect(o *orchestrator.Orchestrator, c *collect.Service, log *slog.Logger) openupiv1connect.SwitchServiceHandler {
	return switchHandler{o: o, c: c, log: log}
}

// SwitchHandlerFull serves payments, collect and mandates. Either service may
// be nil, which turns its RPCs off.
func SwitchHandlerFull(o *orchestrator.Orchestrator, c *collect.Service, m *mandate.Service, log *slog.Logger) openupiv1connect.SwitchServiceHandler {
	return switchHandler{o: o, c: c, m: m, log: log}
}

// SwitchHandlerWithLite is SwitchHandlerFull plus the Lite RPCs (ADR-059); l may be nil.
func SwitchHandlerWithLite(o *orchestrator.Orchestrator, c *collect.Service, m *mandate.Service, l *lite.Service, log *slog.Logger) openupiv1connect.SwitchServiceHandler {
	return switchHandler{o: o, c: c, m: m, l: l, log: log}
}

type switchHandler struct {
	// Embedded so the collect RPCs answer "unimplemented" when collect is off.
	openupiv1connect.UnimplementedSwitchServiceHandler
	o   *orchestrator.Orchestrator
	c   *collect.Service
	m   *mandate.Service
	l   *lite.Service
	log *slog.Logger
}

func (h switchHandler) Pay(ctx context.Context, r *connect.Request[openupiv1.PayRequest]) (*connect.Response[openupiv1.PayResponse], error) {
	// A payment with no PIN may only come from the switch's own mandate
	// service. Refusing it here means a PSP cannot attach a mandate id to an
	// ordinary payment to skip the PIN (ADR-016).
	if r.Msg.GetMandateId() != "" {
		h.log.Warn("pay refused: mandate_id on the public call", "txn_id", r.Msg.GetHeader().GetTxnId())
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("mandate_id is not accepted on Pay"))
	}
	start := time.Now()
	resp, err := h.o.Pay(ctx, r.Msg)
	h.logPay(r.Msg, resp, err, time.Since(start))
	if err != nil {
		return nil, toConnectErr(err)
	}
	return connect.NewResponse(resp), nil
}

func (h switchHandler) logPay(req *openupiv1.PayRequest, resp *openupiv1.PayResponse, err error, took time.Duration) {
	attrs := []any{"txn_id", req.GetHeader().GetTxnId(), "msg_id", req.GetHeader().GetMsgId(), "took_ms", took.Milliseconds()}
	if err != nil {
		h.log.Warn("pay rejected", append(attrs, "err", err.Error())...)
		return
	}
	h.log.Info("pay", append(attrs, "state", resp.GetState().String(), "code", resp.GetCode().String())...)
}

func (h switchHandler) GetTxnStatus(ctx context.Context, r *connect.Request[openupiv1.GetTxnStatusRequest]) (*connect.Response[openupiv1.GetTxnStatusResponse], error) {
	resp, err := h.o.GetTxnStatus(ctx, r.Msg)
	if err != nil {
		return nil, toConnectErr(err)
	}
	return connect.NewResponse(resp), nil
}

func toConnectErr(err error) error {
	switch {
	case errors.Is(err, orchestrator.ErrBadID), errors.Is(err, orchestrator.ErrBadRequest), errors.Is(err, orchestrator.ErrWrongCell), errors.Is(err, collect.ErrBadRequest), errors.Is(err, mandate.ErrBadRequest), errors.Is(err, lite.ErrBadRequest):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, lite.ErrNotOffered), errors.Is(err, lite.ErrReserveNotOffered):
		return connect.NewError(connect.CodeUnimplemented, err)
	case errors.Is(err, orchestrator.ErrNotFound), errors.Is(err, collect.ErrNotFound), errors.Is(err, mandate.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, orchestrator.ErrBusy):
		return connect.NewError(connect.CodeResourceExhausted, err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}

// BankClient is an orchestrator.Bank that calls a remote BankService.
type BankClient struct {
	c openupiv1connect.BankServiceClient
}

// NewBankClient connects to the bank at baseURL.
func NewBankClient(hc *http.Client, baseURL string, opts ...connect.ClientOption) *BankClient {
	return &BankClient{c: openupiv1connect.NewBankServiceClient(hc, baseURL, opts...)}
}

func call[Q, R any](ctx context.Context, f func(context.Context, *connect.Request[Q]) (*connect.Response[R], error), q *Q) (*R, error) {
	resp, err := f(ctx, connect.NewRequest(q))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func (b *BankClient) ValAdd(ctx context.Context, q *openupiv1.ValAddRequest) (*openupiv1.ValAddResponse, error) {
	return call(ctx, b.c.ValAdd, q)
}
func (b *BankClient) Debit(ctx context.Context, q *openupiv1.DebitRequest) (*openupiv1.DebitResponse, error) {
	return call(ctx, b.c.Debit, q)
}
func (b *BankClient) Credit(ctx context.Context, q *openupiv1.CreditRequest) (*openupiv1.CreditResponse, error) {
	return call(ctx, b.c.Credit, q)
}
func (b *BankClient) Capture(ctx context.Context, q *openupiv1.CaptureRequest) (*openupiv1.CaptureResponse, error) {
	return call(ctx, b.c.Capture, q)
}
func (b *BankClient) Reversal(ctx context.Context, q *openupiv1.ReversalRequest) (*openupiv1.ReversalResponse, error) {
	return call(ctx, b.c.Reversal, q)
}
func (b *BankClient) CheckTxn(ctx context.Context, q *openupiv1.CheckTxnRequest) (*openupiv1.CheckTxnResponse, error) {
	return call(ctx, b.c.CheckTxn, q)
}

// RegisterMandate and CancelMandate make BankClient a mandate.BankMandates.
func (b *BankClient) RegisterMandate(ctx context.Context, q *openupiv1.RegisterMandateRequest) (*openupiv1.RegisterMandateResponse, error) {
	return call(ctx, b.c.RegisterMandate, q)
}
func (b *BankClient) CancelMandate(ctx context.Context, q *openupiv1.CancelMandateRequest) (*openupiv1.CancelMandateResponse, error) {
	return call(ctx, b.c.CancelMandate, q)
}

// LiteTopUp, LiteWithdraw and LiteBalance make BankClient a lite.Bank (ADR-059).
func (b *BankClient) LiteTopUp(ctx context.Context, q *openupiv1.LiteTopUpRequest) (*openupiv1.LiteTopUpResponse, error) {
	return call(ctx, b.c.LiteTopUp, q)
}
func (b *BankClient) LiteWithdraw(ctx context.Context, q *openupiv1.LiteWithdrawRequest) (*openupiv1.LiteWithdrawResponse, error) {
	return call(ctx, b.c.LiteWithdraw, q)
}
func (b *BankClient) LiteBalance(ctx context.Context, q *openupiv1.LiteBalanceRequest) (*openupiv1.LiteBalanceResponse, error) {
	return call(ctx, b.c.LiteBalance, q)
}

// ReserveCreate, ReserveRelease and ReserveStatus make BankClient a lite.ReserveBank (ADR-087).
func (b *BankClient) ReserveCreate(ctx context.Context, q *openupiv1.ReserveCreateRequest) (*openupiv1.ReserveCreateResponse, error) {
	return call(ctx, b.c.ReserveCreate, q)
}
func (b *BankClient) ReserveRelease(ctx context.Context, q *openupiv1.ReserveReleaseRequest) (*openupiv1.ReserveReleaseResponse, error) {
	return call(ctx, b.c.ReserveRelease, q)
}
func (b *BankClient) ReserveStatus(ctx context.Context, q *openupiv1.ReserveStatusRequest) (*openupiv1.ReserveStatusResponse, error) {
	return call(ctx, b.c.ReserveStatus, q)
}

var _ orchestrator.Bank = (*BankClient)(nil)
var _ lite.Bank = (*BankClient)(nil)
var _ lite.ReserveBank = (*BankClient)(nil)
var _ mandate.BankMandates = (*BankClient)(nil)
