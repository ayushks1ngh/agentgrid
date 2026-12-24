package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
)

type statusView struct {
	State string
	Parts []app.StatusPart
}

func pubStatus(t *testing.T, g *gw) statusView {
	t.Helper()
	c, b := g.do(t, "GET", "/gw/v1/public/status", "", "")
	if c != 200 {
		t.Fatalf("status: %d %s", c, b)
	}
	var s statusView
	if err := json.Unmarshal([]byte(b), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func part(s statusView, id string) app.StatusPart {
	for _, p := range s.Parts {
		if p.ID == id {
			return p
		}
	}
	return app.StatusPart{}
}

func TestStatusSaysPaymentsAreSlowWhenALivePaymentWaitsTooLong(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DEEMED}, nil
	})
	tk := testKey(t, g)
	tid := testOrder(t, g, tk, "T1")
	g.do(t, "POST", "/gw/v1/public/orders/"+tid+"/pay", "", `{"from":"deemed@sandbox","pin":"1234"}`)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(b)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	if s := pubStatus(t, g); s.State != "operational" {
		t.Fatalf("a payment that just started is not slow: %+v", s)
	}
	g.advance(4 * time.Minute)
	if s := pubStatus(t, g); s.State != "operational" {
		t.Fatalf("four minutes is within the wait: %+v", s)
	}
	g.advance(2 * time.Minute)
	s := pubStatus(t, g)
	if p := part(s, "payments"); s.State != "degraded" || p.State != "degraded" || !strings.Contains(p.Message, "not failed") {
		t.Fatalf("a live payment waiting six minutes: %+v", s)
	}
	_, raw := g.do(t, "GET", "/gw/v1/public/status", "", "")
	for _, secret := range []string{"A1", "alice", "Shop", "m1", "order_"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("the public status shows %q: %s", secret, raw)
		}
	}
}

func TestATestPaymentNeverMakesTheStatusSlow(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	id := testOrder(t, g, tk, "T1")
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"deemed@sandbox","pin":"1234"}`)
	g.advance(10 * time.Minute)
	if orderStatus(t, g, id) != "PROCESSING" {
		t.Fatal("the test payment should still be waiting")
	}
	if s := pubStatus(t, g); s.State != "operational" {
		t.Fatalf("a test payment changed the public status: %+v", s)
	}
}

func TestTheOperatorPostsAndClearsANotice(t *testing.T) {
	g := opsGW(t)
	if c, _ := g.do(t, "POST", "/gw/ops/status", "wrong", `{"part":"webhooks","state":"outage","message":"x"}`); c != 401 {
		t.Fatalf("a wrong token set the status: %d", c)
	}
	for _, bad := range []string{`{"part":"everything","state":"outage","message":"x"}`, `{"part":"webhooks","state":"on fire","message":"x"}`, `{"part":"webhooks","state":"outage","message":"  "}`, `{"part":"webhooks","state":"degraded","message":"` + strings.Repeat("x", 501) + `"}`} {
		if c, _ := g.do(t, "POST", "/gw/ops/status", "ops-token", bad); c != 400 {
			t.Fatalf("accepted %s: %d", bad, c)
		}
	}
	if c, b := g.do(t, "POST", "/gw/ops/status", "ops-token", `{"part":"webhooks","state":"outage","message":"Deliveries are paused while we move regions."}`); c != 200 {
		t.Fatalf("notice: %d %s", c, b)
	}
	s := pubStatus(t, g)
	if p := part(s, "webhooks"); s.State != "outage" || p.State != "outage" || p.Message != "Deliveries are paused while we move regions." || part(s, "api").State != "operational" {
		t.Fatalf("after the notice: %+v", s)
	}
	g.do(t, "POST", "/gw/ops/status", "ops-token", `{"part":"webhooks","state":"operational"}`)
	if s := pubStatus(t, g); s.State != "operational" || part(s, "webhooks").Message != "" {
		t.Fatalf("after clearing: %+v", s)
	}
	// The ingress port never takes operator calls.
	ui := httptest.NewServer(g.a.UIHandler())
	defer ui.Close()
	req, _ := http.NewRequest("POST", ui.URL+"/gw/ops/status", strings.NewReader(`{"part":"api","state":"outage","message":"x"}`))
	req.Header.Set("Authorization", "Bearer ops-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("the ingress took an operator notice: %d", resp.StatusCode)
	}
}

func TestTheStatusPageAndChangelogAreServed(t *testing.T) {
	g := newGW(t, false, paidReply)
	for path, want := range map[string]string{"/status": "/gw/v1/public/status", "/changelog": "Changelog"} {
		resp, err := http.Get(g.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(withScripts(t, string(b)), want) {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
}

func TestEveryAPIVersionHasAChangelogEntry(t *testing.T) {
	b, err := os.ReadFile("web/changelog.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range app.APIVersions {
		if !strings.Contains(string(b), `id="api-`+v+`"`) {
			t.Errorf("API version %s has no changelog entry (id=\"api-%s\")", v, v)
		}
	}
}
