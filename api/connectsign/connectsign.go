// Package connectsign connects message signing (core/sign) to ConnectRPC.
package connectsign

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/sign"
	"github.com/ayushks1ngh/npci/core/trace"
)

type headered interface{ GetHeader() *openupiv1.Header }

// BindParticipant refuses a signed call whose Header.participant_id is not the
// participant the signing key belongs to, so a message cannot claim to be from
// someone else while signed by its own key. Calls that were not signed (signing
// is off) pass through.
func BindParticipant() connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if sender, ok := sign.SenderFrom(ctx); ok {
				h, isH := req.Any().(headered)
				if !isH || h.GetHeader().GetParticipantId() != sender.Participant {
					return nil, connect.NewError(connect.CodePermissionDenied, errors.New("participant_id does not match the signing key"))
				}
			}
			return next(ctx, req)
		}
	})
}

// TraceHeader puts the call's transaction id and message id on the current
// trace span, so one payment's spans can be found by txn_id. Ids are not secret
// and nothing else from the message is copied (no PIN, no free text).
func TraceHeader() connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if h, ok := req.Any().(headered); ok && h.GetHeader() != nil {
				trace.SetAttr(ctx, "txn_id", h.GetHeader().GetTxnId())
				trace.SetAttr(ctx, "msg_id", h.GetHeader().GetMsgId())
			}
			return next(ctx, req)
		}
	})
}
