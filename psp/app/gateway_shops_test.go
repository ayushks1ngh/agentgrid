package app_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

// ADR-096: a shop made at sign-up is a sandbox shop: test mode only, saved, and no live key.
func TestASandboxShopIsTestOnlyAndSurvivesARestart(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	id, err := g.a.CreateSandboxShop("Chai.Corner+x@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(id, "chai-corner-x-") {
		t.Fatalf("id should start from the email's name: %s", id)
	}
	if err := g.a.NameShop(id, "  Chai Corner  "); err != nil {
		t.Fatal(err)
	}
	if err := g.a.NameShop("m1", "Not mine"); err == nil {
		t.Fatal("an operator's shop must not be renamed here")
	}
	if err := g.a.NameShop(id, ""); err == nil {
		t.Fatal("an empty name was taken")
	}

	g.restart(t)

	key, _, err := g.a.IssueTestKey(app.Merchant{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	c, b := g.do(t, "GET", "/gw/v1/shop", key, "")
	if c != 200 || !strings.Contains(b, `"sandbox":true`) || !strings.Contains(b, `"name":"Chai Corner"`) {
		t.Fatalf("the shop after a restart: %d %s", c, b)
	}
	c, b = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"S1","amount":"1.00"}`)
	if c != 200 || !strings.Contains(b, `"test":true`) {
		t.Fatalf("a sandbox order must be a test order: %d %s", c, b)
	}
	if c, b := g.do(t, "POST", "/gw/v1/keys/rotate", key, `{"graceHours":0}`); c == 200 {
		t.Fatalf("a sandbox shop got a live key: %s", b)
	}
	if _, _, err := g.a.RotateKey(app.Merchant{ID: id, Sandbox: true}, 0); !errors.Is(err, app.ErrSandboxShop) {
		t.Fatalf("rotate: %v", err)
	}
	// The operator's shop is untouched.
	if c, b := g.do(t, "GET", "/gw/v1/shop", "k_test_123", ""); c != 200 || strings.Contains(b, `"sandbox":true`) {
		t.Fatalf("the configured shop: %d %s", c, b)
	}
}
