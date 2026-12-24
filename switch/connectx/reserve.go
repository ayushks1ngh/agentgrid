package connectx

import (
	"context"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// The agent-reserve handlers (ADR-087) log ids and codes only: never addresses, amounts or PINs.
func (h switchHandler) CreateAgentReserve(ctx context.Context, r *connect.Request[openupiv1.CreateAgentReserveRequest]) (*connect.Response[openupiv1.CreateAgentReserveResponse], error) {
	if h.l == nil {
		return nil, errLiteOff
	}
	resp, err := h.l.CreateReserve(ctx, r.Msg)
	if err != nil {
		h.log.Warn("agent reserve rejected", "txn_id", r.Msg.GetHeader().GetTxnId(), "err", err.Error())
		return nil, toConnectErr(err)
	}
	h.log.Info("agent reserve", "txn_id", r.Msg.GetHeader().GetTxnId(), "agent_id", r.Msg.GetAgentId(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) ReleaseAgentReserve(ctx context.Context, r *connect.Request[openupiv1.ReleaseAgentReserveRequest]) (*connect.Response[openupiv1.ReleaseAgentReserveResponse], error) {
	if h.l == nil {
		return nil, errLiteOff
	}
	resp, err := h.l.ReleaseReserve(ctx, r.Msg)
	if err != nil {
		return nil, toConnectErr(err)
	}
	h.log.Info("agent reserve released", "txn_id", r.Msg.GetHeader().GetTxnId(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) GetAgentReserve(ctx context.Context, r *connect.Request[openupiv1.GetAgentReserveRequest]) (*connect.Response[openupiv1.GetAgentReserveResponse], error) {
	if h.l == nil {
		return nil, errLiteOff
	}
	resp, err := h.l.GetReserve(ctx, r.Msg)
	if err != nil {
		return nil, toConnectErr(err)
	}
	return connect.NewResponse(resp), nil
}
