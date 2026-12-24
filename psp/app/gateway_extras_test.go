package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
)

func decl(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("not json: %s", s)
	}
	return m
}

func TestCancelOrder(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)

	if c, _ := g.do(t, "POST", "/gw/v1/orders/"+id+"/cancel", "", ""); c != 401 {
		t.Errorf("no key: want 401, got %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/orders/order_nope/cancel", key, ""); c != 404 {
		t.Errorf("unknown order: want 404, got %d", c)
	}

	c, body := g.do(t, "POST", "/gw/v1/orders/"+id+"/cancel", key, "")
	v := decl(t, body)
	if c != 200 || v["status"] != "CANCELLED" || v["id"] != id || v["orderId"] != "A1" {
		t.Fatalf("cancel: %d %s", c, body)
	}
	// Twice is the same order, and still one webhook.
	c2, body2 := g.do(t, "POST", "/gw/v1/orders/"+id+"/cancel", key, "")
	if c2 != 200 || decl(t, body2)["status"] != "CANCELLED" || decl(t, body2)["id"] != id {
		t.Fatalf("second cancel: %d %s", c2, body2)
	}
	// The checkout page sees it, and a payment is refused without reaching the switch.
	_, pub := g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")
	if decl(t, pub)["status"] != "CANCELLED" {
		t.Errorf("public view: %s", pub)
	}
	if c, pb := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 409 || len(g.sw.seen) != 0 {
		t.Errorf("a cancelled order must refuse payment: %d %s, switch calls %d", c, pb, len(g.sw.seen))
	}
	// Another shop's key cannot cancel it: it does not exist for them (checked by merchant id in CancelOrder).
	if _, err := g.a.CancelOrder(app.Merchant{ID: "other"}, id); err == nil {
		t.Error("another merchant cancelled the order")
	}
	// The webhook.
	g.a.GatewayTick(context.Background())
	g.a.GatewayTick(context.Background())
	if g.hook.n() != 1 {
		t.Fatalf("want exactly one webhook, got %d", g.hook.n())
	}
	h := g.hook.got[0]
	if h.h.Get("X-Gateway-Event") != "order.cancelled" || h.h.Get("X-Gateway-Delivery-Id") != id+":order.cancelled" || !strings.Contains(h.body, `"status":"CANCELLED"`) {
		t.Errorf("webhook: %v %s", h.h, h.body)
	}
	// It survives a restart: still cancelled, still not payable.
	g.restart(t)
	_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	if decl(t, gb)["status"] != "CANCELLED" {
		t.Errorf("after restart: %s", gb)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); c != 409 {
		t.Errorf("after restart a cancelled order must refuse payment, got %d", c)
	}
	// The list filter knows the status.
	if c, lb := g.do(t, "GET", "/gw/v1/orders?status=CANCELLED", key, ""); c != 200 || !strings.Contains(lb, id) {
		t.Errorf("list by CANCELLED: %d %s", c, lb)
	}
}

func TestCancelRefusedOutsideCreated(t *testing.T) {
	deemed := func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DEEMED}, nil
	}
	declined := func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error) {
		return &openupiv1.PayResponse{State: openupiv1.TxnState_TXN_STATE_DECLINED, Code: openupiv1.ResponseCode_RESPONSE_CODE_WRONG_PIN}, nil
	}
	for _, tc := range []struct {
		name, want string
		reply      func(int, *openupiv1.PayRequest) (*openupiv1.PayResponse, error)
		expire     bool
	}{
		{"paid", "PAID", paidReply, false},
		{"in doubt", "PROCESSING", deemed, false},
		{"failed", "FAILED", declined, false},
		{"expired", "EXPIRED", paidReply, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGW(t, false, tc.reply)
			_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
			id := orderID(b)
			if tc.expire {
				g.advance(6 * time.Minute)
			} else {
				g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
			}
			c, body := g.do(t, "POST", "/gw/v1/orders/"+id+"/cancel", key, "")
			v := decl(t, body)
			if c != 409 || v["code"] != "ORDER_NOT_CANCELLABLE" || v["status"] != tc.want {
				t.Fatalf("want 409 ORDER_NOT_CANCELLABLE with status %s, got %d %s", tc.want, c, body)
			}
			_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
			if decl(t, gb)["status"] != tc.want {
				t.Errorf("a refused cancel must not change the order: %s", gb)
			}
		})
	}
}

