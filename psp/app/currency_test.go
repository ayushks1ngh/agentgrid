package app_test

import (
	"context"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

func TestMoneyHasEachCurrencysOwnDecimals(t *testing.T) {
	for _, c := range []struct {
		cur, in string
		want    int64
	}{
		{"INR", "499.5", 49950}, {"INR", "499", 49900}, {"JPY", "500", 500}, {"BHD", "1.250", 1250}, {"BHD", "1.2", 1200}, {"EUR", "0.01", 1},
	} {
		got, err := app.ParseMoney(c.cur, c.in)
		if err != nil || got != c.want {
			t.Errorf("%s %s: %d %v, want %d", c.cur, c.in, got, err, c.want)
		}
	}
	for _, c := range [][2]string{{"JPY", "500.0"}, {"JPY", "500."}, {"INR", "1.234"}, {"BHD", "1.2345"}, {"INR", "1,000"}, {"INR", "-5"}, {"INR", "0"}, {"INR", "1e3"}, {"XYZ", "5"}, {"INR", ""}} {
		if _, err := app.ParseMoney(c[0], c[1]); err == nil {
			t.Errorf("%s %q was accepted", c[0], c[1])
		}
	}
	for _, c := range []struct {
		cur  string
		n    int64
		want string
	}{{"INR", 49900, "499.00"}, {"JPY", 500, "500"}, {"BHD", 1250, "1.250"}, {"", 105, "1.05"}, {"EUR", -150, "-1.50"}, {"INR", 5, "0.05"}} {
		if got := app.FormatMoney(c.cur, c.n); got != c.want {
			t.Errorf("FormatMoney(%s, %d) = %s, want %s", c.cur, c.n, got, c.want)
		}
	}
}

func TestAnOrderSaysItsCurrencyAndOnlyARailsCurrencyIsTaken(t *testing.T) {
	g := newGW(t, false, paidReply)
	if c, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"E1","amount":"10.00","currency":"EUR"}`); c != 400 || !strings.Contains(b, `"code":"CURRENCY_NOT_SUPPORTED"`) || !strings.Contains(b, "EUR") {
		t.Fatalf("a currency no rail takes: %d %s", c, b)
	}
	if c, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"E2","amount":"10.00","currency":"XYZ"}`); c != 400 || strings.Contains(b, "CURRENCY_NOT_SUPPORTED") {
		t.Fatalf("an unknown currency: %d %s", c, b)
	}
	c, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"I1","amount":"10.5","currency":"inr"}`)
	if c != 200 || !strings.Contains(b, `"currency":"INR"`) || !strings.Contains(b, `"amount":"10.50"`) {
		t.Fatalf("INR: %d %s", c, b)
	}
	if _, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"I2","amount":"10"}`); !strings.Contains(b, `"currency":"INR"`) {
		t.Fatalf("no currency means INR: %s", b)
	}
	id := orderID(b)
	if _, pub := g.do(t, "GET", "/gw/v1/public/orders/"+id, "", ""); !strings.Contains(pub, `"currency":"INR"`) {
		t.Fatalf("checkout is not told the currency: %s", pub)
	}
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	if g.hook.n() == 0 || !strings.Contains(g.hook.got[len(g.hook.got)-1].body, `"currency":"INR"`) {
		t.Fatalf("the webhook does not say the currency: %+v", g.hook.got)
	}
}
