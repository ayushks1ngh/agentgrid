package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/psp/app"
	"github.com/ayushks1ngh/npci/psp/authn"
)

type hookSink struct {
	mu   sync.Mutex
	got  []hookGot
	code int
}
type hookGot struct {
	h    http.Header
	body string
}

func (s *hookSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.got = append(s.got, hookGot{r.Header.Clone(), string(b)})
	code := s.code
	s.mu.Unlock()
	w.WriteHeader(code)
}
func (s *hookSink) n() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.got) }

type memNotifier struct{ last string }

func (m *memNotifier) Send(_ context.Context, _, text string) error { m.last = text; return nil }

type gw struct {
	cfg   app.Config
	swURL string
	a     *app.App
	sw    *fakeSwitch
	hook  *hookSink
	note  *memNotifier
	ts    *httptest.Server
	now   time.Time
	mu    sync.Mutex
}

const key = "k_test_123"

func newGW(t *testing.T, otp bool, reply func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error)) *gw {
	t.Helper()
	g := &gw{sw: &fakeSwitch{reply: reply}, hook: &hookSink{code: 200}, note: &memNotifier{}, now: time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC)}
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(g.sw))
	swSrv := httptest.NewServer(mux)
	hookSrv := httptest.NewServer(g.hook)
	t.Cleanup(swSrv.Close)
	t.Cleanup(hookSrv.Close)
	sum := sha256.Sum256([]byte(key))
	g.swURL = swSrv.URL
	g.cfg = app.Config{ID: "psp-test", Cell: 1, Timeout: 300 * time.Millisecond,
		Gateway: app.GatewayConfig{OTPRequired: otp, Notifier: g.note, PublicURL: "https://pay.example",
			Merchants: []app.Merchant{{ID: "m1", Name: "Shop", VPA: "shop@beta", KeySHA256: hex.EncodeToString(sum[:]), WebhookURL: hookSrv.URL, WebhookSecret: "whsec"}}}}
	svc, err := authn.New(authn.Config{Key: make([]byte, 32), Iterations: 1000, ShopOK: func(id, k string) bool { return g.a.ShopKeyMatches(id, k) }}, authn.NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	g.cfg.Gateway.Auth = svc
	g.start(t)
	return g
}

// start builds the PSP from the saved configuration. Calling it again after
// setting g.cfg.Gateway.Store is a restart: a new process with empty memory.
func (g *gw) start(t *testing.T) {
	t.Helper()
	if g.ts != nil {
		g.ts.Close()
	}
	g.a = app.New(g.cfg, openupiv1connect.NewSwitchServiceClient(http.DefaultClient, g.swURL), func() time.Time { g.mu.Lock(); defer g.mu.Unlock(); return g.now })
	if err := g.a.LoadOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.ts = httptest.NewServer(g.a.Handler())
	t.Cleanup(g.ts.Close)
}

func (g *gw) advance(d time.Duration) { g.mu.Lock(); g.now = g.now.Add(d); g.mu.Unlock() }

func (g *gw) m() app.Merchant {
	sum := sha256.Sum256([]byte(key))
	return app.Merchant{ID: "m1", Name: "Shop", VPA: "shop@beta", KeySHA256: hex.EncodeToString(sum[:])}
}

