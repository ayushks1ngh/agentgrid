package connectx

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/audit"
	"google.golang.org/protobuf/proto"
)

type headered interface{ GetHeader() *openupiv1.Header }
type coded interface{ GetCode() openupiv1.ResponseCode }

// AuditServer records every request the switch receives and every response it
// sends. The request is recorded before it is processed: if the ledger cannot
// be written, the call is refused, because an unrecorded payment is worse than
// a declined one. Only digests are recorded, never message content.
func AuditServer(l *audit.Ledger) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if err := record(ctx, l, audit.In, "", req.Spec().Procedure, "request", req.Any()); err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("audit ledger unavailable"))
			}
			resp, err := next(ctx, req)
			if err != nil {
				return nil, err
			}
			if aerr := record(ctx, l, audit.Out, peerOf(req.Any()), req.Spec().Procedure, "response", resp.Any()); aerr != nil {
				// The work is done and idempotent: tell the caller to retry.
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("audit ledger unavailable"))
			}
			return resp, nil
		}
	})
}

// AuditClient records every request the switch sends to a peer and every
// response it gets back.
func AuditClient(l *audit.Ledger, peer string) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if err := record(ctx, l, audit.Out, peer, req.Spec().Procedure, "request", req.Any()); err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("audit ledger unavailable"))
			}
			resp, err := next(ctx, req)
			if err != nil {
				return nil, err // no message came back: nothing to record
			}
			if aerr := record(ctx, l, audit.In, peer, req.Spec().Procedure, "response", resp.Any()); aerr != nil {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("audit ledger unavailable"))
			}
			return resp, nil
		}
	})
}

func peerOf(msg any) string {
	if h, ok := msg.(headered); ok {
		return h.GetHeader().GetParticipantId()
	}
	return ""
}

func record(ctx context.Context, l *audit.Ledger, dir audit.Direction, peer, procedure, kind string, msg any) error {
	pm, ok := msg.(proto.Message)
	if !ok {
		return nil
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(pm)
	if err != nil {
		return err
	}
	r := audit.Record{Direction: dir, Peer: peer, Procedure: procedure, Kind: kind, Digest: audit.Digest(b)}
	if h, ok := msg.(headered); ok {
		r.TxnID, r.MsgID = h.GetHeader().GetTxnId(), h.GetHeader().GetMsgId()
		if r.Peer == "" {
			r.Peer = h.GetHeader().GetParticipantId()
		}
	}
	if c, ok := msg.(coded); ok {
		r.Code = c.GetCode().String()
	}
	_, err = l.Append(ctx, r)
	return err
}
