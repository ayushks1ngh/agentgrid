package app_test

import (
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

// ADR-101: a sandbox shop asks to go live with its details; the operator approves, asks for
// changes or refuses; approval takes it out of the sandbox, and it all survives a restart.
func TestASandboxShopGoesLiveOnlyWhenTheOperatorApproves(t *testing.T) {
	g := newGW(t, false, paidReply)
	g.cfg.Gateway.OpsToken = "ops-token"
	g.cfg.Gateway.Store = app.NewMemoryOrderStore()
	g.start(t)
	id, err := g.a.CreateSandboxShop("asha@example.com")
	if err != nil {
		t.Fatal(err)
	}
	shop := func() app.Merchant {
		key, _, _ := g.a.IssueTestKey(app.Merchant{ID: id})
		_, b := g.do(t, "GET", "/gw/v1/shop", key, "")
		return app.Merchant{ID: id, Sandbox: strings.Contains(b, `"sandbox":true`)}
	}
	good := app.Activation{LegalName: "Chai Corner LLP", BusinessType: "llp", PAN: "abcde1234f", GSTIN: "27ABCDE1234F1Z5",
		Address: "12 MG Road", City: "Pune", StateName: "Maharashtra", PIN: "411001", Sells: "Tea and snacks",
		Phone: "+91 98765 43210", Holder: "Chai Corner LLP", Account: "123456789012", IFSC: "hdfc0001234"}

	// A key cannot send it: only a person signed in to the console.
	key, _, _ := g.a.IssueTestKey(app.Merchant{ID: id})
	if c, _ := g.do(t, "POST", "/gw/v1/activation", key, `{"legalName":"x","submit":true}`); c != 403 {
		t.Fatalf("a key sent the activation: %d", c)
	}
	bad := good
	bad.PAN, bad.IFSC = "12345", "HDFC1234"
	if _, err := g.a.SaveActivation(shop(), "asha@example.com", bad, true); err == nil || !strings.Contains(err.Error(), "PAN") || !strings.Contains(err.Error(), "IFSC") {
		t.Fatalf("a bad PAN and IFSC were taken: %v", err)
	}
	mismatch := good
	mismatch.GSTIN = "27ZZZZZ9999Z1Z5"
	if _, err := g.a.SaveActivation(shop(), "asha@example.com", mismatch, true); err == nil {
		t.Fatal("a GSTIN for another PAN was taken")
	}
	x, err := g.a.SaveActivation(shop(), "asha@example.com", good, true)
	if err != nil || x.State != "submitted" || x.PAN != "ABCDE1234F" || x.Account != "••••••••9012" {
		t.Fatalf("submit: %v %+v", err, x)
	}
	if _, err := g.a.SaveActivation(shop(), "asha@example.com", good, true); err == nil {
		t.Fatal("a request under review was changed")
	}

	// The operator sees it, with the account masked, and asks for a change.
	if c, b := g.do(t, "GET", "/gw/ops/activations", "ops-token", ""); c != 200 || !strings.Contains(b, `"state":"submitted"`) || strings.Contains(b, "123456789012") {
		t.Fatalf("operator list: %d %s", c, b)
	}
	if c, _ := g.do(t, "GET", "/gw/ops/activations", key, ""); c != 401 {
		t.Fatal("a shop key read the operator's list")
	}
	if c, _ := g.do(t, "POST", "/gw/ops/activations/"+id+"/decide", "ops-token", `{"decision":"changes"}`); c != 400 {
		t.Fatal("changes were asked for without saying which")
	}
	if c, b := g.do(t, "POST", "/gw/ops/activations/"+id+"/decide", "ops-token", `{"decision":"changes","note":"Upload a cancelled cheque","by":"ops@agentgrid"}`); c != 200 || !strings.Contains(b, "changes_requested") {
		t.Fatalf("changes: %d %s", c, b)
	}
	// The shop sends it again, with the masked account number left as it was shown.
	again := good
	again.Account = x.Account
	if x, err := g.a.SaveActivation(shop(), "asha@example.com", again, true); err != nil || x.Account != "••••••••9012" {
		t.Fatalf("resubmit keeping the account: %v %+v", err, x)
	}
	if !shop().Sandbox {
		t.Fatal("the shop left the sandbox before approval")
	}
	if c, b := g.do(t, "POST", "/gw/ops/activations/"+id+"/decide", "ops-token", `{"decision":"approve","by":"ops@agentgrid"}`); c != 200 || !strings.Contains(b, `"approved"`) {
		t.Fatalf("approve: %d %s", c, b)
	}

	g.restart(t)
	if shop().Sandbox {
		t.Fatal("the approved shop is still in the sandbox after a restart")
	}
	if c, b := g.do(t, "GET", "/gw/v1/activation", key, ""); c != 200 || !strings.Contains(b, `"state":"approved"`) || !strings.Contains(b, `"sandbox":false`) {
		t.Fatalf("the shop's view: %d %s", c, b)
	}
	if _, err := g.a.SaveActivation(app.Merchant{ID: id}, "asha@example.com", good, true); err == nil {
		t.Fatal("a live shop sent another request")
	}
}
