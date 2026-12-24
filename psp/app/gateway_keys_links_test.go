package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

func newKeyed(t *testing.T) (*gw, *app.MemoryOrderStore) {
	return newDurable(t, false, paidReply)
}

func rotate(t *testing.T, g *gw, auth, body string) (int, string, string) {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/keys/rotate", auth, body)
	m := regexp.MustCompile(`"key":"(gk_[A-Za-z0-9_-]+)"`).FindStringSubmatch(b)
	k := ""
	if m != nil {
		k = m[1]
	}
	return c, b, k
}

func works(t *testing.T, g *gw, k string) bool {
	t.Helper()
	c, _ := g.do(t, "GET", "/gw/v1/orders", k, "")
	return c == 200
}

func TestRotatingTheKeyIssuesANewOneAndEndsTheOldAfterTheGrace(t *testing.T) {
	g, st := newKeyed(t)
	c, b, fresh := rotate(t, g, key, `{"graceHours":2}`)
	if c != 200 || fresh == "" || !strings.Contains(b, "only time") {
		t.Fatalf("rotate: %d %s", c, b)
	}
	if !works(t, g, fresh) || !works(t, g, key) {
		t.Fatal("inside the grace both the new and the old key must work")
	}
	g.advance(3 * time.Hour)
	if !works(t, g, fresh) {
		t.Fatal("the new key must keep working")
	}
	if works(t, g, key) {
		t.Fatal("the old key must stop after the grace")
	}
	// Only the hash is kept, never the key.
	docs, _ := st.LoadDocs(context.Background(), "key")
	raw, _ := json.Marshal(docs)
	if strings.Contains(string(raw), fresh) || strings.Contains(string(raw), strings.TrimPrefix(fresh, "gk_")) {
		t.Fatal("the key itself was stored")
	}
	// A restart brings back the new key and does not bring the old one back.
	g.restart(t)
	if !works(t, g, fresh) || works(t, g, key) {
		t.Fatal("rotation must survive a restart: a retired key must not come back")
	}
	_, kb := g.do(t, "GET", "/gw/v1/keys", fresh, "")
	if !strings.Contains(kb, `"source":"configured"`) || !strings.Contains(kb, `"source":"issued"`) || strings.Contains(kb, fresh) {
		t.Fatalf("the key list shows both and no secret: %s", kb)
	}
}

func TestRotationWithNoGraceEndsTheCallersOwnKeyAtOnce(t *testing.T) {
	g, _ := newKeyed(t)
	_, _, fresh := rotate(t, g, key, `{"graceHours":0}`)
	if works(t, g, key) || !works(t, g, fresh) {
		t.Fatal("grace 0 must end the old key now and keep the new one")
	}
	if c, _, _ := rotate(t, g, fresh, `{"graceHours":999}`); c != 400 {
		t.Fatalf("an out-of-range grace: %d", c)
	}
	// Rotating the new key again: the previous issued key is retired too.
	_, _, third := rotate(t, g, fresh, `{"graceHours":0}`)
	if works(t, g, fresh) || !works(t, g, third) {
		t.Fatal("a second rotation must retire the first issued key")
	}
	if c, _, _ := rotate(t, g, "wrong", ``); c != 401 {
		t.Fatalf("no valid key: %d", c)
	}
}

