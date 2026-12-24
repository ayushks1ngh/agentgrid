package connectx

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

var errLiteOff = connect.NewError(connect.CodeUnimplemented, fmt.Errorf("Lite is not enabled on this switch"))

// The Lite handlers (ADR-059) log ids and codes only: never addresses, amounts or PINs.
func (h switchHandler) TopUpLite(ctx context.Context, r *connect.Request[openupiv1.TopUpLiteRequest]) (*connect.Response[openupiv1.TopUpLiteResponse], error) {
	if h.l == nil {
		return nil, errLiteOff
	}
	resp, err := h.l.TopUp(ctx, r.Msg)
	if err != nil {
		h.log.Warn("lite top-up rejected", "txn_id", r.Msg.GetHeader().GetTxnId(), "err", err.Error())
		return nil, toConnectErr(err)
	}
	h.log.Info("lite top-up", "txn_id", r.Msg.GetHeader().GetTxnId(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) WithdrawLite(ctx context.Context, r *connect.Request[openupiv1.WithdrawLiteRequest]) (*connect.Response[openupiv1.WithdrawLiteResponse], error) {
	if h.l == nil {
		return nil, errLiteOff
	}
	resp, err := h.l.Withdraw(ctx, r.Msg)
	if err != nil {
		h.log.Warn("lite withdrawal rejected", "txn_id", r.Msg.GetHeader().GetTxnId(), "err", err.Error())
		return nil, toConnectErr(err)
	}
	h.log.Info("lite withdrawal", "txn_id", r.Msg.GetHeader().GetTxnId(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) GetLiteBalance(ctx context.Context, r *connect.Request[openupiv1.GetLiteBalanceRequest]) (*connect.Response[openupiv1.GetLiteBalanceResponse], error) {
	if h.l == nil {
		return nil, errLiteOff
	}
	resp, err := h.l.Balance(ctx, r.Msg)
	if err != nil {
		return nil, toConnectErr(err)
	}
	return connect.NewResponse(resp), nil
}
