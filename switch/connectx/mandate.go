package connectx

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

var errMandateOff = connect.NewError(connect.CodeUnimplemented, fmt.Errorf("mandates are not enabled on this switch"))

// The mandate handlers log ids, state and code only: never VPAs, amounts,
// notes or PINs.
func (h switchHandler) CreateMandate(ctx context.Context, r *connect.Request[openupiv1.CreateMandateRequest]) (*connect.Response[openupiv1.CreateMandateResponse], error) {
	if h.m == nil {
		return nil, errMandateOff
	}
	resp, err := h.m.Create(ctx, r.Msg)
	if err != nil {
		h.log.Warn("mandate rejected", "txn_id", r.Msg.GetHeader().GetTxnId(), "err", err.Error())
		return nil, toConnectErr(err)
	}
	h.log.Info("mandate", "txn_id", resp.GetHeader().GetTxnId(), "state", resp.GetState().String(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) RespondMandate(ctx context.Context, r *connect.Request[openupiv1.RespondMandateRequest]) (*connect.Response[openupiv1.RespondMandateResponse], error) {
	if h.m == nil {
		return nil, errMandateOff
	}
	resp, err := h.m.Respond(ctx, r.Msg)
	if err != nil {
		h.log.Warn("mandate response rejected", "txn_id", r.Msg.GetHeader().GetTxnId(), "err", err.Error())
		return nil, toConnectErr(err)
	}
	h.log.Info("mandate response", "txn_id", resp.GetHeader().GetTxnId(), "state", resp.GetState().String(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) ExecuteMandate(ctx context.Context, r *connect.Request[openupiv1.ExecuteMandateRequest]) (*connect.Response[openupiv1.ExecuteMandateResponse], error) {
	if h.m == nil {
		return nil, errMandateOff
	}
	resp, err := h.m.Execute(ctx, r.Msg)
	if err != nil {
		h.log.Warn("mandate execution rejected", "txn_id", r.Msg.GetHeader().GetTxnId(), "err", err.Error())
		return nil, toConnectErr(err)
	}
	h.log.Info("mandate execution", "txn_id", resp.GetHeader().GetTxnId(), "mandate", r.Msg.GetMandateId(),
		"state", resp.GetState().String(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) RevokeMandate(ctx context.Context, r *connect.Request[openupiv1.RevokeMandateRequest]) (*connect.Response[openupiv1.RevokeMandateResponse], error) {
	if h.m == nil {
		return nil, errMandateOff
	}
	resp, err := h.m.Revoke(ctx, r.Msg)
	if err != nil {
		return nil, toConnectErr(err)
	}
	h.log.Info("mandate revoke", "txn_id", resp.GetHeader().GetTxnId(), "state", resp.GetState().String(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) GetMandate(ctx context.Context, r *connect.Request[openupiv1.GetMandateRequest]) (*connect.Response[openupiv1.GetMandateResponse], error) {
	if h.m == nil {
		return nil, errMandateOff
	}
	resp, err := h.m.Status(ctx, r.Msg)
	if err != nil {
		return nil, toConnectErr(err)
	}
	return connect.NewResponse(resp), nil
}

// NotifyMandate satisfies mandate.Notifier.
func (n *PSPNotifier) NotifyMandate(ctx context.Context, psp string, req *openupiv1.NotifyMandateRequest) error {
	c, ok := n.clients[psp]
	if !ok {
		return fmt.Errorf("no callback URL for PSP %q", psp)
	}
	_, err := c.NotifyMandate(ctx, connect.NewRequest(req))
	return err
}
