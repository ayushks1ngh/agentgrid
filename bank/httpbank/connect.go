package httpbank

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
)

// Handler serves the Gateway as a BankService, so the switch reaches the bank
// through its ordinary bank client. Mandates are not mapped: a bank that
// registers a mandate must be onboarded with a native adapter.
func Handler(g *Gateway) openupiv1connect.BankServiceHandler { return handler{g} }

type handler struct{ g *Gateway }

func wrap[T any](resp *T, err error) (*connect.Response[T], error) {
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err) // a lost reply to the switch, never a decline
	}
	return connect.NewResponse(resp), nil
}

func (h handler) ValAdd(ctx context.Context, r *connect.Request[openupiv1.ValAddRequest]) (*connect.Response[openupiv1.ValAddResponse], error) {
	return wrap(h.g.ValAdd(ctx, r.Msg))
}
func (h handler) Debit(ctx context.Context, r *connect.Request[openupiv1.DebitRequest]) (*connect.Response[openupiv1.DebitResponse], error) {
	return wrap(h.g.Debit(ctx, r.Msg))
}
func (h handler) Credit(ctx context.Context, r *connect.Request[openupiv1.CreditRequest]) (*connect.Response[openupiv1.CreditResponse], error) {
	return wrap(h.g.Credit(ctx, r.Msg))
}
func (h handler) Capture(ctx context.Context, r *connect.Request[openupiv1.CaptureRequest]) (*connect.Response[openupiv1.CaptureResponse], error) {
	return wrap(h.g.Capture(ctx, r.Msg))
}
func (h handler) Reversal(ctx context.Context, r *connect.Request[openupiv1.ReversalRequest]) (*connect.Response[openupiv1.ReversalResponse], error) {
	return wrap(h.g.Reversal(ctx, r.Msg))
}
func (h handler) CheckTxn(ctx context.Context, r *connect.Request[openupiv1.CheckTxnRequest]) (*connect.Response[openupiv1.CheckTxnResponse], error) {
	return wrap(h.g.CheckTxn(ctx, r.Msg))
}
func (h handler) Report(ctx context.Context, r *connect.Request[openupiv1.ReportRequest]) (*connect.Response[openupiv1.ReportResponse], error) {
	return wrap(h.g.Report(ctx, r.Msg))
}
func (h handler) RegisterMandate(context.Context, *connect.Request[openupiv1.RegisterMandateRequest]) (*connect.Response[openupiv1.RegisterMandateResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errNoMandates)
}
func (h handler) CancelMandate(context.Context, *connect.Request[openupiv1.CancelMandateRequest]) (*connect.Response[openupiv1.CancelMandateResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errNoMandates)
}

// Lite (ADR-059) is not mapped either: a bank that offers Lite needs a native adapter.
func (h handler) LiteTopUp(context.Context, *connect.Request[openupiv1.LiteTopUpRequest]) (*connect.Response[openupiv1.LiteTopUpResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errNoLite)
}
func (h handler) LiteWithdraw(context.Context, *connect.Request[openupiv1.LiteWithdrawRequest]) (*connect.Response[openupiv1.LiteWithdrawResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errNoLite)
}
func (h handler) LiteBalance(context.Context, *connect.Request[openupiv1.LiteBalanceRequest]) (*connect.Response[openupiv1.LiteBalanceResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errNoLite)
}

// Agent reserves (ADR-087) are not mapped either: a bank that offers them needs a native adapter.
var errNoReserve = errors.New("httpbank: agent reserves are not mapped by a declarative adapter")

func (h handler) ReserveCreate(context.Context, *connect.Request[openupiv1.ReserveCreateRequest]) (*connect.Response[openupiv1.ReserveCreateResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errNoReserve)
}
func (h handler) ReserveRelease(context.Context, *connect.Request[openupiv1.ReserveReleaseRequest]) (*connect.Response[openupiv1.ReserveReleaseResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errNoReserve)
}
func (h handler) ReserveStatus(context.Context, *connect.Request[openupiv1.ReserveStatusRequest]) (*connect.Response[openupiv1.ReserveStatusResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errNoReserve)
}
