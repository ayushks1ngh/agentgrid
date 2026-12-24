package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

type fakeDNS struct {
	mu  sync.Mutex
	txt map[string][]string
}

func (f *fakeDNS) LookupTXT(_ context.Context, name string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.txt[name]; ok {
		return r, nil
	}
	return nil, errors.New("no such host")
}

func (f *fakeDNS) set(name, value string) {
	f.mu.Lock()
	f.txt[name] = []string{"v=spf1 -all", value}
	f.mu.Unlock()
}

const key2 = "k_test_other_shop"

// domainGW is a gateway with two shops and a DNS we control.
func domainGW(t *testing.T) (*gw, *fakeDNS) {
	g, _ := newKeyed(t)
	dns := &fakeDNS{txt: map[string][]string{}}
	g.cfg.Gateway.DNS = dns
	sum := sha256.Sum256([]byte(key2))
	g.cfg.Gateway.Merchants = append(g.cfg.Gateway.Merchants, app.Merchant{ID: "m2", Name: "Other", VPA: "other@beta", KeySHA256: hex.EncodeToString(sum[:])})
	g.start(t)
	return g, dns
}

func onHost(t *testing.T, g *gw, host, path, auth string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", g.ts.URL+path, nil)
	req.Host = host
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestADomainIsUsedOnlyOnceItsRecordIsFound(t *testing.T) {
	g, dns := domainGW(t)
	c, b := g.do(t, "POST", "/gw/v1/domain", key, `{"domain":"Pay.ChaiCorner.in."}`)
	if c != 200 || !strings.Contains(b, `"status":"PENDING"`) || !strings.Contains(b, `"txtName":"_openupi-verify.pay.chaicorner.in"`) {
		t.Fatalf("claim: %d %s", c, b)
	}
	value := decl(t, b)["domain"].(map[string]any)["txtValue"].(string)
	if _, again := g.do(t, "POST", "/gw/v1/domain", key, `{"domain":"pay.chaicorner.in"}`); !strings.Contains(again, value) {
		t.Fatalf("claiming again changed the record: %s", again)
	}
	_, ob := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"D1","amount":"10"}`)
	if !strings.Contains(ob, `"checkoutUrl":"https://pay.example/checkout/`) {
		t.Fatalf("a pending domain is already in use: %s", ob)
	}
	if c, _ := onHost(t, g, "pay.chaicorner.in", "/console", ""); c != 303 {
		t.Fatalf("a pending claim already changed what the host serves: %d", c)
	}
	if c, b := g.do(t, "POST", "/gw/v1/domain/verify", key, ""); c != 409 || !strings.Contains(b, "DOMAIN_NOT_VERIFIED") {
		t.Fatalf("verified without a record: %d %s", c, b)
	}
	dns.set("_openupi-verify.pay.chaicorner.in", "openupi-verify=wrong")
	if c, _ := g.do(t, "POST", "/gw/v1/domain/verify", key, ""); c != 409 {
		t.Fatalf("verified with the wrong value: %d", c)
	}
	dns.set("_openupi-verify.pay.chaicorner.in", value)
	if c, b := g.do(t, "POST", "/gw/v1/domain/verify", key, ""); c != 200 || !strings.Contains(b, `"status":"VERIFIED"`) {
		t.Fatalf("verify: %d %s", c, b)
	}
	_, ob = g.do(t, "GET", "/gw/v1/orders/"+orderID(ob), key, "")
	_, lb := g.do(t, "POST", "/gw/v1/links", key, `{"linkId":"L1","amount":"5.00"}`)
	if !strings.Contains(ob, `"checkoutUrl":"https://pay.chaicorner.in/checkout/`) || !strings.Contains(lb, `"url":"https://pay.chaicorner.in/pay/link_`) {
		t.Fatalf("addresses after verifying: %s %s", ob, lb)
	}
	// Another shop's addresses do not change, and it cannot take the domain.
	_, other := g.do(t, "POST", "/gw/v1/orders", key2, `{"orderId":"X1","amount":"10"}`)
	if !strings.Contains(other, `"checkoutUrl":"https://pay.example/checkout/`) {
		t.Fatalf("another shop's address moved: %s", other)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/domain", key2, `{"domain":"pay.chaicorner.in"}`); c != 409 {
		t.Fatalf("a second shop claimed a verified domain: %d", c)
	}
	// It survives a restart; removing it puts the addresses back.
	g.start(t)
	if _, b := g.do(t, "GET", "/gw/v1/domain", key, ""); !strings.Contains(b, `"base":"https://pay.chaicorner.in"`) {
		t.Fatalf("after a restart: %s", b)
	}
	g.do(t, "POST", "/gw/v1/domain/remove", key, "")
	g.start(t)
	if _, b := g.do(t, "GET", "/gw/v1/domain", key, ""); !strings.Contains(b, `"domain":null`) || !strings.Contains(b, `"base":"https://pay.example"`) {
		t.Fatalf("after removing and a restart: %s", b)
	}
}

