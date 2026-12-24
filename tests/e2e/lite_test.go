package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/switch/connectx"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/lite"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// liteNet is the network over HTTP with Lite turned on at the switch (ADR-059).
func liteNet(t *testing.T) (openupiv1connect.SwitchServiceClient, *world) {
	t.Helper()
	url, w := liteNetURL(t, 200*time.Millisecond)
	return openupiv1connect.NewSwitchServiceClient(http.DefaultClient, url), w
}

// liteNetURL is liteNet for a PSP that runs as a process of its own.
func liteNetURL(t *testing.T, legTimeout time.Duration) (string, *world) {
	t.Helper()
	w := newWorld(t, bank.Profile{}, bank.Profile{})
	serve := func(svc *bank.Service) string {
		mux := http.NewServeMux()
		mux.Handle(openupiv1connect.NewBankServiceHandler(bank.Handler(svc)))
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)
		return s.URL
	}
	banks := directory.NewBanks()
	banks.Register("bank-a", connectx.NewBankClient(http.DefaultClient, serve(w.bankA)))
	banks.Register("bank-b", connectx.NewBankClient(http.DefaultClient, serve(w.bankB)))
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	o := orchestrator.New(orchestrator.Config{ParticipantID: "switch-1", Cell: cell, LegTimeout: legTimeout},
		vpas, banks, directory.Limits{MaxPerTxn: 200_000}, memstore.New(), nil)
	ctx, stop := context.WithCancel(context.Background()) // finishes what a caller's death or a slow bank left open, as the real switch does
	t.Cleanup(stop)
	go o.RunResumer(ctx, 100*time.Millisecond, 3*legTimeout, 5*legTimeout, 200, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(connectx.SwitchHandlerWithLite(o, nil, nil, lite.New(vpas, banks), slog.New(slog.NewTextHandler(io.Discard, nil)))))
	sw := httptest.NewServer(mux)
	t.Cleanup(sw.Close)
	return sw.URL, w
}

func (w *world) hdr(msg string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "v1", TxnId: w.newTxn().String(), MsgId: msg, ParticipantId: "psp-alpha"}
}

func TestLiteTopUpPayAndWithdrawThroughTheSwitch(t *testing.T) {
	ctx := context.Background()
	c, w := liteNet(t)
	topUp := func(minor int64, pinBlock string) *openupiv1.TopUpLiteResponse {
		t.Helper()
		r, err := c.TopUpLite(ctx, connect.NewRequest(&openupiv1.TopUpLiteRequest{Header: w.hdr("m1"), PayerVpa: "alice@alpha",
			Amount: &openupiv1.Amount{MinorUnits: minor, Currency: inr}, EncryptedPinBlock: []byte(pinBlock)}))
		if err != nil {
			t.Fatal(err)
		}
		return r.Msg
	}
	if r := topUp(60_000, "0000"); r.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN {
		t.Fatalf("a top-up with the wrong PIN: %s", r.GetCode())
	}
	if r := topUp(60_000, pin); r.GetCode() != ok || r.GetBalance().GetMinorUnits() != 60_000 {
		t.Fatalf("top-up: %s %d", r.GetCode(), r.GetBalance().GetMinorUnits())
	}

	// A Lite payment carries no PIN, and the bank pays it from the Lite balance.
	litePay := func(minor int64) *openupiv1.PayResponse {
		t.Helper()
		req := payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", minor, "")
		req.Lite = true
		r, err := c.Pay(ctx, connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		return r.Msg
	}
	if r := litePay(40_000); r.GetState() != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("a ₹400 Lite payment: %s/%s", r.GetState(), r.GetCode())
	}
	w.expectBalances(100_000-60_000, 0, 5_000+40_000)
	if r := litePay(50_001); r.GetState() != openupiv1.TxnState_TXN_STATE_FAILED || r.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED {
		t.Fatalf("over ₹500 by Lite: %s/%s", r.GetState(), r.GetCode())
	}
	if r := litePay(20_001); r.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_INSUFFICIENT_FUNDS {
		t.Fatalf("more than the Lite balance: %s", r.GetCode())
	}
	// Without the Lite flag, no PIN is still no payment.
	plain := payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 100, "")
	if r, _ := c.Pay(ctx, connect.NewRequest(plain)); r.Msg.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN {
		t.Fatalf("an ordinary payment with no PIN: %s", r.Msg.GetCode())
	}
	// Lite and a mandate together is not a request the switch accepts.
	both := payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 100, "")
	both.Lite, both.MandateId = true, "mdt_1"
	if _, err := c.Pay(ctx, connect.NewRequest(both)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Lite with a mandate: %v", err)
	}

	bal, err := c.GetLiteBalance(ctx, connect.NewRequest(&openupiv1.GetLiteBalanceRequest{Header: w.hdr("m1"), PayerVpa: "alice@alpha"}))
	if err != nil || bal.Msg.GetBalance().GetMinorUnits() != 20_000 || bal.Msg.GetSpentToday().GetMinorUnits() != 40_000 {
		t.Fatalf("balance: %v %v", bal, err)
	}
	wd, err := c.WithdrawLite(ctx, connect.NewRequest(&openupiv1.WithdrawLiteRequest{Header: w.hdr("m1"), PayerVpa: "alice@alpha"}))
	if err != nil || wd.Msg.GetWithdrawn().GetMinorUnits() != 20_000 {
		t.Fatalf("withdraw: %v %v", wd, err)
	}
	w.expectBalances(100_000-40_000, 0, 45_000)

	unknown, err := c.GetLiteBalance(ctx, connect.NewRequest(&openupiv1.GetLiteBalanceRequest{Header: w.hdr("m1"), PayerVpa: "nobody@alpha"}))
	if err != nil || unknown.Msg.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_INVALID_VPA {
		t.Fatalf("an unknown payer: %v %v", unknown, err)
	}
}
