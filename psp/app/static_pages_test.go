package app_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

// Pages and scripts reach a browser compressed, and are not sent again while they have not changed
// (core/static). A page that takes a password is compressed too, and is still never stored.
func TestPagesAreCompressedAndNotSentTwice(t *testing.T) {
	a, _ := setup(t, nil)
	srv := httptest.NewServer(a.UIHandler())
	defer srv.Close()
	get := func(path string, hdr map[string]string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		// Asking for gzip by hand stops the client unpacking it, so the header can be read.
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	gz := map[string]string{"Accept-Encoding": "gzip"}
	for _, path := range []string{"/", "/app", "/services", "/merchant", "/docs", "/status", "/changelog", "/payerlib.js", "/sdk/pay.js", "/openapi.json"} {
		r := get(path, gz)
		if r.StatusCode != 200 || r.Header.Get("Content-Encoding") != "gzip" {
			t.Errorf("%s: %d, encoding %q", path, r.StatusCode, r.Header.Get("Content-Encoding"))
			continue
		}
		tag := r.Header.Get("ETag")
		if tag == "" || r.Header.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: ETag %q, Cache-Control %q", path, tag, r.Header.Get("Cache-Control"))
		}
		if again := get(path, map[string]string{"Accept-Encoding": "gzip", "If-None-Match": tag}); again.StatusCode != http.StatusNotModified {
			t.Errorf("%s asked again with its ETag: %d, want 304", path, again.StatusCode)
		}
	}
	login := get("/login", gz)
	if login.Header.Get("Content-Encoding") != "gzip" || login.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("the login page is compressed and never stored: encoding %q, Cache-Control %q", login.Header.Get("Content-Encoding"), login.Header.Get("Cache-Control"))
	}
	if !strings.Contains(login.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Error("the login page lost its security policy")
	}
	if plain := get("/", nil); plain.Header.Get("Content-Encoding") != "" {
		t.Error("a client that did not ask for gzip must get the page as it is")
	}
}

// With SITE_URL set, the app's home page sends people to the public website (ADR-097); without
// it, the app serves its own landing page as before. Nothing else moves.
func TestTheHomePageCanSendPeopleToTheWebsite(t *testing.T) {
	a := app.New(app.Config{ID: "psp-test", Cell: 1, HomeURL: "https://agentgrid.site"}, nil, nil)
	h := a.UIHandler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://agentgrid.site" {
		t.Fatalf("home: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/app", nil))
	if rec.Code != 200 {
		t.Fatalf("/app still opens: %d", rec.Code)
	}
}

// The cookie notice is one file shared with the website (ADR-097): the copy here must stay equal to
// site/cookies.js, and every page loads it through page.js.
func TestTheCookieNoticeMatchesTheWebsite(t *testing.T) {
	ours, err := os.ReadFile("web/cookies.js")
	if err != nil {
		t.Fatal(err)
	}
	site, err := os.ReadFile("../../site/cookies.js")
	if err != nil {
		t.Skip("no website checkout next to this module")
	}
	if !bytes.Equal(ours, site) {
		t.Fatal("psp/app/web/cookies.js differs from site/cookies.js: copy the website's file over")
	}
	page, _ := os.ReadFile("web/page.js")
	if !bytes.Contains(page, []byte("'/cookies.js'")) {
		t.Fatal("page.js no longer loads the cookie notice")
	}
	a, _ := setup(t, nil)
	rec := httptest.NewRecorder()
	a.UIHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/cookies.js", nil))
	if rec.Code != 200 {
		t.Fatalf("/cookies.js: %d", rec.Code)
	}
}
