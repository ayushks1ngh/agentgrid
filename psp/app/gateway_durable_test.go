package app_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
)

func paidReply(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil }

func newDurable(t *testing.T, otp bool, reply func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error)) (*gw, *app.MemoryOrderStore) {
	t.Helper()
	g := newGW(t, otp, reply)
	st := app.NewMemoryOrderStore()
	g.cfg.Gateway.Store = st
	g.start(t) // a fresh process that uses the store
	return g, st
}

func (g *gw) restart(t *testing.T) { t.Helper(); g.start(t) }

func TestAnOrderAndItsPhoneCodeLimitsSurviveARestart(t *testing.T) {
	g, _ := newDurable(t, true, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"phone":"+919876543210"}`)
	code := regexp.MustCompile(`\d{6}`).FindString(g.note.last)
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	for i := 0; i < 4; i++ {
		g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+wrong+`"}`)
	}

	g.restart(t)

	if c, b2 := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`); c != 200 || orderID(b2) != id {
		t.Fatalf("the shop's retry after a restart must find the same order: %d %s", c, b2)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"11"}`); c != 409 {
		t.Fatalf("the amount check must survive a restart, got %d", c)
	}
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+wrong+`"}`) // the fifth wrong try, after the restart
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+code+`"}`); c != 400 {
		t.Fatalf("five wrong tries across a restart must burn the code, got %d", c)
	}
}

func TestAWebhookStillOwedIsDeliveredAfterARestartWithTheSameBody(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	g.hook.code = 500
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	ctx := context.Background()
	g.a.GatewayTick(ctx)
	if g.hook.n() != 1 {
		t.Fatalf("first attempt: %d", g.hook.n())
	}

	g.restart(t) // the process dies with the webhook undelivered
	g.hook.mu.Lock()
	g.hook.code = 200
	g.hook.mu.Unlock()
	g.advance(10 * time.Second)
	g.a.GatewayTick(ctx)
	if g.hook.n() != 2 || g.hook.got[0].body != g.hook.got[1].body || g.hook.got[0].h.Get("X-Gateway-Delivery-Id") != g.hook.got[1].h.Get("X-Gateway-Delivery-Id") {
		t.Fatalf("the owed webhook must be delivered after the restart with the same body and delivery id: %d deliveries", g.hook.n())
	}

	g.restart(t) // and once delivered, a restart must not send it again
	g.advance(time.Hour)
	g.a.GatewayTick(ctx)
	if g.hook.n() != 2 {
		t.Fatalf("a delivered webhook was sent again after a restart: %d", g.hook.n())
	}
	if c, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, ""); c != 200 || !strings.Contains(gb, `"status":"PAID"`) {
		t.Fatalf("a paid order must still be paid after a restart: %d %s", c, gb)
	}
}

// seedAttempt stores an order whose payment was about to be sent when the PSP died:
// the attempt is saved, the switch may or may not have received the payment.
func seedAttempt(t *testing.T, g *gw, st *app.MemoryOrderStore, txn string) string {
	t.Helper()
	g.mu.Lock()
	now := g.now
	g.mu.Unlock()
	rec := app.OrderRecord{ID: "order_" + strings.Repeat("a", 24), MerchantID: "m1", Merchant: "Shop", OrderID: "R1", Amount: 1000, Status: "PROCESSING",
		CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute), Attempts: []app.Attempt{{TxnID: txn, State: "SENDING", At: now}}}
	if err := st.Save(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	g.restart(t)
	return rec.ID
}

func setStatus(g *gw, f func(string) (*openupiv1.GetTxnStatusResponse, error)) {
	g.sw.mu.Lock()
	g.sw.status = f
	g.sw.mu.Unlock()
}

func status(t *testing.T, g *gw, id string) string {
	t.Helper()
	_, b := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	return regexp.MustCompile(`"status":"([A-Z]+)"`).FindStringSubmatch(b)[1]
}

