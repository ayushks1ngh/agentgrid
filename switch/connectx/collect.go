package connectx

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"net/http"
)

var errCollectOff = connect.NewError(connect.CodeUnimplemented, fmt.Errorf("collect is not enabled on this switch"))

// Collect, RespondCollect and GetCollectStatus log ids, state and code only:
// never VPAs, amounts, notes or PINs.
func (h switchHandler) Collect(ctx context.Context, r *connect.Request[openupiv1.CollectRequest]) (*connect.Response[openupiv1.CollectResponse], error) {
	if h.c == nil {
		return nil, errCollectOff
	}
	resp, err := h.c.Create(ctx, r.Msg)
	if err != nil {
		h.log.Warn("collect rejected", "txn_id", r.Msg.GetHeader().GetTxnId(), "err", err.Error())
		return nil, toConnectErr(err)
	}
	h.log.Info("collect", "txn_id", resp.GetHeader().GetTxnId(), "state", resp.GetState().String(), "code", resp.GetCode().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) RespondCollect(ctx context.Context, r *connect.Request[openupiv1.RespondCollectRequest]) (*connect.Response[openupiv1.RespondCollectResponse], error) {
	if h.c == nil {
		return nil, errCollectOff
	}
	resp, err := h.c.Respond(ctx, r.Msg)
	if err != nil {
		h.log.Warn("collect response rejected", "txn_id", r.Msg.GetHeader().GetTxnId(), "err", err.Error())
		return nil, toConnectErr(err)
	}
	h.log.Info("collect response", "txn_id", resp.GetHeader().GetTxnId(), "state", resp.GetState().String(),
		"code", resp.GetCode().String(), "payment", resp.GetPaymentTxnId(), "payment_state", resp.GetPaymentState().String())
	return connect.NewResponse(resp), nil
}

func (h switchHandler) GetCollectStatus(ctx context.Context, r *connect.Request[openupiv1.GetCollectStatusRequest]) (*connect.Response[openupiv1.GetCollectStatusResponse], error) {
	if h.c == nil {
		return nil, errCollectOff
	}
	resp, err := h.c.Status(ctx, r.Msg)
	if err != nil {
		return nil, toConnectErr(err)
	}
	return connect.NewResponse(resp), nil
}

// PSPNotifier delivers NotifyCollect to PSPs over ConnectRPC. It satisfies
// collect.Notifier.
type PSPNotifier struct {
	clients map[string]openupiv1connect.PspCallbackServiceClient
}

// NewPSPNotifier takes psp id to base URL.
func NewPSPNotifier(hc *http.Client, urls map[string]string, opts ...connect.ClientOption) *PSPNotifier {
	c := map[string]openupiv1connect.PspCallbackServiceClient{}
	for id, u := range urls {
		c[id] = openupiv1connect.NewPspCallbackServiceClient(hc, u, opts...)
	}
	return &PSPNotifier{clients: c}
}

func (n *PSPNotifier) NotifyCollect(ctx context.Context, psp string, req *openupiv1.NotifyCollectRequest) error {
	c, ok := n.clients[psp]
	if !ok {
		return fmt.Errorf("no callback URL for PSP %q", psp)
	}
	_, err := c.NotifyCollect(ctx, connect.NewRequest(req))
	return err
}
