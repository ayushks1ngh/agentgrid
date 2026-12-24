package app_test

import (
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

func TestAShopSetsItsBrandAndCustomersSeeIt(t *testing.T) {
	g, _ := newKeyed(t)
	g.cfg.Gateway.Merchants[0].BrandName = "Teal Goods"
	g.cfg.Gateway.Merchants[0].BrandColor = "#0f766e"
	g.start(t)
	if c, b := g.do(t, "POST", "/gw/v1/brand", key, `{"color":"#FF6600","radius":4,"font":"serif","appearance":"dark","receiptNote":"Thanks from {shop} for {amount} ({order}).","support":"help@teal.example"}`); c != 200 {
		t.Fatalf("set: %d %s", c, b)
	}
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	_, pub := g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")
	br, _ := decl(t, pub)["brand"].(map[string]any)
	if br["name"] != "Teal Goods" || br["color"] != "#ff6600" || br["radius"] != float64(4) || br["font"] != "serif" || br["appearance"] != "dark" || br["support"] != "help@teal.example" {
		t.Fatalf("the shop's brand over the operator's: %s", pub)
	}
	if strings.Contains(pub, "receipt") || strings.Contains(pub, "Thanks from") {
		t.Fatalf("the receipt shows before payment: %s", pub)
	}
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	_, pub = g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")
	if got := decl(t, pub)["receipt"]; got != "Thanks from Teal Goods for ₹10.00 ("+id+")." {
		t.Fatalf("receipt: %v", got)
	}
	// It survives a restart, and an empty field falls back to the operator's file.
	g.start(t)
	g.do(t, "POST", "/gw/v1/brand", key, `{"radius":0,"font":"serif"}`)
	_, b = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A2","amount":"10"}`)
	_, pub = g.do(t, "GET", "/gw/v1/public/orders/"+orderID(b), "", "")
	br, _ = decl(t, pub)["brand"].(map[string]any)
	if br["color"] != "#0f766e" || br["radius"] != float64(0) || br["appearance"] != nil {
		t.Fatalf("after clearing: %s", pub)
	}
	g.start(t)
	if _, got := g.do(t, "GET", "/gw/v1/brand", key, ""); !strings.Contains(got, `"font":"serif"`) || !strings.Contains(got, `"radius":0`) {
		t.Fatalf("not kept across a restart: %s", got)
	}
}

func TestABrandIsPlainTextAndFixedChoices(t *testing.T) {
	g := newGW(t, false, paidReply)
	for _, bad := range []string{
		`{"color":"red"}`, `{"color2":"#12345g"}`, `{"radius":25}`, `{"radius":-1}`, `{"font":"comic"}`, `{"appearance":"neon"}`,
		`{"receiptNote":"two\nlines"}`, `{"receiptNote":"` + strings.Repeat("x", 281) + `"}`, `{"support":"tab\there"}`,
		`{"logoUrl":"http://cdn.example/l.png"}`, `{"logoUrl":"javascript:alert(1)"}`, `{"name":"` + strings.Repeat("n", 61) + `"}`,
	} {
		if c, b := g.do(t, "POST", "/gw/v1/brand", key, bad); c != 400 {
			t.Errorf("accepted %s: %d %s", bad, c, b)
		}
	}
	if c, _ := g.do(t, "POST", "/gw/v1/brand", key, `{"receiptNote":"`+strings.Repeat("x", 280)+`","name":"`+strings.Repeat("n", 60)+`"}`); c != 200 {
		t.Fatalf("the longest allowed: %d", c)
	}
}

func TestOnlyOwnersAndAdminsSetTheBrand(t *testing.T) {
	g := newGW(t, false, paidReply)
	owner := &browser{g: g}
	owner.register(t, "owner@shop.example", key)
	fin := member(t, g, owner, "fin@shop.example", "finance")
	if c, _, _ := fin.do(t, "POST", "/gw/v1/brand", fin.csrf, `{"color":"#000000"}`); c != 403 {
		t.Fatalf("finance set the brand: %d", c)
	}
	if c, _, b := owner.do(t, "POST", "/gw/v1/brand", owner.csrf, `{"color":"#000000"}`); c != 200 {
		t.Fatalf("owner: %d %s", c, b)
	}
	rk := restricted(t, g, `["orders:read","orders:write"]`)
	if c, b := g.do(t, "POST", "/gw/v1/brand", rk, `{"color":"#ffffff"}`); c != 403 || !strings.Contains(b, "SCOPE_MISSING") {
		t.Fatalf("a restricted key set the brand: %d %s", c, b)
	}
}

func TestTheOperatorFileIsHeldToTheSameRules(t *testing.T) {
	g := newGW(t, false, paidReply)
	m := g.m()
	for name, set := range map[string]func(){
		"font":    func() { m.BrandFont = "comic" },
		"receipt": func() { m.ReceiptNote = "a\nb" },
		"radius":  func() { r := 99; m.BrandRadius = &r },
	} {
		m = g.m()
		set()
		if err := appValidate(m); err == nil {
			t.Errorf("%s: a bad file value was accepted", name)
		}
	}
}

func appValidate(m app.Merchant) error { return app.ValidateMerchants([]app.Merchant{m}) }
