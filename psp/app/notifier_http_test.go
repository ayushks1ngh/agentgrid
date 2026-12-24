package app_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

type bridge struct {
	mu   sync.Mutex
	hdr  http.Header
	body string
	n    int
	code int
}

func (b *bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	buf, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	b.hdr, b.body, b.n = r.Header.Clone(), string(buf), b.n+1
	code := b.code
	b.mu.Unlock()
	if code == 0 {
		code = 200
	}
	w.WriteHeader(code)
	io.WriteString(w, "secret internal detail from the provider")
}

func TestTheHTTPNotifierPostsTheMessageSignedAndWithItsToken(t *testing.T) {
	b := &bridge{}
	srv := httptest.NewServer(b)
	defer srv.Close()
	n, err := app.NewHTTPNotifier(srv.URL, "tok", "bridge-secret", true)
	if err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	n.Now = func() time.Time { return fixed }
	if err := n.Send(context.Background(), "+919876543210", "Your payment code is 123456."); err != nil {
		t.Fatal(err)
	}
	if b.hdr.Get("Authorization") != "Bearer tok" || b.hdr.Get("Content-Type") != "application/json" {
		t.Fatalf("headers: %v", b.hdr)
	}
	if !strings.Contains(b.body, `"to":"+919876543210"`) || !strings.Contains(b.body, "123456") || !strings.Contains(b.body, `"purpose":"checkout_otp"`) {
		t.Fatalf("body: %s", b.body)
	}
	_, want := app.Sign("bridge-secret", b.hdr.Get("X-Gateway-Timestamp"), []byte(b.body))
	if b.hdr.Get("X-Gateway-Signature") != want || b.hdr.Get("X-Gateway-Timestamp") != strconv.FormatInt(fixed.Unix(), 10) {
		t.Fatalf("the request must be signed like a webhook's second signature: %v", b.hdr)
	}
}

func TestTheHTTPNotifierSaysOnlyThatASendFailedAndNeverFollowsARedirect(t *testing.T) {
	b := &bridge{code: 500}
	srv := httptest.NewServer(b)
	defer srv.Close()
	n, _ := app.NewHTTPNotifier(srv.URL, "", "", true)
	err := n.Send(context.Background(), "+919876543210", "code 123456")
	if !errors.Is(err, app.ErrNotifier) || strings.Contains(err.Error(), "secret internal detail") || strings.Contains(err.Error(), "123456") || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("the error must not carry the bridge's reply, the code or the address: %v", err)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("the status is useful to the operator: %v", err)
	}

	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	n2, _ := app.NewHTTPNotifier(redir.URL, "tok", "", true)
	if err := n2.Send(context.Background(), "+919876543210", "x"); err == nil || hits != 0 {
		t.Fatalf("a redirect must be a failure and must not be followed (hits %d, err %v)", hits, err)
	}
	// A bridge that is down.
	down := httptest.NewServer(http.NotFoundHandler())
	url := down.URL
	down.Close()
	n3, _ := app.NewHTTPNotifier(url, "", "", true)
	if err := n3.Send(context.Background(), "+919876543210", "x"); !errors.Is(err, app.ErrNotifier) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("a bridge that is down: %v", err)
	}
}

func TestTheHTTPNotifierRefusesAnAddressThatWouldSendCodesInTheClear(t *testing.T) {
	for _, bad := range []string{"http://bridge.example/send", "ftp://bridge.example", "https://user:pass@bridge.example/send", "https://", "not a url", ""} {
		if _, err := app.NewHTTPNotifier(bad, "", "", false); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if _, err := app.NewHTTPNotifier("https://bridge.example/send", "", "", false); err != nil {
		t.Errorf("a plain https address: %v", err)
	}
	if _, err := app.NewHTTPNotifier("http://bridge.internal:8080/send", "", "", true); err != nil {
		t.Errorf("http is allowed when the operator says the network is trusted: %v", err)
	}
}

// End to end through the gateway: the phone code a customer is sent is the one the checkout accepts.
func TestACheckoutCodeTravelsThroughTheBridge(t *testing.T) {
	b := &bridge{}
	srv := httptest.NewServer(b)
	defer srv.Close()
	n, _ := app.NewHTTPNotifier(srv.URL, "", "", true)
	g := newGW(t, true, paidReply)
	g.cfg.Gateway.Notifier = n
	g.start(t)
	_, ob := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(ob)
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"phone":"+919876543210"}`); c != 200 {
		t.Fatalf("send: %d", c)
	}
	code := strings.Fields(b.body[strings.Index(b.body, "code is ")+8:])[0]
	code = strings.TrimRight(code, ".\"")
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+code+`"}`); c != 200 {
		t.Fatalf("the code the bridge received (%s) was not accepted", code)
	}
	// A bridge that is down is a clear failure to the customer, not a silent success.
	b.mu.Lock()
	b.code = 503
	b.mu.Unlock()
	_, ob = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A2","amount":"10"}`)
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+orderID(ob)+"/otp", "", `{"phone":"+919876543210"}`); c == 200 {
		t.Fatal("a failed send was reported as sent")
	}
}