func TestARotationThatCannotBeSavedChangesNothing(t *testing.T) {
	g, st := newKeyed(t)
	st.Fail = errors.New("database down")
	c, _, fresh := rotate(t, g, key, `{"graceHours":0}`)
	if c != 500 || fresh != "" {
		t.Fatalf("an unsaved rotation must fail and show no key: %d", c)
	}
	st.Fail = nil
	if !works(t, g, key) {
		t.Fatal("a failed rotation must leave the old key working")
	}
	if n := len(g.a.Keys(app.Merchant{ID: "other"})); n != 0 {
		t.Fatalf("another shop sees %d keys", n)
	}
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func open(t *testing.T, g *gw, link string) (int, string) {
	t.Helper()
	resp, err := noRedirect().Get(g.ts.URL + "/pay/" + link)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusFound {
		return resp.StatusCode, resp.Header.Get("Location")
	}
	return resp.StatusCode, string(b)
}

func makeLink(t *testing.T, g *gw, ref, amount string) string {
	t.Helper()
	c, b := g.do(t, "POST", "/gw/v1/links", key, `{"linkId":"`+ref+`","amount":"`+amount+`","note":"Invoice 7"}`)
	if c != 200 {
		t.Fatalf("link: %d %s", c, b)
	}
	return regexp.MustCompile(`"id":"(link_[0-9a-f]+)"`).FindStringSubmatch(b)[1]
}

func TestALinkTakesTheCustomerToAnOrderAndIsSingleUse(t *testing.T) {
	g, _ := newKeyed(t)
	id := makeLink(t, g, "INV-7", "99.00")
	if c, b := g.do(t, "POST", "/gw/v1/links", key, `{"linkId":"INV-7","amount":"99.00"}`); c != 200 || !strings.Contains(b, id) {
		t.Fatalf("the same linkId is the same link: %d %s", c, b)
	}
	if c, b := g.do(t, "POST", "/gw/v1/links", key, `{"linkId":"INV-7","amount":"100.00"}`); c != 409 || !strings.Contains(b, "LINK_AMOUNT_MISMATCH") {
		t.Fatalf("another amount: %d %s", c, b)
	}
	c, loc := open(t, g, id)
	if c != 302 || !strings.HasPrefix(loc, "/checkout/order_") {
		t.Fatalf("open: %d %s", c, loc)
	}
	if _, loc2 := open(t, g, id); loc2 != loc {
		t.Fatalf("a second open before payment must reach the same order: %s vs %s", loc, loc2)
	}
	orderID := strings.TrimPrefix(loc, "/checkout/")
	if _, pb := g.do(t, "POST", "/gw/v1/public/orders/"+orderID+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`); !strings.Contains(pb, `"status":"PAID"`) {
		t.Fatalf("pay: %s", pb)
	}
	if _, loc3 := open(t, g, id); loc3 != loc {
		t.Fatalf("a paid link must keep showing its paid order, not make a new one: %s", loc3)
	}
	g.sw.mu.Lock()
	n := len(g.sw.seen)
	g.sw.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d payments", n)
	}
	_, lb := g.do(t, "GET", "/gw/v1/links", key, "")
	if !strings.Contains(lb, `"status":"PAID"`) || !strings.Contains(lb, "/pay/"+id) {
		t.Fatalf("the list shows it paid with its url: %s", lb)
	}
}

func TestALinkOpenedAfterItsOrderExpiredGetsAFreshOrderUntilTheLinkExpires(t *testing.T) {
	g, _ := newKeyed(t)
	id := makeLink(t, g, "INV-8", "10.00")
	_, first := open(t, g, id)
	g.advance(20 * time.Minute) // the order's 15 minutes ran out unpaid
	c, second := open(t, g, id)
	if c != 302 || second == first {
		t.Fatalf("a fresh order was expected: %d %s vs %s", c, second, first)
	}
	g.advance(8 * 24 * time.Hour)
	c, body := open(t, g, id)
	if c != 410 || !strings.Contains(body, "expired") {
		t.Fatalf("an expired link: %d %s", c, body)
	}
	if c, _ := open(t, g, "link_nonexistent"); c != 404 {
		t.Fatalf("an unknown link: %d", c)
	}
}

func TestACancelledLinkMakesNoNewOrdersButAnOpenOneKeepsWorking(t *testing.T) {
	g, _ := newKeyed(t)
	id := makeLink(t, g, "INV-9", "10.00")
	_, loc := open(t, g, id)
	if c, _ := g.do(t, "POST", "/gw/v1/links/"+id+"/cancel", key, ""); c != 200 {
		t.Fatal("cancel")
	}
	if c, again := open(t, g, id); c != 302 || again != loc {
		t.Fatalf("a customer part-way through must not be cut off: %d %s", c, again)
	}
	g.advance(20 * time.Minute)
	if c, body := open(t, g, id); c != 410 || !strings.Contains(body, "cancelled") {
		t.Fatalf("once that order ran out a cancelled link is closed: %d %s", c, body)
	}
	other := app.Merchant{ID: "other", Name: "Other", VPA: "o@beta"}
	id2 := makeLink(t, g, "INV-10", "5.00")
	if err := g.a.CancelLink(other, id2); err == nil {
		t.Fatal("another shop cancelled this link")
	}
	if n := len(g.a.Links(other)); n != 0 {
		t.Fatalf("another shop sees %d links", n)
	}
}

func TestManyOpensAtOnceMakeOneOrder(t *testing.T) {
	g, _ := newKeyed(t)
	id := makeLink(t, g, "INV-11", "10.00")
	var wg sync.WaitGroup
	locs := make(chan string, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, l := open(t, g, id)
			locs <- l
		}()
	}
	wg.Wait()
	close(locs)
	first := ""
	for l := range locs {
		if first == "" {
			first = l
		}
		if l != first {
			t.Fatalf("two openers got different orders: %s and %s", first, l)
		}
	}
	_, lb := g.do(t, "GET", "/gw/v1/orders", key, "")
	if n := strings.Count(lb, `"orderId"`); n != 1 {
		t.Fatalf("%d orders for one link opened at once", n)
	}
}

func TestLinksAreValidatedAndSurviveARestart(t *testing.T) {
	g, _ := newKeyed(t)
	for name, body := range map[string]string{
		"no id":     `{"amount":"1"}`,
		"bad id":    `{"linkId":"a b","amount":"1"}`,
		"no amount": `{"linkId":"x"}`,
		"too short": `{"linkId":"x","amount":"1","ttlSeconds":60}`,
		"too long":  `{"linkId":"x","amount":"1","ttlSeconds":99999999}`,
		"long note": `{"linkId":"x","amount":"1","note":"` + strings.Repeat("n", 101) + `"}`,
	} {
		if c, _ := g.do(t, "POST", "/gw/v1/links", key, body); c != 400 {
			t.Errorf("%s: %d", name, c)
		}
	}
	if c, _ := g.do(t, "POST", "/gw/v1/links", "", `{"linkId":"x","amount":"1"}`); c != 401 {
		t.Errorf("no key: %d", c)
	}
	id := makeLink(t, g, "INV-12", "7.00")
	_, loc := open(t, g, id)
	g.restart(t)
	if c, again := open(t, g, id); c != 302 || again != loc {
		t.Fatalf("a link and its order must survive a restart: %d %s vs %s", c, again, loc)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/links", key, `{"linkId":"INV-12","amount":"8.00"}`); c != 409 {
		t.Fatalf("the amount check must survive a restart: %d", c)
	}
}

// The console is one static page that calls the shop API with the shop's key. It is never
// framed or cached, and every fixed endpoint it calls exists and answers a signed-in shop.
func TestTheConsoleIsServedLockedDownAndItsEndpointsExist(t *testing.T) {
	g, _ := newKeyed(t)
	b := &browser{g: g}
	b.register(t, "owner@shop.example", key)
	status, h, pageText := b.do(t, "GET", "/console", "", "")
	page := []byte(withScripts(t, pageText))
	resp := struct{ StatusCode int }{status}
	if resp.StatusCode != 200 || h.Get("X-Frame-Options") != "DENY" || !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
		h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("the console must be served locked down: %d %v", resp.StatusCode, h)
	}
	if strings.Contains(string(page), key) || strings.Contains(string(page), "dev-shop-key") {
		t.Fatal("a key is embedded in the page")
	}
	calls := regexp.MustCompile(`api\("(GET|POST)", "(/gw/v1/[^"]+)"`).FindAllStringSubmatch(string(page), -1)
	if len(calls) < 6 {
		t.Fatalf("expected the console to call the API, found %d calls", len(calls))
	}
	for _, c := range calls {
		method, path := c[1], c[2]
		if strings.HasSuffix(path, "/") { // a path the page extends with an id; those have their own tests
			continue
		}
		body := ""
		if method == "POST" && strings.HasSuffix(path, "/rotate") {
			continue // would retire the test key
		}
		if code, _ := g.do(t, method, path, key, body); code == 404 || code == 405 {
			t.Errorf("the console calls %s %s, which does not exist (%d)", method, path, code)
		}
	}
}

// An embedded link (ADR-065) keeps the page's theme across the redirect, and only a known one.
func TestAnEmbeddedLinkKeepsOnlyAKnownTheme(t *testing.T) {
	g, _ := newKeyed(t)
	id := makeLink(t, g, "INV-8", "99.00")
	_, plain := open(t, g, id)
	for q, want := range map[string]string{"?theme=dark": plain + "?theme=dark", "?theme=light": plain + "?theme=light", "?theme=//evil.example": plain, "?theme=dark&next=https://evil.example": plain + "?theme=dark"} {
		if c, loc := open(t, g, id+q); c != 302 || loc != want {
			t.Errorf("%s: %d %s, want %s", q, c, loc, want)
		}
	}
}
