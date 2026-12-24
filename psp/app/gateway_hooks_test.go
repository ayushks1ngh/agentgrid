package app_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
)

func events(g *gw) []string {
	g.hook.mu.Lock()
	defer g.hook.mu.Unlock()
	var out []string
	for _, h := range g.hook.got {
		out = append(out, h.h.Get("X-Gateway-Event"))
	}
	return out
}

func payOrder(t *testing.T, g *gw, ref string) (id, txn string) {
	t.Helper()
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"`+ref+`","amount":"10"}`)
	id = orderID(b)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	return id, regexp.MustCompile(`"paymentIds":\["([0-9a-f]+)"`).FindStringSubmatch(gb)[1]
}

// A payment that is reversed after it was paid makes a second webhook. If the first has
// not been delivered yet, it must not be replaced by the second (the shop would never
// hear it was paid), and the two must arrive in the order they happened.
func TestWebhooksForOneOrderAreKeptAndDeliveredInOrder(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.hook.code = 500
	id, txn := payOrder(t, g, "A1")
	ctx := context.Background()
	g.a.GatewayTick(ctx) // the shop's server is down: order.paid is owed

	if _, err := g.a.NotifyStatus(ctx, connect.NewRequest(&openupiv1.NotifyStatusRequest{
		Header: &openupiv1.Header{TxnId: txn, MsgId: "n1"}, State: openupiv1.TxnState_TXN_STATE_REVERSED, Seq: 9})); err != nil {
		t.Fatal(err)
	}
	_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	if !strings.Contains(gb, `"status":"REVERSED"`) || strings.Count(gb, `"deliveryId"`) != 2 {
		t.Fatalf("both webhooks must be kept: %s", gb)
	}

	g.hook.mu.Lock()
	g.hook.code = 200
	g.hook.mu.Unlock()
	g.advance(10 * time.Second)
	g.a.GatewayTick(ctx)
	g.advance(10 * time.Second)
	g.a.GatewayTick(ctx)
	got := events(g)
	// The failed first try of paid, then paid delivered, then reversed.
	if len(got) != 3 || got[0] != "order.paid" || got[1] != "order.paid" || got[2] != "order.reversed" {
		t.Fatalf("the shop must hear paid, then reversed: %v", got)
	}
}

func TestAShopSeesItsFailingWebhooksAndCanResendAbandonedOnes(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.hook.code = 500
	id, _ := payOrder(t, g, "A1")
	ctx := context.Background()
	g.a.GatewayTick(ctx)

	_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	if !strings.Contains(gb, `"status":"PENDING"`) || !strings.Contains(gb, `"lastError":"HTTP 500"`) || !strings.Contains(gb, `"attempts":1`) {
		t.Fatalf("a failing webhook must show its state and why: %s", gb)
	}
	if strings.Contains(gb, "whsec") {
		t.Fatal("the signing secret appeared in the shop's view")
	}

	g.advance(61 * time.Minute)
	g.a.GatewayTick(ctx)
	c, lb := g.do(t, "GET", "/gw/v1/webhooks?status=abandoned", key, "")
	if c != 200 || !strings.Contains(lb, `"status":"ABANDONED"`) || !strings.Contains(lb, `"orderId":"A1"`) {
		t.Fatalf("an abandoned webhook must be listed: %d %s", c, lb)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/webhooks?status=nonsense", key, ""); c != 400 {
		t.Fatalf("a bad status filter: %d", c)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/webhooks", "", ""); c != 401 {
		t.Fatalf("the list needs the key: %d", c)
	}
	delivery := regexp.MustCompile(`"deliveryId":"([^"]+)"`).FindStringSubmatch(lb)[1]

	g.hook.mu.Lock()
	g.hook.code = 200
	g.hook.mu.Unlock()
	if c, rb := g.do(t, "POST", "/gw/v1/orders/"+id+"/webhooks/"+delivery+"/resend", key, ""); c != 200 || !strings.Contains(rb, `"status":"PENDING"`) {
		t.Fatalf("resend: %d %s", c, rb)
	}
	first := g.hook.n()
	g.a.GatewayTick(ctx)
	if g.hook.n() != first+1 || g.hook.got[0].body != g.hook.got[first].body {
		t.Fatalf("a resend must send the same body again: %d -> %d", first, g.hook.n())
	}
	_, lb = g.do(t, "GET", "/gw/v1/webhooks?status=delivered", key, "")
	if !strings.Contains(lb, `"status":"DELIVERED"`) {
		t.Fatalf("delivered after the resend: %s", lb)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/orders/"+id+"/webhooks/"+delivery+"/resend", key, ""); c != 409 {
		t.Fatalf("a delivered webhook must not be resent, got %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/orders/"+id+"/webhooks/nope/resend", key, ""); c != 404 {
		t.Fatalf("an unknown delivery: %d", c)
	}
}

func TestAShopCannotSeeOrResendAnothersWebhooks(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.hook.code = 500
	id, _ := payOrder(t, g, "A1")
	g.a.GatewayTick(context.Background())
	other := app.Merchant{ID: "other", Name: "Other", VPA: "o@beta"}
	if n := len(g.a.Webhooks(other, "")); n != 0 {
		t.Fatalf("another shop sees %d webhooks", n)
	}
	if _, err := g.a.ResendWebhook(other, id, id+":order.paid"); err == nil {
		t.Fatal("another shop resent a webhook")
	}
}

func TestTheShopIsToldWhyAWebhookFailsWithoutAnythingFromItsResponse(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.cfg.Gateway.Merchants[0].WebhookURL = "http://127.0.0.1:1/hook" // nothing listens there
	g.start(t)
	id, _ := payOrder(t, g, "A1")
	g.a.GatewayTick(context.Background())
	_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	if !strings.Contains(gb, `"lastError":"could not connect"`) {
		t.Fatalf("%s", gb)
	}
}

// Orders saved by the first version carried a single webhook; they must still be delivered.
func TestAnOrderSavedWithTheOldSingleWebhookIsStillDelivered(t *testing.T) {
	g, st := newDurable(t, false, paidReply)
	now := g.now
	body := `{"event":"order.paid","orderId":"R1"}`
	st.Save(context.Background(), app.OrderRecord{ID: "order_" + strings.Repeat("b", 24), MerchantID: "m1", Merchant: "Shop", OrderID: "R1", Amount: 1000, Status: "PAID",
		CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute), EverPaid: true, LastHook: "PAID",
		Attempts: []app.Attempt{{TxnID: "t1", State: "SUCCESS", At: now}},
		Hook:     &app.HookRecord{ID: "order_" + strings.Repeat("b", 24) + ":order.paid", Event: "order.paid", Body: []byte(body), Made: now, Next: now}})
	g.restart(t)
	g.a.GatewayTick(context.Background())
	if g.hook.n() != 1 || g.hook.got[0].body != body {
		t.Fatalf("the single webhook from an older order was not delivered: %d", g.hook.n())
	}
}