func (g *gw) do(t *testing.T, method, path, auth, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, g.ts.URL+path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func orderID(body string) string {
	return regexp.MustCompile(`"id":"(order_[0-9a-f]+)"`).FindStringSubmatch(body)[1]
}

func TestOrderIdempotentAndAmountMismatch(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	c1, b1 := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"499.00"}`)
	c2, b2 := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"499"}`)
	if c1 != 200 || c2 != 200 || orderID(b1) != orderID(b2) {
		t.Fatalf("same order twice must be the same order: %d %s / %d %s", c1, b1, c2, b2)
	}
	if !strings.Contains(b1, `"checkoutUrl":"https://pay.example/checkout/order_`) {
		t.Fatalf("no checkout link: %s", b1)
	}
	c3, b3 := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"500.00"}`)
	if c3 != 409 || !strings.Contains(b3, "ORDER_AMOUNT_MISMATCH") {
		t.Fatalf("want 409 ORDER_AMOUNT_MISMATCH, got %d %s", c3, b3)
	}
}

func TestOrderAuth(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	for _, k := range []string{"", "wrong"} {
		if c, _ := g.do(t, "POST", "/gw/v1/orders", k, `{"orderId":"A1","amount":"1"}`); c != 401 {
			t.Errorf("key %q: want 401, got %d", k, c)
		}
	}
	for _, bad := range []string{`{"orderId":"","amount":"1"}`, `{"orderId":"a b","amount":"1"}`, `{"orderId":"x","amount":"0"}`, `{"orderId":"x","amount":"1","ttlSeconds":5}`, `{"orderId":"x","amount":"1","returnUrl":"javascript:alert(1)"}`} {
		if c, b := g.do(t, "POST", "/gw/v1/orders", key, bad); c != 400 {
			t.Errorf("%s: want 400, got %d %s", bad, c, b)
		}
	}
}

func TestPayAndSignedWebhook(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"499.00"}`)
	id := orderID(b)
	c, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	if c != 200 || !strings.Contains(pb, `"status":"PAID"`) {
		t.Fatalf("pay: %d %s", c, pb)
	}
	if strings.Contains(pb, "A1") || strings.Contains(pb, "paymentIds") {
		t.Errorf("checkout view leaks the shop's reference or payment ids: %s", pb)
	}
	if len(g.sw.seen) != 1 || g.sw.seen[0].PayeeVpa != "shop@beta" || g.sw.seen[0].Amount.MinorUnits != 49900 {
		t.Fatalf("the switch must be asked to pay the shop the order amount: %+v", g.sw.seen)
	}
	g.a.GatewayTick(context.Background())
	if g.hook.n() != 1 {
		t.Fatalf("want one webhook, got %d", g.hook.n())
	}
	h := g.hook.got[0]
	v1, v2 := app.Sign("whsec", h.h.Get("X-Gateway-Timestamp"), []byte(h.body))
	if h.h.Get("X-Gateway-Signature") != v1 || h.h.Get("X-Gateway-Signature-V2") != v2 {
		t.Errorf("signatures do not verify")
	}
	if h.h.Get("X-Gateway-Delivery-Id") != id+":order.paid" || h.h.Get("X-Gateway-Event") != "order.paid" || !strings.Contains(h.body, `"amountPaise":49900`) {
		t.Errorf("headers or body wrong: %v %s", h.h, h.body)
	}
	g.a.GatewayTick(context.Background())
	if g.hook.n() != 1 {
		t.Errorf("a delivered webhook must not be sent again, got %d", g.hook.n())
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 409 || len(g.sw.seen) != 1 {
		t.Errorf("a paid order must refuse a second payment, got %d with %d switch calls", c, len(g.sw.seen))
	}
}

func TestWebhookRetriesSameBodyThenGivesUp(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	g.hook.code = 500
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(b)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	ctx := context.Background()
	g.a.GatewayTick(ctx)
	g.a.GatewayTick(ctx) // too soon: backoff
	if g.hook.n() != 1 {
		t.Fatalf("backoff not respected: %d", g.hook.n())
	}
	g.advance(10 * time.Second)
	g.hook.mu.Lock()
	g.hook.code = 200
	g.hook.mu.Unlock()
	g.a.GatewayTick(ctx)
	if g.hook.n() != 2 || g.hook.got[0].body != g.hook.got[1].body {
		t.Fatalf("retry must repeat the same body: %d", g.hook.n())
	}
	g.advance(3 * time.Hour)
	g.a.GatewayTick(ctx)
	if g.hook.n() != 2 {
		t.Errorf("delivered once, nothing more expected")
	}
}

func TestWebhookGivesUpAfterAnHour(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	g.hook.code = 500
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(b)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	g.advance(61 * time.Minute)
	g.a.GatewayTick(context.Background())
	if g.hook.n() != 1 {
		t.Errorf("must stop after an hour, got %d deliveries", g.hook.n())
	}
}

