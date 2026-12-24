package app_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func opsGW(t *testing.T) *gw {
	t.Helper()
	g := newGW(t, false, paidReply)
	g.cfg.Gateway.OpsToken = "ops-token"
	g.start(t)
	return g
}

func summary(t *testing.T, g *gw, tok string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", g.ts.URL+"/gw/ops/summary", nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestTheOperatorSummaryNeedsItsTokenAndNotOthers(t *testing.T) {
	g := opsGW(t)
	for name, tok := range map[string]string{"none": "", "wrong": "nope", "a shop's api key": key} {
		if c, _ := summary(t, g, tok); c != 401 {
			t.Errorf("%s: got %d, want 401", name, c)
		}
	}
	if c, _ := summary(t, g, "ops-token"); c != 200 {
		t.Fatalf("the operator token: %d", c)
	}
	// The operator token is not a shop key.
	if c, _ := g.do(t, "GET", "/gw/v1/orders", "ops-token", ""); c != 401 {
		t.Fatalf("the operator token must not work as a shop key: %d", c)
	}
}

func TestWithNoOperatorTokenThereIsNoSummaryRoute(t *testing.T) {
	g := newGW(t, false, paidReply) // OpsToken unset
	if c, _ := summary(t, g, "anything"); c != 404 {
		t.Fatalf("got %d, want 404", c)
	}
}

func TestThePeopleFacingPortNeverServesTheOperatorSummary(t *testing.T) {
	g := opsGW(t)
	ui := httptest.NewServer(g.a.UIHandler())
	defer ui.Close()
	req, _ := http.NewRequest("GET", ui.URL+"/gw/ops/summary", nil)
	req.Header.Set("Authorization", "Bearer ops-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("the ingress-facing port answered the operator summary: %d", resp.StatusCode)
	}
}

func TestTheSummaryCountsOrdersMoneyWebhooksAndMasksThePayer(t *testing.T) {
	g := opsGW(t)
	g.hook.code = 500
	id, _ := payOrder(t, g, "A1")                                          // paid, webhook owed
	g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"B1","amount":"5"}`) // open
	refund(t, g, id, `{"refundId":"R1","amount":"4.00","pin":"7777"}`)
	g.a.GatewayTick(context.Background())
	g.advance(61 * time.Minute)
	g.a.GatewayTick(context.Background()) // gives up on the owed webhooks

	c, body := summary(t, g, "ops-token")
	if c != 200 {
		t.Fatal(c)
	}
	for _, want := range []string{`"orderTotals":{"EXPIRED":1,"PAID":1}`, `"refundedPaise":400`, `"paidLast24hPaise":1000`, `"ABANDONED":`, `"payer":"a***@alpha"`, `"name":"Shop"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the summary lacks %s:\n%s", want, body)
		}
	}
	// What must never appear: the payer in full, keys, PINs, secrets, phones, links.
	for _, bad := range []string{"alice@alpha", "7777", "whsec", key, "keySha256", "webhookSecret", "+91", "/pay/", "checkoutUrl"} {
		if strings.Contains(body, bad) {
			t.Errorf("the summary contains %q", bad)
		}
	}
}

func TestTheOperatorPaymentsListHasTransactionIdsAndNothingSecret(t *testing.T) {
	g := opsGW(t)
	id, txn := payOrder(t, g, "A1")
	refund(t, g, id, `{"refundId":"R1","amount":"4.00","pin":"7777"}`)
	get := func(path, tok string) (int, string) {
		req, _ := http.NewRequest("GET", g.ts.URL+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if c, _ := get("/gw/ops/payments", ""); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c, _ := get("/gw/ops/payments", key); c != 401 {
		t.Fatalf("a shop key: %d", c)
	}
	c, body := get("/gw/ops/payments", "ops-token")
	if c != 200 || !strings.Contains(body, `"txnId":"`+txn+`"`) || !strings.Contains(body, `"orderRef":"A1"`) || !strings.Contains(body, `"state":"SUCCESS"`) ||
		!strings.Contains(body, `"refundId":"R1"`) || !strings.Contains(body, `"amountPaise":400`) {
		t.Fatalf("%d %s", c, body)
	}
	for _, bad := range []string{"alice@alpha", "7777", "whsec", key, "keySha256", "+91"} {
		if strings.Contains(body, bad) {
			t.Errorf("the list contains %q", bad)
		}
	}
	if c, b := get("/gw/ops/payments?since=2099-01-01T00:00:00Z", "ops-token"); c != 200 || strings.Contains(b, "A1") {
		t.Fatalf("since filter: %d %s", c, b)
	}
	if c, _ := get("/gw/ops/payments?since=yesterday", "ops-token"); c != 400 {
		t.Fatalf("a bad since: %d", c)
	}
	ui := httptest.NewServer(g.a.UIHandler())
	defer ui.Close()
	resp, _ := http.Get(ui.URL + "/gw/ops/payments")
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("the people-facing port served the list: %d", resp.StatusCode)
	}
}
