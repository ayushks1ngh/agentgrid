package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	agentgrid "github.com/ayushks1ngh/agentgrid-sdk/go"
)

const tk = "gk_test_abc"

// fakeGateway answers the routes the CLI calls, the way the gateway does.
type fakeGateway struct {
	mu      sync.Mutex
	paidAs  []string
	test    bool
	pending []agentgrid.StreamEvent
}

func (f *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/gw/v1/public/") {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.paidAs = append(f.paidAs, b["from"])
		fmt.Fprint(w, `{"status":"PAID"}`)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+tk {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":"bad key"}`)
		return
	}
	switch {
	case r.URL.Path == "/gw/v1/webhooks/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": listening\n\n")
		for _, e := range f.pending {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: webhook\ndata: %s\n\n", b)
		}
		f.pending = nil
	case r.Method == "POST" && r.URL.Path == "/gw/v1/orders":
		fmt.Fprintf(w, `{"id":"order_1","test":%v}`, f.test)
	case r.URL.Path == "/gw/v1/orders/order_1":
		fmt.Fprintf(w, `{"id":"order_1","test":%v}`, f.test)
	default:
		w.WriteHeader(404)
	}
}

func setup(t *testing.T, f *fakeGateway) (*httptest.Server, func(string) string) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	vars := map[string]string{"AGENTGRID_CONFIG": filepath.Join(t.TempDir(), "c", "config.json"), "AGENTGRID_URL": srv.URL, "AGENTGRID_KEY": tk}
	return srv, func(k string) string { return vars[k] }
}

func TestLoginKeepsTestKeysOnlyInAPrivateFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agentgrid", "config.json")
	env := func(k string) string {
		if k == "AGENTGRID_CONFIG" {
			return p
		}
		return ""
	}
	if err := run(context.Background(), []string{"login", "--key", "gk_live_abc"}, io.Discard, env); err == nil {
		t.Fatal("login took a live key")
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("a refused login wrote a file")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil { // an older, too-open file
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"login", "--key", tk, "--url", "http://gw.test/"}, io.Discard, env); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %v", st.Mode().Perm())
	}
	c, err := load(env)
	if err != nil || c.Key != tk || c.URL != "http://gw.test" {
		t.Fatalf("load: %+v %v", c, err)
	}
}

func TestALiveKeyFromTheEnvironmentIsRefused(t *testing.T) {
	_, env := setup(t, &fakeGateway{test: true})
	live := func(k string) string {
		if k == "AGENTGRID_KEY" {
			return "gk_live_abc"
		}
		return env(k)
	}
	if err := run(context.Background(), []string{"orders", "get", "order_1"}, io.Discard, live); err == nil || !strings.Contains(err.Error(), "test keys only") {
		t.Fatalf("a live key ran a command: %v", err)
	}
}

func TestPayRefusesALiveOrder(t *testing.T) {
	f := &fakeGateway{test: false}
	_, env := setup(t, f)
	if err := run(context.Background(), []string{"pay", "order_1"}, io.Discard, env); err == nil {
		t.Fatal("paid an order that is not a test order")
	}
	if len(f.paidAs) != 0 {
		t.Fatalf("the pay call went out: %v", f.paidAs)
	}
}

func TestTriggerPaysAsTheRightSandboxPayer(t *testing.T) {
	f := &fakeGateway{test: true}
	_, env := setup(t, f)
	for _, ev := range []string{"order.paid", "order.failed", "order.processing"} {
		if err := run(context.Background(), []string{"trigger", ev}, io.Discard, env); err != nil {
			t.Fatal(ev, err)
		}
	}
	if err := run(context.Background(), []string{"pay", "--as", "slow@sandbox", "order_1"}, io.Discard, env); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.paidAs, ","); got != "success@sandbox,decline@sandbox,deemed@sandbox,slow@sandbox" {
		t.Fatalf("payers: %s", got)
	}
	if err := run(context.Background(), []string{"trigger", "refund.processed"}, io.Discard, env); err == nil {
		t.Fatal("triggered an event it cannot make")
	}
}

func TestListenForwardsTheBodyAndSignatureUnchanged(t *testing.T) {
	body := `{"event":"order.paid","id":"order_1"}`
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	signer := &agentgrid.Client{WebhookSecret: "whsec"}
	sig := sign("whsec", ts, body)
	f := &fakeGateway{test: true, pending: []agentgrid.StreamEvent{{Event: "order.paid", DeliveryID: "order_1:order.paid", Timestamp: ts, Signature: sig, Body: body}}}
	_, env := setup(t, f)
	got := make(chan error, 1)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_, err := signer.VerifyWebhook(raw, r.Header, 0, time.Time{})
		if err == nil && (string(raw) != body || r.Header.Get("X-Gateway-Event") != "order.paid" || r.Header.Get("X-Gateway-Delivery-Id") != "order_1:order.paid") {
			err = fmt.Errorf("forwarded %q with %v", raw, r.Header)
		}
		got <- err
	}))
	defer local.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"listen", "--forward", local.URL}, &out, env) }()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nothing was forwarded")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestListenStopsOnARefusedKey(t *testing.T) {
	_, env := setup(t, &fakeGateway{test: true})
	wrong := func(k string) string {
		if k == "AGENTGRID_KEY" {
			return "gk_test_wrong"
		}
		return env(k)
	}
	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), []string{"listen", "--forward", "http://localhost:1/x"}, io.Discard, wrong)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a refused key was not reported")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listen kept retrying a refused key")
	}
}

func sign(secret, ts, body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "." + body))
	return hex.EncodeToString(m.Sum(nil))
}