func TestDeemedPaymentKeepsOrderOpenAndResolves(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DEEMED}, nil
	})
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	_, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	if !strings.Contains(pb, `"status":"PROCESSING"`) {
		t.Fatalf("an in-doubt payment is PROCESSING: %s", pb)
	}
	g.advance(2 * time.Hour) // past the order's expiry
	_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	if !strings.Contains(gb, `"status":"PROCESSING"`) {
		t.Fatalf("an order with a payment in doubt must not expire: %s", gb)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 409 {
		t.Errorf("no second attempt while one is in doubt, got %d", c)
	}
	g.a.GatewayTick(context.Background()) // refreshes from the switch, which now says SUCCESS
	_, gb = g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	if !strings.Contains(gb, `"status":"PAID"`) {
		t.Errorf("want PAID after the switch confirms: %s", gb)
	}
}

func TestFailedThenRetryThenExpiry(t *testing.T) {
	g := newGW(t, false, func(n int, _ *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		if n == 1 {
			return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DECLINED, Code: openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN}, nil
		}
		return ok(nil), nil
	})
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	_, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"0000"}`)
	if !strings.Contains(pb, `"status":"FAILED"`) {
		t.Fatalf("a declined payment is FAILED: %s", pb)
	}
	_, pb = g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	if !strings.Contains(pb, `"status":"PAID"`) {
		t.Fatalf("a retry must be allowed and succeed: %s", pb)
	}

	_, b = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A2","amount":"10"}`)
	id = orderID(b)
	g.advance(6 * time.Minute)
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 409 {
		t.Errorf("an expired order must refuse payment, got %d", c)
	}
	n := len(g.sw.seen)
	g.a.GatewayTick(context.Background())
	if len(g.sw.seen) != n || g.hook.n() < 2 {
		t.Errorf("expiry must announce order.expired without touching the switch")
	}
}

func TestOTPGate(t *testing.T) {
	g := newGW(t, true, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id, pay := orderID(b), `{"from":"alice@alpha","pin":"1234"}`
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", pay); c != 400 || len(g.sw.seen) != 0 {
		t.Fatalf("paying before verifying the phone must be refused, got %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"phone":"12345"}`); c != 400 {
		t.Errorf("bad phone: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"phone":"+919876543210"}`); c != 200 {
		t.Fatalf("send: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"phone":"+919876543210"}`); c != 409 {
		t.Errorf("a second code at once must wait, got %d", c)
	}
	code := regexp.MustCompile(`\d{6}`).FindString(g.note.last)
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+wrong+`"}`); c != 400 {
		t.Errorf("wrong code: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+code+`"}`); c != 200 {
		t.Fatalf("right code: %d", c)
	}
	if _, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", pay); !strings.Contains(pb, `"status":"PAID"`) {
		t.Errorf("verified customer must be able to pay: %s", pb)
	}
}

func TestOTPBurnsAfterFiveWrongAndExpires(t *testing.T) {
	g := newGW(t, true, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"phone":"+919876543210"}`)
	code := regexp.MustCompile(`\d{6}`).FindString(g.note.last)
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	for i := 0; i < 5; i++ {
		g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+wrong+`"}`)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+code+`"}`); c != 400 {
		t.Errorf("the right code after five wrong tries must not work, got %d", c)
	}
	g.advance(time.Minute)
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"phone":"+919876543210"}`)
	code = regexp.MustCompile(`\d{6}`).FindString(g.note.last)
	g.advance(6 * time.Minute)
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/otp", "", `{"code":"`+code+`"}`); c != 400 {
		t.Errorf("an expired code must not work, got %d", c)
	}
}

func TestMerchantCannotReadAnothersOrder(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	o, err := g.a.CreateOrder(app.Merchant{ID: "other", Name: "Other", VPA: "o@beta"}, app.OrderInput{OrderID: "X", Amount: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders/"+o.ID, key, ""); c != 404 {
		t.Errorf("another shop's order must be 404, got %d", c)
	}
}

func TestSDKAndCheckoutServed(t *testing.T) {
	g := newGW(t, false, func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(nil), nil })
	if c, b := g.do(t, "GET", "/sdk/pay.js", "", ""); c != 200 || !strings.Contains(b, "OpenUPI") {
		t.Errorf("sdk: %d", c)
	}
	if c, b := g.do(t, "GET", "/checkout/order_abc", "", ""); c != 200 || !strings.Contains(b, "<title>Pay</title>") {
		t.Errorf("checkout: %d", c)
	}
}
