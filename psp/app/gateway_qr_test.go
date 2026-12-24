package app_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/core/upiqr"
)

func publicLink(t *testing.T, g *gw, id string) string {
	t.Helper()
	_, b := g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")
	var v struct {
		UPILink string `json:"upiLink"`
	}
	json.Unmarshal([]byte(b), &v)
	return v.UPILink
}

func resolve(t *testing.T, g *gw, link string) map[string]string {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"link": link})
	c, body := g.do(t, "POST", "/api/qr/resolve", "", string(b))
	if c != 200 {
		t.Fatalf("resolve: %d %s", c, body)
	}
	out := map[string]string{}
	json.Unmarshal([]byte(body), &out)
	return out
}

func TestAnOpenOrderHasAStandardUPICodeForItsShopAmountAndId(t *testing.T) {
	g := newGW(t, false, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"Q1","amount":"499.50","note":"Blue mug"}`)
	id := orderID(b)
	link := publicLink(t, g, id)
	l, err := upiqr.Parse(link)
	if err != nil {
		t.Fatalf("the link is not a valid upi://pay link: %q %v", link, err)
	}
	if l.PayeeVPA != "shop@beta" || l.AmountMinor != 49950 || l.Ref != id || l.PayeeName != "Shop" || l.Note != "Blue mug" {
		t.Fatalf("link fields: %+v", l)
	}
	if !strings.Contains(link, "cu=INR") {
		t.Fatalf("currency missing: %s", link)
	}
	resp, err := http.Get(g.ts.URL + "/gw/v1/public/orders/" + id + "/qr")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("qr image: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestAPaidExpiredOrCancelledOrderHasNoCode(t *testing.T) {
	g := newGW(t, false, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"Q2","amount":"10.00"}`)
	paid := orderID(b)
	g.do(t, "POST", "/gw/v1/public/orders/"+paid+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	_, b = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"Q3","amount":"10.00"}`)
	cancelled := orderID(b)
	g.do(t, "POST", "/gw/v1/orders/"+cancelled+"/cancel", key, "")
	_, b = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"Q4","amount":"10.00","ttlSeconds":60}`)
	expired := orderID(b)
	g.advance(2 * time.Minute)
	for name, id := range map[string]string{"paid": paid, "cancelled": cancelled, "expired": expired, "unknown": "order_nope"} {
		if l := publicLink(t, g, id); l != "" {
			t.Errorf("%s order still offers a code: %s", name, l)
		}
		if c, _ := g.do(t, "GET", "/gw/v1/public/orders/"+id+"/qr", "", ""); c != 404 {
			t.Errorf("%s order image: %d", name, c)
		}
	}
}

func TestAScannedOrderCodePaysThatOrderOnceThroughCheckout(t *testing.T) {
	g := newGW(t, false, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"Q5","amount":"25.00"}`)
	id := orderID(b)
	link := publicLink(t, g, id)
	if r := resolve(t, g, link); r["order"] != id || r["payee"] != "shop@beta" || r["amount"] != "25.00" {
		t.Fatalf("resolve did not name the order: %v", r)
	}
	c, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	if c != 200 || !strings.Contains(pb, `"status":"PAID"`) {
		t.Fatalf("pay: %d %s", c, pb)
	}
	if got := resolve(t, g, link)["order"]; got != "" {
		t.Fatal("a paid order is still offered to the payer app")
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 409 || len(g.sw.seen) != 1 {
		t.Fatalf("a second scan paid again: %d, %d payments", c, len(g.sw.seen))
	}
}

func TestALinkThatDoesNotMatchTheOrderExactlyIsAPlainPayment(t *testing.T) {
	g := newGW(t, false, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"Q6","amount":"25.00"}`)
	id := orderID(b)
	for name, l := range map[string]upiqr.Link{
		"other amount":  {PayeeVPA: "shop@beta", AmountMinor: 2400, Ref: id},
		"no amount":     {PayeeVPA: "shop@beta", Ref: id},
		"other payee":   {PayeeVPA: "eve@beta", AmountMinor: 2500, Ref: id},
		"unknown order": {PayeeVPA: "shop@beta", AmountMinor: 2500, Ref: "order_0000"},
	} {
		s, err := l.Build()
		if err != nil {
			t.Fatal(err)
		}
		if got := resolve(t, g, s)["order"]; got != "" {
			t.Errorf("%s: the link was tied to order %s", name, got)
		}
	}
	// The exact link of an order stops naming it once the order has expired.
	link := publicLink(t, g, id)
	g.advance(2 * time.Hour)
	if got := resolve(t, g, link)["order"]; got != "" {
		t.Errorf("an expired order was offered: %s", got)
	}
}

func TestTheShopsStaticCodeNeedsTheShopAndHasNoAmount(t *testing.T) {
	g := newGW(t, false, paidReply)
	if c, _ := g.do(t, "GET", "/gw/v1/shop/qr?format=link", "", ""); c != 401 {
		t.Fatalf("anonymous static code: %d", c)
	}
	c, b := g.do(t, "GET", "/gw/v1/shop/qr?format=link", key, "")
	var v struct{ Link, VPA string }
	json.Unmarshal([]byte(b), &v)
	l, err := upiqr.Parse(v.Link)
	if c != 200 || err != nil || l.PayeeVPA != "shop@beta" || l.AmountMinor != 0 || l.Ref != "" {
		t.Fatalf("static code: %d %s %+v %v", c, b, l, err)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/shop/qr", key, ""); c != 200 {
		t.Fatalf("static image: %d", c)
	}
}