// A crash after the attempt was saved and before the payment was sent leaves an
// attempt the switch may never have heard of. It must not stay PROCESSING for
// ever (the customer could never pay), and it must not be given up on while the
// payment could still be starting, or the customer could pay twice.
func TestAnAttemptTheSwitchNeverReceivedIsAbandonedOnlyAfterTheGrace(t *testing.T) {
	g, st := newDurable(t, false, paidReply)
	setStatus(g, func(string) (*openupiv1.GetTxnStatusResponse, error) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("no such transaction"))
	})
	id := seedAttempt(t, g, st, "txn-lost")
	ctx := context.Background()

	g.a.GatewayTick(ctx)
	if s := status(t, g, id); s != "PROCESSING" {
		t.Fatalf("inside the grace the payment may still be starting: %s", s)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 409 {
		t.Fatalf("a second payment while the first may be starting must be refused, got %d", c)
	}
	g.advance(3 * time.Minute)
	g.a.GatewayTick(ctx)
	if s := status(t, g, id); s != "FAILED" {
		t.Fatalf("an attempt the switch never received must end as failed so the order can be paid again: %s", s)
	}
	if len(g.sw.seen) != 0 {
		t.Fatalf("the PSP must not have sent anything itself: %d payments", len(g.sw.seen))
	}
	if _, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); !strings.Contains(pb, `"status":"PAID"`) {
		t.Fatalf("the customer must be able to pay again: %s", pb)
	}
}

func TestAnAttemptTheSwitchDidPayIsFoundAfterARestart(t *testing.T) {
	g, st := newDurable(t, false, paidReply)
	setStatus(g, func(string) (*openupiv1.GetTxnStatusResponse, error) {
		return &openupiv1.GetTxnStatusResponse{State: openupiv1.TxnState_TXN_STATE_SUCCESS, Code: openupiv1.ResponseCode_RESPONSE_CODE_OK}, nil
	})
	id := seedAttempt(t, g, st, "txn-paid")
	g.a.GatewayTick(context.Background())
	if s := status(t, g, id); s != "PAID" {
		t.Fatalf("a payment the switch completed while the PSP was down must make the order paid: %s", s)
	}
	g.a.GatewayTick(context.Background())
	if g.hook.n() != 1 || !strings.Contains(g.hook.got[0].body, `"event":"order.paid"`) || !strings.Contains(g.hook.got[0].body, `"paymentId":"txn-paid"`) {
		t.Fatalf("the shop must be told: %d deliveries", g.hook.n())
	}
}

func TestAnUnreachableSwitchNeverAbandonsAnAttempt(t *testing.T) {
	g, st := newDurable(t, false, paidReply)
	setStatus(g, func(string) (*openupiv1.GetTxnStatusResponse, error) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("switch down"))
	})
	id := seedAttempt(t, g, st, "txn-unknown")
	g.advance(time.Hour)
	g.a.GatewayTick(context.Background())
	if s := status(t, g, id); s != "PROCESSING" {
		t.Fatalf("not knowing is not the same as not having started: %s", s)
	}
}

func TestAnOrderThatCannotBeSavedIsNotHandedOutAndAPaymentIsNotSent(t *testing.T) {
	g, st := newDurable(t, false, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)

	st.Fail = errors.New("database down")
	if c, _ := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A2","amount":"10"}`); c != 500 {
		t.Fatalf("an order that cannot be saved must not be created, got %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c == 200 || len(g.sw.seen) != 0 {
		t.Fatalf("a payment must not be sent if its attempt cannot be saved first: %d, %d sent", c, len(g.sw.seen))
	}
	st.Fail = nil
	if _, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); !strings.Contains(pb, `"status":"PAID"`) {
		t.Fatalf("once the store is back the order can be paid: %s", pb)
	}
}

// A store that fails a later write must not lose the change: the order stays marked
// and the next tick writes it again.
func TestAStoreThatWasDownCatchesUpOnTheNextTick(t *testing.T) {
	g, st := newDurable(t, false, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	st.Fail = errors.New("database down")
	g.a.GatewayTick(context.Background()) // delivers the webhook; saving that fact fails
	st.Fail = nil
	g.a.GatewayTick(context.Background()) // writes it again
	g.restart(t)
	g.advance(time.Hour)
	n := g.hook.n()
	g.a.GatewayTick(context.Background())
	if g.hook.n() != n {
		t.Fatalf("a webhook delivered while the store was down was sent again after the restart: %d -> %d", n, g.hook.n())
	}
}

func TestTwoCheckoutsAtOnceMakeOnePayment(t *testing.T) {
	g, _ := newDurable(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		time.Sleep(100 * time.Millisecond) // a slow switch, so the second click arrives while the first is in flight
		return ok(nil), nil
	})
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
		}()
	}
	wg.Wait()
	g.sw.mu.Lock()
	n := len(g.sw.seen)
	g.sw.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d payments for one order, want exactly 1", n)
	}
}
