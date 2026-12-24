package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

const verifier = "a-long-random-verifier-string-that-is-at-least-43-characters-long"

func pkceChallenge() string {
	s := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(s[:])
}

// appWorld is two shops, a TLS endpoint for the app's webhooks, and the app registered by shop m2.
type appWorld struct {
	g        *gw
	hooks    *hookSink
	appID    string
	secret   string
	whsecret string
	owner    *browser // the owner of shop m1, who installs it
}

func newAppWorld(t *testing.T) *appWorld {
	t.Helper()
	w := &appWorld{hooks: &hookSink{code: 200}}
	srv := httptest.NewTLSServer(w.hooks)
	t.Cleanup(srv.Close)
	g, _ := domainGW(t)
	g.cfg.Gateway.Client = srv.Client()
	g.cfg.Gateway.AllowPrivateAppHooks = true // the test endpoint is on 127.0.0.1
	g.cfg.Gateway.OpsToken = "ops-token"
	g.start(t)
	w.g = g
	c, b := g.do(t, "POST", "/gw/v1/apps", key2, `{"name":"Ledger Sync","description":"Books your paid orders.","redirectUris":["https://ledger.example/cb"],"scopes":["orders:read"],"webhookUrl":"`+srv.URL+`/hooks"}`)
	if c != 200 {
		t.Fatalf("register: %d %s", c, b)
	}
	w.appID, w.secret, w.whsecret = field(t, b, "clientId"), field(t, b, "clientSecret"), field(t, b, "webhookSecret")
	w.owner = &browser{g: g}
	w.owner.register(t, "owner@shop.example", key)
	return w
}

func (w *appWorld) authorizeQuery(scope string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {w.appID}, "redirect_uri": {"https://ledger.example/cb"}, "state": {"xyz"},
		"code_challenge": {pkceChallenge()}, "code_challenge_method": {"S256"}}
	if scope != "" {
		q.Set("scope", scope)
	}
	return q.Encode()
}

// approve walks the consent page as b and returns where the browser is sent.
func (w *appWorld) approve(t *testing.T, b *browser, q, decision string) (int, string) {
	t.Helper()
	c, _, page := b.do(t, "GET", "/oauth/authorize?"+q, "", "")
	if c != 200 {
		return c, page
	}
	csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page)
	hidden := regexp.MustCompile(`name="q" value="([^"]+)"`).FindStringSubmatch(page)
	if csrf == nil || hidden == nil {
		t.Fatalf("consent page: %s", page)
	}
	form := url.Values{"q": {htmlUnescape(hidden[1])}, "csrf": {csrf[1]}, "decision": {decision}}
	req, _ := http.NewRequest("POST", w.g.ts.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(b.cookie)
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location")
}

func htmlUnescape(s string) string {
	return strings.NewReplacer("&amp;", "&", "&#34;", `"`, "&#39;", "'", "&lt;", "<", "&gt;", ">").Replace(s)
}