// A payment racing a cancel: whichever wins, the order is never both. If the order ends CANCELLED the
// switch was never asked to move money for it and no attempt exists; otherwise the cancel was refused.
func TestCancelRacingPaymentNeverPaysACancelledOrder(t *testing.T) {
	g := newGW(t, false, paidReply)
	const n = 150
	type result struct{ pay, cancel int }
	res := make([]result, n)
	ids := make([]string, n)
	for i := range ids {
		_, b := g.do(t, "POST", "/gw/v1/orders", key, fmt.Sprintf(`{"orderId":"R%d","amount":"10"}`, i))
		ids[i] = orderID(b)
	}
	post := func(path, auth, body string) int {
		req, _ := http.NewRequest("POST", g.ts.URL+path, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return 0
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			res[i].pay = post("/gw/v1/public/orders/"+ids[i]+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
		}()
		go func() {
			defer wg.Done()
			<-start
			res[i].cancel = post("/gw/v1/orders/"+ids[i]+"/cancel", key, "")
		}()
	}
	close(start)
	wg.Wait()

	g.sw.mu.Lock()
	sent := map[string]int{}
	for _, r := range g.sw.seen {
		sent[r.Note]++
	}
	g.sw.mu.Unlock()
	cancelled, paid := 0, 0
	for i, id := range ids {
		_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
		v := decl(t, gb)
		calls := sent[fmt.Sprintf("Order R%d", i)]
		pays, _ := v["paymentIds"].([]any)
		switch v["status"] {
		case "CANCELLED":
			cancelled++
			if calls != 0 || len(pays) != 0 || res[i].cancel != 200 || res[i].pay != 409 {
				t.Errorf("order %d is CANCELLED but payment got through or was not refused: %+v switch calls %d attempts %v", i, res[i], calls, pays)
			}
		case "PAID":
			paid++
			if res[i].cancel != 409 || calls != 1 {
				t.Errorf("order %d is PAID but the cancel was %d (switch calls %d)", i, res[i].cancel, calls)
			}
		default:
			t.Errorf("order %d ended %v: %+v", i, v["status"], res[i])
		}
	}
	t.Logf("%d cancelled, %d paid", cancelled, paid)
}

func TestOrderMetadata(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	long := func(n int) string { return strings.Repeat("x", n) }
	ten := map[string]string{}
	eleven := map[string]string{}
	for i := 0; i < 11; i++ {
		eleven[fmt.Sprintf("k%d", i)] = "v"
		if i < 10 {
			ten[fmt.Sprintf("k%d", i)] = "v"
		}
	}
	mk := func(m any) string {
		j, _ := json.Marshal(map[string]any{"orderId": "M", "amount": "10", "metadata": m})
		return string(j)
	}
	for _, tc := range []struct {
		name string
		body string
		code int
	}{
		{"ok", mk(map[string]string{"cart": "c_1", "user": "u 9"}), 200},
		{"none", `{"orderId":"M","amount":"10"}`, 200},
		{"null", `{"orderId":"M","amount":"10","metadata":null}`, 200},
		{"ten keys", mk(ten), 200},
		{"eleven keys", mk(eleven), 400},
		{"key 40", mk(map[string]string{long(40): "v"}), 200},
		{"key 41", mk(map[string]string{long(41): "v"}), 400},
		{"empty key", mk(map[string]string{"": "v"}), 400},
		{"value 200", mk(map[string]string{"k": long(200)}), 200},
		{"value 201", mk(map[string]string{"k": long(201)}), 400},
		{"number value", mk(map[string]any{"k": 5}), 400},
		{"nested value", mk(map[string]any{"k": map[string]string{"a": "b"}}), 400},
		{"array", mk([]string{"a"}), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGW(t, false, paidReply)
			if c, b := g.do(t, "POST", "/gw/v1/orders", key, tc.body); c != tc.code {
				t.Errorf("want %d, got %d %s", tc.code, c, b)
			}
		})
	}

	// Returned on the order, on a later read, after a restart, and in every webhook.
	_, b := g.do(t, "POST", "/gw/v1/orders", key, mk(map[string]string{"cart": "c_1", "user": "u 9"}))
	id := orderID(b)
	if m, _ := decl(t, b)["metadata"].(map[string]any); m["cart"] != "c_1" || m["user"] != "u 9" || len(m) != 2 {
		t.Fatalf("create response: %s", b)
	}
	// No metadata is an empty object, not a missing key.
	_, nb := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"N","amount":"10"}`)
	if m, ok := decl(t, nb)["metadata"].(map[string]any); !ok || len(m) != 0 {
		t.Errorf("an order without metadata returns {}: %s", nb)
	}
	// Same orderId and amount with other metadata: the existing order, unchanged.
	c, b2 := g.do(t, "POST", "/gw/v1/orders", key, mk(map[string]string{"cart": "DIFFERENT"}))
	if m, _ := decl(t, b2)["metadata"].(map[string]any); c != 200 || orderID(b2) != id || m["cart"] != "c_1" || len(m) != 2 {
		t.Errorf("a retry with other metadata must return the order unchanged: %d %s", c, b2)
	}
	// Invalid metadata is refused even on a retry.
	if c, _ := g.do(t, "POST", "/gw/v1/orders", key, mk(eleven)); c != 400 {
		t.Errorf("invalid metadata on a retry: want 400, got %d", c)
	}
	g.restart(t)
	_, gb := g.do(t, "GET", "/gw/v1/orders/"+id, key, "")
	if m, _ := decl(t, gb)["metadata"].(map[string]any); m["cart"] != "c_1" {
		t.Errorf("metadata after restart: %s", gb)
	}
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	if g.hook.n() != 1 || !strings.Contains(g.hook.got[0].body, `"metadata":{"cart":"c_1","user":"u 9"}`) {
		t.Fatalf("the webhook must carry the metadata: %v", g.hook.got)
	}
	// The checkout page's view does not carry it.
	_, pub := g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")
	if strings.Contains(pub, "c_1") {
		t.Errorf("metadata leaked to the customer's page: %s", pub)
	}
	// A cancel webhook carries it too.
	_, cb := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"C","amount":"10","metadata":{"a":"b"}}`)
	g.do(t, "POST", "/gw/v1/orders/"+orderID(cb)+"/cancel", key, "")
	g.a.GatewayTick(context.Background())
	if g.hook.n() != 2 || !strings.Contains(g.hook.got[1].body, `"metadata":{"a":"b"}`) {
		t.Errorf("the order.cancelled webhook must carry the metadata: %v", g.hook.got)
	}
}

