package app

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/txnid"
)

type payOnlySwitch struct {
	openupiv1connect.UnimplementedSwitchServiceHandler
}

func (payOnlySwitch) Pay(context.Context, *connect.Request[openupiv1.PayRequest]) (*connect.Response[openupiv1.PayResponse], error) {
	return connect.NewResponse(&openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}), nil
}

// The shop's PIN is used for one payment and then wiped from memory: the payment record
// must not keep it (a customer's payment keeps its PIN so a lost reply can be retried; a
// refund is never retried that way).
func TestAPINUsedForARefundIsWipedAfterThePayment(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(payOnlySwitch{}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	a := New(Config{ID: "psp", Cell: 1, Timeout: time.Second}, openupiv1connect.NewSwitchServiceClient(http.DefaultClient, srv.URL), nil)
	id, _ := txnid.New(1, time.Now(), rand.Reader)

	if _, err := a.payOnce(context.Background(), Input{From: "shop@beta", To: "alice@alpha", Amount: "1.00", PIN: "7777"}, id); err != nil {
		t.Fatal(err)
	}
	if p := a.payments[id.String()]; p == nil || p.pin != nil {
		t.Fatalf("the payment was not made, or it still holds the PIN: %+v", p)
	}
	// A customer's payment, by contrast, keeps its PIN for a retry.
	id2, _ := txnid.New(1, time.Now(), rand.Reader)
	a.payWith(context.Background(), Input{From: "alice@alpha", To: "shop@beta", Amount: "1.00", PIN: "1234"}, id2)
	if a.payments[id2.String()].pin == nil {
		t.Fatal("payWith must keep the PIN for a retry")
	}
}

func TestWipePINZeroesTheBytes(t *testing.T) {
	a := New(Config{ID: "x"}, nil, nil)
	pin := []byte("7777")
	a.payments["t1"] = &Payment{TxnID: "t1", pin: pin}
	a.wipePIN("t1")
	for _, b := range pin {
		if b != 0 {
			t.Fatalf("the PIN bytes were not overwritten: %v", pin)
		}
	}
}
