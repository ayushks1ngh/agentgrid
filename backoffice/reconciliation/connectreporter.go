package reconciliation

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ConnectReporter fetches bank reports over ConnectRPC.
type ConnectReporter struct {
	clients map[string]openupiv1connect.BankServiceClient
	// ParticipantID is the sender id in its requests. Empty means
	// "reconciliation"; with message signing on it is the back office's key's participant.
	ParticipantID string
}

// NewConnectReporter takes bank id to base URL.
func NewConnectReporter(hc *http.Client, urls map[string]string) *ConnectReporter {
	c := map[string]openupiv1connect.BankServiceClient{}
	for id, u := range urls {
		c[id] = openupiv1connect.NewBankServiceClient(hc, u)
	}
	return &ConnectReporter{clients: c}
}

func (r *ConnectReporter) Report(ctx context.Context, bankID string, from, to time.Time) ([]BankEntry, error) {
	c, ok := r.clients[bankID]
	if !ok {
		return nil, fmt.Errorf("reconciliation: no client for bank %q", bankID)
	}
	resp, err := c.Report(ctx, connect.NewRequest(&openupiv1.ReportRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", MsgId: fmt.Sprintf("report-%d", time.Now().UnixNano()), ParticipantId: r.participant()},
		From:   timestamppb.New(from), To: timestamppb.New(to),
	}))
	if err != nil {
		return nil, err
	}
	if resp.Msg.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		return nil, fmt.Errorf("reconciliation: bank %s answered %s", bankID, resp.Msg.Code)
	}
	out := make([]BankEntry, 0, len(resp.Msg.Entries))
	for _, e := range resp.Msg.Entries {
		out = append(out, BankEntry{
			TxnID: e.TxnId, HoldPlaced: e.HoldPlaced, CreditPosted: e.CreditPosted, Captured: e.Captured, Reversed: e.Reversed,
			HoldMinor: e.HoldMinor, CreditMinor: e.CreditMinor, FirstSeen: e.FirstSeen.AsTime(),
		})
	}
	return out, nil
}

func (r *ConnectReporter) participant() string {
	if r.ParticipantID != "" {
		return r.ParticipantID
	}
	return "reconciliation"
}
