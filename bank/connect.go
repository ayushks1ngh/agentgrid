package bank

import (
	"context"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
)

// Handler adapts Service to the generated ConnectRPC handler interface.
func Handler(s *Service) openupiv1connect.BankServiceHandler { return connectAdapter{s} }

type connectAdapter struct{ s *Service }

func wrap[T any](resp *T, err error) (*connect.Response[T], error) {
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (a connectAdapter) ValAdd(ctx context.Context, r *connect.Request[openupiv1.ValAddRequest]) (*connect.Response[openupiv1.ValAddResponse], error) {
	return wrap(a.s.ValAdd(ctx, r.Msg))
}
func (a connectAdapter) Debit(ctx context.Context, r *connect.Request[openupiv1.DebitRequest]) (*connect.Response[openupiv1.DebitResponse], error) {
	return wrap(a.s.Debit(ctx, r.Msg))
}
func (a connectAdapter) Credit(ctx context.Context, r *connect.Request[openupiv1.CreditRequest]) (*connect.Response[openupiv1.CreditResponse], error) {
	return wrap(a.s.Credit(ctx, r.Msg))
}
func (a connectAdapter) Capture(ctx context.Context, r *connect.Request[openupiv1.CaptureRequest]) (*connect.Response[openupiv1.CaptureResponse], error) {
	return wrap(a.s.Capture(ctx, r.Msg))
}
func (a connectAdapter) Reversal(ctx context.Context, r *connect.Request[openupiv1.ReversalRequest]) (*connect.Response[openupiv1.ReversalResponse], error) {
	return wrap(a.s.Reversal(ctx, r.Msg))
}
func (a connectAdapter) CheckTxn(ctx context.Context, r *connect.Request[openupiv1.CheckTxnRequest]) (*connect.Response[openupiv1.CheckTxnResponse], error) {
	return wrap(a.s.CheckTxn(ctx, r.Msg))
}
func (a connectAdapter) Report(ctx context.Context, r *connect.Request[openupiv1.ReportRequest]) (*connect.Response[openupiv1.ReportResponse], error) {
	return wrap(a.s.Report(ctx, r.Msg))
}
func (a connectAdapter) RegisterMandate(ctx context.Context, r *connect.Request[openupiv1.RegisterMandateRequest]) (*connect.Response[openupiv1.RegisterMandateResponse], error) {
	return wrap(a.s.RegisterMandate(ctx, r.Msg))
}
func (a connectAdapter) CancelMandate(ctx context.Context, r *connect.Request[openupiv1.CancelMandateRequest]) (*connect.Response[openupiv1.CancelMandateResponse], error) {
	return wrap(a.s.CancelMandate(ctx, r.Msg))
}
func (a connectAdapter) LiteTopUp(ctx context.Context, r *connect.Request[openupiv1.LiteTopUpRequest]) (*connect.Response[openupiv1.LiteTopUpResponse], error) {
	return wrap(a.s.LiteTopUp(ctx, r.Msg))
}
func (a connectAdapter) LiteWithdraw(ctx context.Context, r *connect.Request[openupiv1.LiteWithdrawRequest]) (*connect.Response[openupiv1.LiteWithdrawResponse], error) {
	return wrap(a.s.LiteWithdraw(ctx, r.Msg))
}
func (a connectAdapter) LiteBalance(ctx context.Context, r *connect.Request[openupiv1.LiteBalanceRequest]) (*connect.Response[openupiv1.LiteBalanceResponse], error) {
	return wrap(a.s.LiteBalance(ctx, r.Msg))
}
func (a connectAdapter) ReserveCreate(ctx context.Context, r *connect.Request[openupiv1.ReserveCreateRequest]) (*connect.Response[openupiv1.ReserveCreateResponse], error) {
	return wrap(a.s.ReserveCreate(ctx, r.Msg))
}
func (a connectAdapter) ReserveRelease(ctx context.Context, r *connect.Request[openupiv1.ReserveReleaseRequest]) (*connect.Response[openupiv1.ReserveReleaseResponse], error) {
	return wrap(a.s.ReserveRelease(ctx, r.Msg))
}
func (a connectAdapter) ReserveStatus(ctx context.Context, r *connect.Request[openupiv1.ReserveStatusRequest]) (*connect.Response[openupiv1.ReserveStatusResponse], error) {
	return wrap(a.s.ReserveStatus(ctx, r.Msg))
}