func TestOnlyRealDomainsThatAreNotTheGatewaysOwn(t *testing.T) {
	g, _ := domainGW(t)
	for _, bad := range []string{"https://pay.shop.in", "pay.shop.in/checkout", "10.0.0.1", "localhost", "pay..shop.in", "-pay.shop.in", "pay.example", "x.pay.example", "example", "shop in.com", ""} {
		if c, b := g.do(t, "POST", "/gw/v1/domain", key, `{"domain":"`+bad+`"}`); c != 400 {
			t.Errorf("accepted %q: %d %s", bad, c, b)
		}
	}
}

func TestAShopsDomainServesOnlyThatShopsPublicPages(t *testing.T) {
	g, dns := domainGW(t)
	_, b := g.do(t, "POST", "/gw/v1/domain", key, `{"domain":"pay.chaicorner.in"}`)
	dns.set("_openupi-verify.pay.chaicorner.in", decl(t, b)["domain"].(map[string]any)["txtValue"].(string))
	g.do(t, "POST", "/gw/v1/domain/verify", key, "")
	_, ob := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"D1","amount":"10"}`)
	mine := orderID(ob)
	_, xb := g.do(t, "POST", "/gw/v1/orders", key2, `{"orderId":"X1","amount":"10"}`)
	theirs := orderID(xb)
	_, lb := g.do(t, "POST", "/gw/v1/links", key, `{"linkId":"L1","amount":"5.00"}`)
	link := decl(t, lb)["id"].(string)
	_, olb := g.do(t, "POST", "/gw/v1/links", key2, `{"linkId":"L9","amount":"5.00"}`)
	otherLink := decl(t, olb)["id"].(string)
	const host = "pay.chaicorner.in:443"
	for path, want := range map[string]int{
		"/checkout/" + mine: 200, "/gw/v1/public/orders/" + mine: 200, "/pay/" + link: 302, "/checkoutlib.js": 200, "/i18n.js": 200, "/gw/v1/public/status": 200,
		"/checkout/" + theirs: 404, "/pay/" + otherLink: 404, "/gw/v1/public/orders/" + theirs: 404, "/console": 404, "/login": 404, "/": 404, "/app": 404,
		"/gw/v1/orders": 404, "/auth/me": 404, "/docs": 404, "/checkout/": 404, "/gw/v1/public/orders/": 404,
	} {
		auth := ""
		if strings.HasPrefix(path, "/gw/v1/orders") {
			auth = key
		}
		if c, _ := onHost(t, g, host, path, auth); c != want {
			t.Errorf("%s on the shop's domain: %d, want %d", path, c, want)
		}
	}
	// The gateway's own address is unchanged.
	if c, _ := onHost(t, g, "pay.example", "/checkout/"+theirs, ""); c != 200 {
		t.Fatalf("the gateway's own host: %d", c)
	}
}

// Every script and stylesheet checkout loads must be reachable on a shop's domain, or checkout breaks there.
func TestCheckoutsScriptsAreServedOnAShopsDomain(t *testing.T) {
	b, err := webFS.ReadFile("web/checkout.html")
	if err != nil {
		t.Fatal(err)
	}
	g, dns := domainGW(t)
	_, cb := g.do(t, "POST", "/gw/v1/domain", key, `{"domain":"pay.chaicorner.in"}`)
	dns.set("_openupi-verify.pay.chaicorner.in", decl(t, cb)["domain"].(map[string]any)["txtValue"].(string))
	g.do(t, "POST", "/gw/v1/domain/verify", key, "")
	srcs := regexp.MustCompile(`(?:<script src|<link rel="stylesheet" href)="(/[^"]+)"`).FindAllStringSubmatch(string(b), -1)
	if len(srcs) < 3 {
		t.Fatalf("found %d scripts; the pattern may have stopped matching", len(srcs))
	}
	for _, m := range srcs {
		if c, _ := onHost(t, g, "pay.chaicorner.in", m[1], ""); c != 200 {
			t.Errorf("checkout loads %s, which the shop's domain does not serve (%d)", m[1], c)
		}
	}
}