func (w *appWorld) token(t *testing.T, code, secret, verify string) (int, string) {
	t.Helper()
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://ledger.example/cb"}, "client_id": {w.appID}, "client_secret": {secret}, "code_verifier": {verify}}
	resp, err := http.PostForm(w.g.ts.URL+"/oauth/token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func codeFrom(t *testing.T, loc string) string {
	t.Helper()
	u, err := url.Parse(loc)
	if err != nil || u.Host != "ledger.example" || u.Query().Get("state") != "xyz" || u.Query().Get("code") == "" {
		t.Fatalf("redirect: %s", loc)
	}
	return u.Query().Get("code")
}

func TestAShopAddsAnAppWithTheScopesItApprovesAndCanRemoveIt(t *testing.T) {
	w := newAppWorld(t)
	g := w.g
	c, _, page := w.owner.do(t, "GET", "/oauth/authorize?"+w.authorizeQuery(""), "", "")
	if c != 200 || !strings.Contains(page, "Allow Ledger Sync") || !strings.Contains(page, "orders:read") || !strings.Contains(page, "Made by Other") || !strings.Contains(page, "webhook events") {
		t.Fatalf("consent page: %d %s", c, page)
	}
	_, loc := w.approve(t, w.owner, w.authorizeQuery(""), "allow")
	code := codeFrom(t, loc)
	if c, b := w.token(t, code, w.secret, "wrong-verifier-wrong-verifier-wrong-verifier-x"); c != 400 || !strings.Contains(b, "invalid_grant") {
		t.Fatalf("a wrong verifier: %d %s", c, b)
	}
	if c, _ := w.token(t, code, w.secret, verifier); c != 400 {
		t.Fatalf("a code was used twice (the failed try spends it): %d", c)
	}
	_, loc = w.approve(t, w.owner, w.authorizeQuery(""), "allow")
	code = codeFrom(t, loc)
	if c, b := w.token(t, code, "appsec_wrong", verifier); c != 401 || !strings.Contains(b, "invalid_client") {
		t.Fatalf("a wrong client secret: %d %s", c, b)
	}
	_, loc = w.approve(t, w.owner, w.authorizeQuery(""), "allow")
	c, b := w.token(t, codeFrom(t, loc), w.secret, verifier)
	tok := field(t, b, "access_token")
	if c != 200 || !strings.HasPrefix(tok, "rk_") || field(t, b, "shop_id") != "m1" || field(t, b, "scope") != "orders:read" {
		t.Fatalf("token: %d %s", c, b)
	}
	// The token is a restricted key for the shop that approved: it reads, and does nothing else.
	_, ob := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A1","amount":"10.00"}`)
	oid := orderID(ob)
	if c, _ := g.do(t, "GET", "/gw/v1/orders/"+oid, tok, ""); c != 200 {
		t.Fatalf("the app reading an order: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/orders", tok, `{"orderId":"A2","amount":"10.00"}`); c != 403 {
		t.Fatalf("the app made an order without that scope: %d", c)
	}
	// The app gets the shop's live webhook at its own address, signed with its own secret.
	g.do(t, "POST", "/gw/v1/public/orders/"+oid+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	if w.hooks.n() == 0 {
		t.Fatal("the app got no webhook")
	}
	h := w.hooks.got[0]
	v1v2 := h.h.Get("X-Gateway-Signature-V2")
	if _, want := signV2(w.whsecret, h.h.Get("X-Gateway-Timestamp"), h.body); v1v2 != want || !strings.Contains(h.body, `"event":"order.paid"`) || !strings.Contains(h.body, `"deliveryId":"`+h.h.Get("X-Gateway-Delivery-Id")+`"`) {
		t.Fatalf("the app's webhook: %v %s", h.h, h.body)
	}
	if _, list := g.do(t, "GET", "/gw/v1/webhooks", key, ""); strings.Contains(list, w.appID) {
		t.Fatal("the app's copies are in the shop's webhook list")
	}
	_, inst := g.do(t, "GET", "/gw/v1/apps", key, "")
	if !strings.Contains(inst, `"installed":[{"appId":"`+w.appID) || !strings.Contains(inst, `"by":"owner@shop.example"`) {
		t.Fatalf("installed apps: %s", inst)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/apps/"+w.appID+"/uninstall", key, ""); c != 200 {
		t.Fatalf("uninstall: %d", c)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders/"+oid, tok, ""); c != 401 {
		t.Fatalf("the token still works after removal: %d", c)
	}
	before := w.hooks.n()
	_, ob = g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"A3","amount":"10.00"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(ob)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	if w.hooks.n() != before {
		t.Fatal("a removed app still gets webhooks")
	}
}

func TestTheConsentFlowRefusesWhatIsNotRegisteredOrNotApproved(t *testing.T) {
	w := newAppWorld(t)
	g := w.g
	bad := func(mut func(url.Values)) string {
		q, _ := url.ParseQuery(w.authorizeQuery(""))
		mut(q)
		return q.Encode()
	}
	for name, q := range map[string]string{
		"another redirect":   bad(func(q url.Values) { q.Set("redirect_uri", "https://evil.example/cb") }),
		"no PKCE":            bad(func(q url.Values) { q.Del("code_challenge") }),
		"plain PKCE":         bad(func(q url.Values) { q.Set("code_challenge_method", "plain") }),
		"an unasked scope":   bad(func(q url.Values) { q.Set("scope", "refunds:write") }),
		"an unknown client":  bad(func(q url.Values) { q.Set("client_id", "app_nope") }),
		"another grant type": bad(func(q url.Values) { q.Set("response_type", "token") }),
	} {
		c, h, _ := w.owner.do(t, "GET", "/oauth/authorize?"+q, "", "")
		if c != 400 || h.Get("Location") != "" {
			t.Errorf("%s: %d %s", name, c, h.Get("Location"))
		}
	}
	// Not signed in: to the login page, and back here after.
	anon := &browser{g: g}
	if c, h, _ := anon.do(t, "GET", "/oauth/authorize?"+w.authorizeQuery(""), "", ""); c != 303 || !strings.HasPrefix(h.Get("Location"), "/login?next=%2Foauth%2Fauthorize") {
		t.Fatalf("anonymous: %d %s", c, h.Get("Location"))
	}
	// Cancel sends the app an error, never a code.
	if _, loc := w.approve(t, w.owner, w.authorizeQuery(""), "deny"); !strings.Contains(loc, "error=access_denied") || strings.Contains(loc, "code=") {
		t.Fatalf("deny: %s", loc)
	}
	// A form without the session's CSRF token is refused.
	form := url.Values{"q": {w.authorizeQuery("")}, "csrf": {"forged"}, "decision": {"allow"}}
	req, _ := http.NewRequest("POST", g.ts.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(w.owner.cookie)
	resp, _ := noRedirect().Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("a forged consent: %d", resp.StatusCode)
	}
	// Someone in finance cannot add apps.
	fin := member(t, g, w.owner, "fin@shop.example", "finance")
	if c, _, _ := fin.do(t, "GET", "/oauth/authorize?"+w.authorizeQuery(""), "", ""); c != 403 {
		t.Fatalf("finance at the consent page: %d", c)
	}
}

func TestOnlyApprovedAppsAreListedAndRegistrationIsChecked(t *testing.T) {
	w := newAppWorld(t)
	g := w.g
	if _, b := g.do(t, "GET", "/gw/v1/public/apps", "", ""); strings.Contains(b, w.appID) {
		t.Fatal("an app is listed before the operator approved it")
	}
	if c, _ := g.do(t, "POST", "/gw/ops/apps/"+w.appID+"/list", "wrong", `{"listed":true}`); c != 401 {
		t.Fatalf("a wrong ops token listed an app: %d", c)
	}
	g.do(t, "POST", "/gw/ops/apps/"+w.appID+"/list", "ops-token", `{"listed":true}`)
	if _, b := g.do(t, "GET", "/gw/v1/public/apps", "", ""); !strings.Contains(b, w.appID) || strings.Contains(b, "Secret") || strings.Contains(b, "secret") {
		t.Fatalf("listing: %s", b)
	}
	if c, page := g.do(t, "GET", "/apps", "", ""); c != 200 || !strings.Contains(page, "Ledger Sync") {
		t.Fatalf("/apps: %d", c)
	}
	g.start(t) // apps, listing and secrets survive a restart
	if _, b := g.do(t, "GET", "/gw/v1/public/apps", "", ""); !strings.Contains(b, w.appID) {
		t.Fatalf("after a restart: %s", b)
	}
	for _, bad := range []string{
		`{"name":"","redirectUris":["https://a.example/cb"],"scopes":["orders:read"]}`,
		`{"name":"x","redirectUris":["http://a.example/cb"],"scopes":["orders:read"]}`,
		`{"name":"x","redirectUris":["https://*.example/cb"],"scopes":["orders:read"]}`,
		`{"name":"x","redirectUris":[],"scopes":["orders:read"]}`,
		`{"name":"x","redirectUris":["https://a.example/cb"],"scopes":["keys:admin"]}`,
		`{"name":"x","redirectUris":["https://a.example/cb"],"scopes":[]}`,
		`{"name":"x","redirectUris":["https://a.example/cb"],"scopes":["orders:read"],"webhookUrl":"http://a.example/h"}`,
	} {
		if c, b := g.do(t, "POST", "/gw/v1/apps", key, bad); c != 400 {
			t.Errorf("registered %s: %d %s", bad, c, b)
		}
	}
	if c, _ := g.do(t, "POST", "/gw/v1/apps", key, `{"name":"Dev","redirectUris":["http://localhost:3000/cb"],"scopes":["orders:read"]}`); c != 200 {
		t.Fatalf("a localhost redirect for development: %d", c)
	}
}

func signV2(secret, ts, body string) (string, string) { return app.Sign(secret, ts, []byte(body)) }

func TestAFailingAppNeverHoldsUpTheShopsOwnWebhooks(t *testing.T) {
	w := newAppWorld(t)
	g := w.g
	w.hooks.code = 500 // the app's endpoint is down
	_, loc := w.approve(t, w.owner, w.authorizeQuery(""), "allow")
	if c, b := w.token(t, codeFrom(t, loc), w.secret, verifier); c != 200 {
		t.Fatalf("token: %d %s", c, b)
	}
	makeRule(t, g, `{"name":"Tell me","enabled":true,"when":{"event":"order.paid"},"then":{"notify":true}}`)
	_, ob := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"H1","amount":"10.00"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(ob)+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	for i := 0; i < 3; i++ {
		g.a.GatewayTick(context.Background())
	}
	var events []string
	for _, h := range g.hook.got {
		events = append(events, h.h.Get("X-Gateway-Event"))
	}
	if strings.Join(events, ",") != "order.paid,rule.matched" {
		t.Fatalf("the shop's webhooks while the app fails: %v", events)
	}
	if w.hooks.n() == 0 {
		t.Fatal("the app was not tried")
	}
}

func TestAnAppGetsOnlyLiveEventsAndNothingAfterItIsRemoved(t *testing.T) {
	w := newAppWorld(t)
	g := w.g
	_, loc := w.approve(t, w.owner, w.authorizeQuery(""), "allow")
	w.token(t, codeFrom(t, loc), w.secret, verifier)
	tk := testKey(t, g)
	tid := testOrder(t, g, tk, "T1")
	g.do(t, "POST", "/gw/v1/public/orders/"+tid+"/pay", "", `{"from":"success@sandbox","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	if w.hooks.n() != 0 {
		t.Fatalf("a test order's webhook went to an app: %s", w.hooks.got[0].body)
	}
	// A copy queued while the app was installed is not sent after it is removed.
	w.hooks.code = 500
	_, ob := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"L1","amount":"10.00"}`)
	oid := orderID(ob)
	g.do(t, "POST", "/gw/v1/public/orders/"+oid+"/pay", "", `{"from":"alice@alpha","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	if _, b := g.do(t, "GET", "/gw/v1/orders/"+oid, key, ""); strings.Contains(b, w.appID) {
		t.Fatalf("the app's copy shows in the order's own webhooks: %s", b)
	}
	tried := w.hooks.n()
	g.do(t, "POST", "/gw/v1/apps/"+w.appID+"/uninstall", key, "")
	w.hooks.code = 200
	g.advance(10 * time.Minute)
	g.a.GatewayTick(context.Background())
	if w.hooks.n() != tried {
		t.Fatal("a removed app was sent a webhook queued before it was removed")
	}
}

func TestAddingAnAppAgainEndsTheOldTokenAndOnlyOwnersAndAdminsCanApprove(t *testing.T) {
	w := newAppWorld(t)
	g := w.g
	_, loc := w.approve(t, w.owner, w.authorizeQuery(""), "allow")
	_, b := w.token(t, codeFrom(t, loc), w.secret, verifier)
	first := field(t, b, "access_token")
	_, loc = w.approve(t, w.owner, w.authorizeQuery(""), "allow")
	_, b = w.token(t, codeFrom(t, loc), w.secret, verifier)
	second := field(t, b, "access_token")
	if c, _ := g.do(t, "GET", "/gw/v1/orders", first, ""); c != 401 {
		t.Fatalf("the first token still works after adding the app again: %d", c)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders", second, ""); c != 200 {
		t.Fatalf("the new token: %d", c)
	}
	// Someone in finance posting the consent form with their own session's token is refused.
	fin := member(t, g, w.owner, "fin@shop.example", "finance")
	form := url.Values{"q": {w.authorizeQuery("")}, "csrf": {fin.csrf}, "decision": {"allow"}}
	req, _ := http.NewRequest("POST", g.ts.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(fin.cookie)
	resp, _ := noRedirect().Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 || resp.Header.Get("Location") != "" {
		t.Fatalf("finance approved an app: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// Browsers differ in what Origin a form sends; a cross-site post is refused whatever it says.
func TestTheConsentFormAcceptsOnlyThisSitesPosts(t *testing.T) {
	w := newAppWorld(t)
	post := func(hdr map[string]string) int {
		_, _, page := w.owner.do(t, "GET", "/oauth/authorize?"+w.authorizeQuery(""), "", "")
		csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page)[1]
		form := url.Values{"q": {w.authorizeQuery("")}, "csrf": {csrf}, "decision": {"allow"}}
		req, _ := http.NewRequest("POST", w.g.ts.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		req.AddCookie(w.owner.cookie)
		resp, _ := noRedirect().Do(req)
		resp.Body.Close()
		return resp.StatusCode
	}
	host := strings.TrimPrefix(w.g.ts.URL, "http://")
	for name, c := range map[string]struct {
		hdr  map[string]string
		want int
	}{
		"own origin":              {map[string]string{"Origin": "http://" + host}, 303},
		"null, same-origin fetch": {map[string]string{"Origin": "null", "Sec-Fetch-Site": "same-origin"}, 303},
		"null, cross-site fetch":  {map[string]string{"Origin": "null", "Sec-Fetch-Site": "cross-site"}, 403},
		"null, no fetch metadata": {map[string]string{"Origin": "null"}, 403},
		"another origin":          {map[string]string{"Origin": "https://evil.example"}, 403},
	} {
		if got := post(c.hdr); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
	if _, h, _ := w.owner.do(t, "GET", "/oauth/authorize?"+w.authorizeQuery(""), "", ""); h.Get("Referrer-Policy") != "same-origin" || !strings.Contains(h.Get("Content-Security-Policy"), "form-action 'self' https://ledger.example") {
		t.Fatalf("consent page headers: %v", h)
	}
}

// An app's webhook address may not reach inside the operator's network (ADR-078).
func TestAnAppsWebhookCannotReachAPrivateAddress(t *testing.T) {
	w := newAppWorld(t)
	g := w.g
	g.cfg.Gateway.AllowPrivateAppHooks = false // as in production
	g.start(t)
	_, loc := w.approve(t, w.owner, w.authorizeQuery(""), "allow")
	if c, b := w.token(t, codeFrom(t, loc), w.secret, verifier); c != 200 {
		t.Fatalf("token: %d %s", c, b)
	}
	before := g.hook.n()
	paidOrder(t, g, "P1", "10.00")
	g.a.GatewayTick(context.Background())
	if w.hooks.n() != 0 {
		t.Fatal("an app's webhook reached 127.0.0.1")
	}
	if g.hook.n() == before {
		t.Fatal("the shop's own webhook was blocked too")
	}
}

func TestOnlyPublicAddressesCountAsPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false, "169.254.169.254": false,
		"100.64.0.1": false, "0.0.0.0": false, "::1": false, "fd00::1": false, "fe80::1": false, "255.255.255.255": false,
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700:4700::1111": true, "100.128.0.1": true,
	} {
		if got := app.PublicIP(net.ParseIP(addr)); got != want {
			t.Errorf("%s: %v, want %v", addr, got, want)
		}
	}
}

func TestTheAppWebhookClientRefusesLocalAddressesItself(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	resp, err := app.AppHookClient().Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the guarded client reached 127.0.0.1")
	}
	if !strings.Contains(err.Error(), "not on the public internet") {
		t.Fatalf("refused for another reason: %v", err)
	}
}
