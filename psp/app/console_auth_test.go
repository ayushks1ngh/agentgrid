package app_test

import (
	"encoding/base32"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/authn"
)

// browser is a client that keeps cookies by hand and never follows a redirect, so a test sees the 303.
type browser struct {
	g      *gw
	cookie *http.Cookie
	csrf   string
}

func (b *browser) do(t *testing.T, method, path, csrf, body string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(method, b.g.ts.URL+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.cookie != nil {
		req.AddCookie(b.cookie)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF", csrf)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	for _, ck := range resp.Cookies() {
		if ck.Name == authn.CookieName {
			b.cookie = ck
		}
	}
	return resp.StatusCode, resp.Header, string(raw)
}

// doH is a GET with extra headers.
func (b *browser) doH(t *testing.T, method, path string, hdr map[string]string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(method, b.g.ts.URL+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if b.cookie != nil {
		req.AddCookie(b.cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(raw)
}

func field(t *testing.T, raw, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	s, _ := m[name].(string)
	return s
}

func codeFor(t *testing.T, secretText string) string {
	t.Helper()
	sec, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(secretText, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return authn.TOTPCode(sec, authn.TOTPStep(time.Now()))
}

// register makes an account for the shop and returns its secret; the browser is signed in afterwards.
func (b *browser) register(t *testing.T, email, shopKey string) (secret string) {
	t.Helper()
	c, _, body := b.do(t, "POST", "/auth/signup", "", `{"email":"`+email+`","password":"a long enough password","shopId":"m1","apiKey":"`+shopKey+`"}`)
	if c != 200 {
		t.Fatalf("signup: %d %s", c, body)
	}
	secret = field(t, body, "secret")
	c, _, body2 := b.do(t, "POST", "/auth/enrol", "", `{"token":"`+field(t, body, "token")+`","code":"`+codeFor(t, secret)+`"}`)
	if c != 200 {
		t.Fatalf("enrol: %d %s", c, body2)
	}
	b.csrf = field(t, body2, "csrf")
	return secret
}

func TestTheConsoleOpensOnlyAfterBothFactors(t *testing.T) {
	g := newGW(t, false, paidReply)
	b := &browser{g: g}
	if c, h, body := b.do(t, "GET", "/console", "", ""); c != 303 || h.Get("Location") != "/login?next=/console" || strings.Contains(body, "Console · Agentgrid") {
		t.Fatalf("anonymous: %d %s %q", c, h.Get("Location"), body)
	}
	// Sign up and enrol, then sign out; the password alone must open nothing.
	b.register(t, "owner@shop.example", key)
	if c, _, _ := b.do(t, "POST", "/auth/logout", b.csrf, "{}"); c != 200 {
		t.Fatalf("logout %d", c)
	}
	b.cookie = nil
	c, _, body := b.do(t, "POST", "/auth/login", "", `{"email":"owner@shop.example","password":"a long enough password"}`)
	if c != 200 {
		t.Fatalf("login: %d %s", c, body)
	}
	if b.cookie != nil {
		t.Fatal("the password step set a session cookie")
	}
	ch := field(t, body, "challenge")
	if c, _, _ := b.do(t, "GET", "/console", "", ""); c != 303 {
		t.Fatalf("password alone opened the console: %d", c)
	}
	if c, _, _ := b.do(t, "GET", "/gw/v1/orders", "", ""); c != 401 {
		t.Fatalf("password alone opened the shop API: %d", c)
	}
	if c, _, _ := b.do(t, "POST", "/auth/verify", "", `{"token":"`+ch+`","code":"000000"}`); c != 401 {
		t.Fatalf("wrong code: %d", c)
	}
}

func TestAnOldDashboardLinkLandsOnTheConsole(t *testing.T) {
	b := &browser{g: newGW(t, false, paidReply)}
	if c, h, _ := b.do(t, "GET", "/dashboard", "", ""); c != 301 || h.Get("Location") != "/console" {
		t.Fatalf("/dashboard: %d %q, want a permanent move to /console (ADR-097)", c, h.Get("Location"))
	}
}

func TestARecoveryCodeSignsInThroughTheRealRoutes(t *testing.T) {
	g := newGW(t, false, paidReply)
	b := &browser{g: g}
	c, _, body := b.do(t, "POST", "/auth/signup", "", `{"email":"o@shop.example","password":"a long enough password","shopId":"m1","apiKey":"`+key+`"}`)
	if c != 200 {
		t.Fatalf("signup %d %s", c, body)
	}
	secret := field(t, body, "secret")
	c, _, enrol := b.do(t, "POST", "/auth/enrol", "", `{"token":"`+field(t, body, "token")+`","code":"`+codeFor(t, secret)+`"}`)
	if c != 200 {
		t.Fatalf("enrol %d %s", c, enrol)
	}
	var e struct{ RecoveryCodes []string }
	json.Unmarshal([]byte(enrol), &e)
	if len(e.RecoveryCodes) != 10 {
		t.Fatalf("recovery codes: %v", e.RecoveryCodes)
	}
	b.cookie = nil
	_, _, lb := b.do(t, "POST", "/auth/login", "", `{"email":"o@shop.example","password":"a long enough password"}`)
	if c, _, body := b.do(t, "POST", "/auth/verify", "", `{"token":"`+field(t, lb, "challenge")+`","code":"`+e.RecoveryCodes[0]+`"}`); c != 200 {
		t.Fatalf("verify with a recovery code: %d %s", c, body)
	}
	if c, h, page := b.do(t, "GET", "/console", "", ""); c != 200 || !strings.Contains(page, "Console · Agentgrid") || h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("console after both factors: %d %v", c, h)
	}
}

func TestASessionActsAsItsShopAndChangesNeedTheCSRFToken(t *testing.T) {
	g := newGW(t, false, paidReply)
	b := &browser{g: g}
	b.register(t, "owner@shop.example", key)
	if c, _, body := b.do(t, "GET", "/gw/v1/orders", "", ""); c != 200 {
		t.Fatalf("a session cannot read its own shop's orders: %d %s", c, body)
	}
	order := `{"orderId":"S1","amount":"12.00"}`
	if c, _, _ := b.do(t, "POST", "/gw/v1/orders", "", order); c != 401 {
		t.Fatalf("a change without the CSRF token was accepted: %d", c)
	}
	if c, _, _ := b.do(t, "POST", "/gw/v1/orders", "wrong", order); c != 401 {
		t.Fatalf("a change with a wrong CSRF token was accepted: %d", c)
	}
	if c, _, body := b.do(t, "POST", "/gw/v1/orders", b.csrf, order); c != 200 && c != 201 {
		t.Fatalf("a change with the token failed: %d %s", c, body)
	}
	// The API key still works for a server, with no session.
	if c, _ := g.do(t, "GET", "/gw/v1/orders", key, ""); c != 200 {
		t.Fatalf("the API key stopped working: %d", c)
	}
	// After logout the cookie opens nothing.
	old := *b.cookie
	b.do(t, "POST", "/auth/logout", b.csrf, "{}")
	b.cookie = &old
	if c, _, _ := b.do(t, "GET", "/gw/v1/orders", "", ""); c != 401 {
		t.Fatalf("a signed-out session still works: %d", c)
	}
}

func TestSignupNeedsTheShopsLiveKeyAndCannotBeUsedToTakeOverAnAccount(t *testing.T) {
	g := newGW(t, false, paidReply)
	b := &browser{g: g}
	if c, _, _ := b.do(t, "POST", "/auth/signup", "", `{"email":"x@shop.example","password":"a long enough password","shopId":"m1","apiKey":"not-the-key"}`); c != 403 {
		t.Fatalf("signup with a wrong key: %d", c)
	}
	if c, _, _ := b.do(t, "POST", "/auth/signup", "", `{"email":"x@shop.example","password":"a long enough password","shopId":"m2","apiKey":"`+key+`"}`); c != 403 {
		t.Fatalf("signup for a shop the key does not belong to: %d", c)
	}
	// A rotated-away key must not open signup once its grace is over.
	_, _, fresh := rotate(t, g, key, `{"graceHours":1}`)
	g.advance(2 * time.Hour)
	if c, _, _ := b.do(t, "POST", "/auth/signup", "", `{"email":"y@shop.example","password":"a long enough password","shopId":"m1","apiKey":"`+key+`"}`); c != 403 {
		t.Fatalf("signup with a retired key: %d", c)
	}
	if c, _, _ := b.do(t, "POST", "/auth/signup", "", `{"email":"y@shop.example","password":"a long enough password","shopId":"m1","apiKey":"`+fresh+`"}`); c != 200 {
		t.Fatalf("signup with the new key: %d", c)
	}
	b.register(t, "owner@shop.example", fresh)
	if c, _, _ := b.do(t, "POST", "/auth/signup", "", `{"email":"owner@shop.example","password":"another long password","shopId":"m1","apiKey":"`+fresh+`"}`); c != 401 {
		t.Fatalf("a confirmed account could be overwritten: %d", c)
	}
}

func TestLandingLoginAndPayerPagesAreWhereTheyShouldBe(t *testing.T) {
	g := newGW(t, false, paidReply)
	b := &browser{g: g}
	for path, want := range map[string]string{"/": "Payments you can", "/app": `id="mform"`, "/login": `id="f-code"`, "/services": "demo biller"} {
		c, _, page := b.do(t, "GET", path, "", "")
		if c != 200 || !strings.Contains(page, want) {
			t.Errorf("%s: %d, missing %q", path, c, want)
		}
	}
	_, h, _ := b.do(t, "GET", "/login", "", "")
	if h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("Content-Security-Policy"), "form-action 'none'") {
		t.Errorf("the sign-in page must not be framed or cached: %v", h)
	}
	if c, _, _ := b.do(t, "GET", "/nope", "", ""); c != 404 {
		t.Errorf("unknown path: %d", c)
	}
}

func TestOperatorsSeeSignInActivityWithoutSecrets(t *testing.T) {
	g := newGW(t, false, paidReply)
	b := &browser{g: g}
	b.register(t, "owner@shop.example", key)
	b.do(t, "POST", "/auth/login", "", `{"email":"owner@shop.example","password":"not the password"}`)
	s := g.a.OpsSummary()
	if len(s.SignIns) < 3 {
		t.Fatalf("sign-ins in the operator summary: %+v", s.SignIns)
	}
	raw, _ := json.Marshal(s)
	for _, secret := range []string{"a long enough password", "not the password", key, b.csrf, b.cookie.Value} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the operator summary holds a secret: %q", secret)
		}
	}
	if s.SignIns[0].Kind != "signin_failed" || s.SignIns[0].OK {
		t.Fatalf("newest event: %+v", s.SignIns[0])
	}
}
