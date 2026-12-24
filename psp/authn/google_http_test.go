package authn

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func get(h http.Handler, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func cookieNamed(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// fragment reads the instruction the callback put after the #.
func fragment(t *testing.T, w *httptest.ResponseRecorder) (string, url.Values) {
	t.Helper()
	loc := w.Header().Get("Location")
	i := strings.Index(loc, "#")
	if w.Code != 303 || i < 0 {
		t.Fatalf("callback: %d %q", w.Code, loc)
	}
	v, _ := url.ParseQuery(loc[i+1:])
	return loc[:i], v
}

func TestGoogleRoutesSignInThroughTheCodeStep(t *testing.T) {
	f, _ := googleFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	f.googleAccount()

	w := get(mux, "/auth/google/start")
	oc := cookieNamed(w, oidcCookie)
	if w.Code != 303 || !strings.HasPrefix(w.Header().Get("Location"), "https://idp.example/auth") || oc == nil ||
		!oc.HttpOnly || !oc.Secure || oc.SameSite != http.SameSiteLaxMode || oc.Path != "/auth/google/" {
		t.Fatalf("start: %d %q %+v", w.Code, w.Header().Get("Location"), oc)
	}
	state, _ := url.Parse(w.Header().Get("Location"))
	cb := "/auth/google/callback?code=good&state=" + url.QueryEscape(state.Query().Get("state"))

	if w := get(mux, cb); true { // no cookie: refused, and the state is spent
		if path, v := fragment(t, w); path != "/login" || v.Get("g") != "error" || v.Get("m") != "expired" {
			t.Fatalf("callback without the cookie: %s %v", path, v)
		}
	}
	w = get(mux, "/auth/google/start")
	oc = cookieNamed(w, oidcCookie)
	state, _ = url.Parse(w.Header().Get("Location"))
	cb = "/auth/google/callback?code=good&state=" + url.QueryEscape(state.Query().Get("state"))
	w = get(mux, cb, oc)
	if w.Header().Get("Referrer-Policy") != "no-referrer" || cookieNamed(w, CookieName) != nil {
		t.Fatalf("callback headers or a session cookie: %v", w.Header())
	}
	path, v := fragment(t, w)
	if path != "/login" || v.Get("g") != "code" || v.Get("t") == "" || v.Get("e") != "owner@shop.example" {
		t.Fatalf("callback: %s %v", path, v)
	}
	vw := post(mux, "/auth/verify", `{"token":"`+v.Get("t")+`","code":"`+f.code("owner@shop.example")+`"}`, nil, nil)
	if vw.Code != 200 || cookieNamed(vw, CookieName) == nil {
		t.Fatalf("verify after Google: %d %s", vw.Code, vw.Body)
	}
	if w := get(mux, "/auth/google/callback?error=access_denied&state=x"); true {
		if _, v := fragment(t, w); v.Get("m") != "cancelled" {
			t.Fatalf("cancel: %v", v)
		}
	}
}

func TestGoogleLinkRoutesNeedTheSessionAndItsToken(t *testing.T) {
	f, idp := googleFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	f.register("a@x.io")
	idp.id = Identity{Sub: "g-7", Email: "a@gmail.example", EmailVerified: true}
	lw := post(mux, "/auth/login", `{"email":"a@x.io","password":"a long enough password"}`, nil, nil)
	ch := between(lw.Body.String(), `"challenge":"`, `"`)
	vw := post(mux, "/auth/verify", `{"token":"`+ch+`","code":"`+f.code("a@x.io")+`"}`, nil, nil)
	sc := cookieNamed(vw, CookieName)
	csrf := between(vw.Body.String(), `"csrf":"`, `"`)

	if w := post(mux, "/auth/google/link", `{}`, []*http.Cookie{sc}, nil); w.Code != 401 {
		t.Fatalf("link without the CSRF token: %d", w.Code)
	}
	w := post(mux, "/auth/google/link", `{}`, []*http.Cookie{sc}, map[string]string{"X-CSRF": csrf})
	oc := cookieNamed(w, oidcCookie)
	u, _ := url.Parse(between(w.Body.String(), `"url":"`, `"`))
	if w.Code != 200 || oc == nil || u == nil {
		t.Fatalf("link start: %d %s", w.Code, w.Body)
	}
	st, _ := url.ParseQuery(strings.ReplaceAll(u.RawQuery, `&`, "&"))
	cw := get(mux, "/auth/google/callback?code=good&state="+url.QueryEscape(st.Get("state")), oc, sc)
	path, v := fragment(t, cw)
	if path != "/console" || v.Get("g") != "link" {
		t.Fatalf("link callback: %s %v", path, v)
	}
	f.now = f.now.Add(31e9)
	body := `{"token":"` + v.Get("t") + `","code":"` + f.code("a@x.io") + `"}`
	if w := post(mux, "/auth/google/confirm-link", body, []*http.Cookie{sc}, nil); w.Code != 401 {
		t.Fatalf("confirm without the CSRF token: %d", w.Code)
	}
	if w := post(mux, "/auth/google/confirm-link", body, []*http.Cookie{sc}, map[string]string{"X-CSRF": csrf}); w.Code != 200 {
		t.Fatalf("confirm: %d %s", w.Code, w.Body)
	}
	me := get(mux, "/auth/me", sc)
	if !strings.Contains(me.Body.String(), `"google":true`) || !strings.Contains(me.Body.String(), `"password":true`) {
		t.Fatalf("me: %s", me.Body)
	}
	if w := get(mux, "/auth/options"); !strings.Contains(w.Body.String(), `"google":true`) {
		t.Fatalf("options: %s", w.Body)
	}
}
