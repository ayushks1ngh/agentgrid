package app_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/metrics"
)

var (
	errBusy = connect.NewError(connect.CodeResourceExhausted, errors.New("too many payments in progress"))
	errDown = connect.NewError(connect.CodeUnavailable, errors.New("connection refused"))
)

func TestABusySwitchEndsThePaymentAndItIsNeverSentAgain(t *testing.T) {
	a, f := setup(t, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return nil, errBusy })
	p, err := a.Pay(context.Background(), good)
	if err != nil || p.State != "DECLINED" || p.Code != "SWITCH_BUSY" || !strings.Contains(p.Message, "No money has moved") {
		t.Fatalf("%+v %v", p, err)
	}
	// The customer may already have paid another way.
	if p, err = a.Retry(context.Background(), p.TxnID); err != nil || p.State != "DECLINED" || len(f.seen) != 1 {
		t.Fatalf("%+v %v, sent %d times", p, err, len(f.seen))
	}
}

// "Busy" describes one call. An earlier call with the same id may have been taken.
func TestABusyAnswerToARetryLeavesThePaymentInDoubt(t *testing.T) {
	a, f := setup(t, func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		switch n {
		case 1:
			return nil, errDown
		case 2:
			return nil, errBusy
		}
		return ok(r), nil
	})
	p, _ := a.Pay(context.Background(), good)
	if p, _ = a.Retry(context.Background(), p.TxnID); p.State != "UNKNOWN" {
		t.Fatalf("%+v", p)
	}
	if p, _ = a.Retry(context.Background(), p.TxnID); p.State != "SUCCESS" || f.seen[0].Header.TxnId != f.seen[2].Header.TxnId {
		t.Fatalf("%+v", p)
	}
}

func tryPay(t *testing.T, g *gw, id string) string {
	t.Helper()
	_, b := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	return b
}

func oneOrder(t *testing.T, g *gw) string {
	t.Helper()
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"499.00"}`)
	return orderID(b)
}

func TestAnOrderRefusedByABusySwitchCanBePaidAtOnce(t *testing.T) {
	g := newGW(t, false, func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if n == 1 {
			return nil, errBusy
		}
		return ok(r), nil
	})
	id := oneOrder(t, g)
	if b := tryPay(t, g, id); !strings.Contains(b, `"status":"FAILED"`) {
		t.Fatal(b)
	}
	if b := tryPay(t, g, id); !strings.Contains(b, `"status":"PAID"`) {
		t.Fatal(b)
	}
}

// The switch was down when the customer paid. The order must not say "being
// confirmed" for ever, and must not be payable while the first call could still land.
func TestAnOrderWhosePaymentNeverReachedTheSwitchCanBePaidAfterAWhile(t *testing.T) {
	g := newGW(t, false, func(n int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if n == 1 {
			return nil, errDown
		}
		return ok(r), nil
	})
	unknown := connect.NewError(connect.CodeNotFound, errors.New("not found"))
	status := unknown
	g.sw.status = func(string) (*openupiv1.GetTxnStatusResponse, error) { return nil, status }
	id := oneOrder(t, g)
	if b := tryPay(t, g, id); !strings.Contains(b, `"status":"PROCESSING"`) {
		t.Fatal(b)
	}
	g.advance(30 * time.Second)
	g.a.GatewayTick(context.Background())
	if b := tryPay(t, g, id); !strings.Contains(b, "already paid or being confirmed") {
		t.Fatalf("payable too early: %s", b)
	}
	// A switch that cannot answer is not one that says it has no such payment.
	g.sw.mu.Lock()
	status = errDown
	g.sw.mu.Unlock()
	g.advance(3 * time.Minute)
	g.a.GatewayTick(context.Background())
	if b := tryPay(t, g, id); !strings.Contains(b, "already paid or being confirmed") {
		t.Fatalf("payable while the switch cannot be asked: %s", b)
	}
	g.sw.mu.Lock()
	status = unknown
	g.sw.mu.Unlock()
	g.a.GatewayTick(context.Background())
	if b := tryPay(t, g, id); !strings.Contains(b, `"status":"PAID"`) {
		t.Fatal(b)
	}
	if n := len(g.sw.seen); n != 2 || g.sw.seen[0].Header.TxnId == g.sw.seen[1].Header.TxnId {
		t.Fatalf("sent %d payments", n)
	}
}

func TestThePSPsMetrics(t *testing.T) {
	a, _ := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil })
	reg := metrics.New()
	a.SetMetrics(reg)
	for _, path := range []string{"/api/config", "/api/no-such-thing"} {
		a.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	var out strings.Builder
	reg.Write(context.Background(), &out)
	for _, want := range []string{`psp_requests_total{area="payer",status="2xx"} 1`, `psp_requests_total{area="payer",status="4xx"} 1`, "psp_orders_in_memory 0", "psp_webhooks_waiting 0"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, out.String())
		}
	}
}