func TestBrandingValidation(t *testing.T) {
	long := strings.Repeat("a", 300)
	good := app.Merchant{ID: "s", BrandName: "Teal Goods", BrandColor: "#0f766e", LogoURL: "https://cdn.example.com/l.png"}
	if err := app.ValidateBranding(good); err != nil {
		t.Fatalf("a good brand is refused: %v", err)
	}
	if err := app.ValidateBranding(app.Merchant{ID: "s"}); err != nil {
		t.Errorf("no brand is fine: %v", err)
	}
	for _, c := range []string{"#fff", "#FFF", "#a1B2c3"} {
		if err := app.ValidateBranding(app.Merchant{ID: "s", BrandColor: c}); err != nil {
			t.Errorf("%s: %v", c, err)
		}
	}
	for _, tc := range []struct{ name, field, val string }{
		{"color no hash", "color", "0f766e"},
		{"color 4 digits", "color", "#abcd"},
		{"color 5 digits", "color", "#abcde"},
		{"color name", "color", "red"},
		{"color not hex", "color", "#ggg"},
		{"color css injection", "color", "#fff;background:url(//evil)"},
		{"color rgb()", "color", "rgb(0,0,0)"},
		{"color trailing newline", "color", "#fff\n"},
		{"logo http", "logo", "http://cdn.example.com/l.png"},
		{"logo data", "logo", "data:image/png;base64,AAAA"},
		{"logo javascript", "logo", "javascript:alert(1)"},
		{"logo no host", "logo", "https:///l.png"},
		{"logo relative", "logo", "/l.png"},
		{"logo scheme-relative", "logo", "//cdn.example.com/l.png"},
		{"logo credentials", "logo", "https://user:pw@cdn.example.com/l.png"},
		{"logo too long", "logo", "https://cdn.example.com/" + long},
		{"logo quote", "logo", `https://cdn.example.com/a"onerror="x`},
		{"logo space", "logo", "https://cdn.example.com/a b.png"},
		{"logo angle", "logo", "https://cdn.example.com/<b>.png"},
		{"name too long", "name", strings.Repeat("n", 61)},
		{"name control", "name", "a\x00b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := app.Merchant{ID: "shop9"}
			switch tc.field {
			case "color":
				m.BrandColor = tc.val
			case "logo":
				m.LogoURL = tc.val
			default:
				m.BrandName = tc.val
			}
			err := app.ValidateMerchants([]app.Merchant{m})
			if err == nil || !strings.Contains(err.Error(), "shop9") || !strings.Contains(err.Error(), "brand") && !strings.Contains(err.Error(), "logoUrl") {
				t.Errorf("want a clear error naming the shop and field, got %v", err)
			}
		})
	}
	// 300 characters exactly is allowed.
	ok300 := "https://cdn.example.com/" + strings.Repeat("a", 300-len("https://cdn.example.com/"))
	if err := app.ValidateBranding(app.Merchant{ID: "s", LogoURL: ok300}); err != nil {
		t.Errorf("300 characters: %v", err)
	}
}

