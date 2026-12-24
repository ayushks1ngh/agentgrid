package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/backoffice/gatewayops"
	"github.com/ayushks1ngh/npci/backoffice/shoprecon"
)

type fakeGW struct{ res []gatewayops.Result }

func (f fakeGW) Summaries(context.Context) []gatewayops.Result { return f.res }

func TestTheShopsPageNeedsAPersonOrTheReadTokenAndIsOffWithoutASource(t *testing.T) {
	c := &Console{Token: "t", ReadToken: "r"}
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()
	get := func(tok string) int {
		req, _ := http.NewRequest("GET", srv.URL+"/api/gateway", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if get("") != 401 || get("wrong") != 401 {
		t.Fatal("the page must need a credential")
	}
	if get("t") != 404 {
		t.Fatalf("with no source the page is off: %d", get("t"))
	}

	c.Gateway = fakeGW{[]gatewayops.Result{{PSP: "psp-alpha", Summary: []byte(`{"orderTotals":{"PAID":1}}`)}, {PSP: "psp-beta", Error: "could not be reached"}}}
	req, _ := http.NewRequest("GET", srv.URL+"/api/gateway", nil)
	req.Header.Set("Authorization", "Bearer t")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	if resp.StatusCode != 200 || !strings.Contains(body, `"psp":"psp-alpha"`) || !strings.Contains(body, `"orderTotals":{"PAID":1}`) || !strings.Contains(body, "could not be reached") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	// A change through this route is not possible: it is GET only.
	post, _ := http.NewRequest("POST", srv.URL+"/api/gateway", nil)
	post.Header.Set("Authorization", "Bearer t")
	post.Header.Set("X-Admin-User", "asha")
	pr, err := http.DefaultClient.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	pr.Body.Close()
	if pr.StatusCode == 200 {
		t.Fatalf("POST answered %d", pr.StatusCode)
	}
}

// With per-person credentials the shared token is not accepted anywhere, the Shops page included:
// the same rule as every other page (ADR-031).
func TestTheShopsPageHonoursPerPersonCredentials(t *testing.T) {
	users, err := NewUsers([]UserEntry{{ID: "asha", TokenSHA256: HashUserToken("asha-token")}})
	if err != nil {
		t.Fatal(err)
	}
	c := &Console{Users: users, Token: "shared", Gateway: fakeGW{[]gatewayops.Result{{PSP: "p", Summary: []byte(`{}`)}}}}
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()
	code := func(tok string) int {
		req, _ := http.NewRequest("GET", srv.URL+"/api/gateway", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code("asha-token") != 200 {
		t.Fatal("a person's own credential must work")
	}
	if code("shared") != 401 {
		t.Fatal("the shared token must not work once people have their own")
	}
}

type fakeRecon struct {
	sum shoprecon.Summary
	err error
	n   int
}

func (f *fakeRecon) Run(context.Context) (shoprecon.Summary, error) { f.n++; return f.sum, f.err }

// Running the shop reconciliation is a change (it raises and clears exceptions), so it needs a person:
// the agent plane's read and propose tokens must not be able to start it.
func TestTheShopReconciliationNeedsAPersonAndFailsWithoutInternals(t *testing.T) {
	rec := &fakeRecon{sum: shoprecon.Summary{Orders: 3, Raised: 1}}
	c := &Console{Token: "t", ReadToken: "r", ProposeToken: "p"}
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()
	post := func(tok, who string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/api/shops/reconcile", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if who != "" {
			req.Header.Set("X-Admin-User", who)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if post("t", "asha") != 404 {
		t.Fatal("off without a reconciler")
	}
	c.ShopRecon = rec
	for name, code := range map[string]int{"no credential": post("", "asha"), "the read token": post("r", "asha"), "the propose token": post("p", "asha")} {
		if code != 401 {
			t.Errorf("%s: got %d, want 401", name, code)
		}
	}
	if post("t", "") != 400 {
		t.Error("a change needs a named person")
	}
	if rec.n != 0 {
		t.Fatalf("it ran %d times for callers who should have been refused", rec.n)
	}
	if post("t", "asha") != 200 || rec.n != 1 {
		t.Fatalf("a named person must be able to run it (ran %d)", rec.n)
	}
	rec.err = errors.New("settlement store: password authentication failed for user postgres at 10.0.0.5")
	req, _ := http.NewRequest("POST", srv.URL+"/api/shops/reconcile", nil)
	req.Header.Set("Authorization", "Bearer t")
	req.Header.Set("X-Admin-User", "asha")
	resp, _ := http.DefaultClient.Do(req)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 500 || strings.Contains(string(raw), "password") || strings.Contains(string(raw), "10.0.0.5") {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
}