func TestPublicOrderCarriesTheBrand(t *testing.T) {
	g := newGW(t, false, paidReply)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	id := orderID(b)
	_, plain := g.do(t, "GET", "/gw/v1/public/orders/"+id, "", "")
	if strings.Contains(plain, "brand") {
		t.Errorf("a shop without branding must return none: %s", plain)
	}
	g.cfg.Gateway.Merchants[0].BrandName = "Teal Goods"
	g.cfg.Gateway.Merchants[0].BrandColor = "#0f766e"
	g.cfg.Gateway.Merchants[0].LogoURL = "https://cdn.example.com/l.png"
	g.start(t)
	_, b = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	_, pub := g.do(t, "GET", "/gw/v1/public/orders/"+orderID(b), "", "")
	br, _ := decl(t, pub)["brand"].(map[string]any)
	if br["name"] != "Teal Goods" || br["color"] != "#0f766e" || br["logoUrl"] != "https://cdn.example.com/l.png" || len(br) != 3 {
		t.Errorf("brand: %s", pub)
	}
	// The shop's own view of its order does not need it.
	// A brand that was never validated is not handed to the page at all.
	g.cfg.Gateway.Merchants[0].BrandColor = "red;}</style><script>"
	g.start(t)
	_, b = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10"}`)
	_, pub = g.do(t, "GET", "/gw/v1/public/orders/"+orderID(b), "", "")
	if strings.Contains(pub, "brand") || strings.Contains(pub, "script") {
		t.Errorf("an invalid brand reached the page: %s", pub)
	}
}

func TestDevMerchantsFileIsValid(t *testing.T) {
	raw, err := readFile("../../platform/config/merchants.dev.json")
	if err != nil {
		t.Fatal(err)
	}
	var ms []app.Merchant
	if err := json.Unmarshal(raw, &ms); err != nil {
		t.Fatal(err)
	}
	if err := app.ValidateMerchants(ms); err != nil {
		t.Fatal(err)
	}
	if ms[0].ID != "dev-shop" || ms[0].KeySHA256 != "287ddf9115209b443b81c39690ccf5fae4240dbcd3c6fb04d130a5ae52de6adf" || ms[0].BrandName != "" {
		t.Errorf("the dev shop must stay as it was: %+v", ms[0])
	}
}

func readFile(p string) ([]byte, error) { return os.ReadFile(p) }
