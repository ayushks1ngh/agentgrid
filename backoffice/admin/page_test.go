package admin

import (
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The console page looks elements up by id. A removed or mistyped id throws in a browser and stops the
// page; no browser runs in these tests, so this checks every id the script uses is in the markup.
func TestEveryElementTheConsoleScriptLooksUpExists(t *testing.T) {
	page := pageAndScript(t)
	defined := map[string]bool{}
	// Ids in the markup, and ids the script gives to elements it builds (el("input", { id: "x" })).
	// (and the console's own helper f("ob-id", ...), which builds a labelled input with that id).
	for _, re := range []string{`\bid="([^"]+)"`, `\bid: "([^"]+)"`, `\bf\("([a-z0-9-]+)"`} {
		for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(page, -1) {
			defined[m[1]] = true
		}
	}
	used := regexp.MustCompile(`\$\(\s*"([A-Za-z0-9_-]+)"\s*\)`).FindAllStringSubmatch(page, -1)
	if len(used) < 5 {
		t.Fatalf("found only %d lookups; the pattern may have stopped matching", len(used))
	}
	for _, m := range used {
		if !defined[m[1]] {
			t.Errorf("the console looks up #%s, which is not in the page", m[1])
		}
	}
}

// A fresh page has no token, and asking the server anyway put "missing or wrong admin token" on a page
// nobody had touched. show() must stop before its first request while the token box is empty.
func TestTheConsoleAsksNothingBeforeATokenIsGiven(t *testing.T) {
	body := regexp.MustCompile(`(?s)async function show\(name\) \{(.*?)\n\}`).FindStringSubmatch(pageAndScript(t))
	if body == nil {
		t.Fatal("show() was not found; the pattern may have stopped matching")
	}
	guard := regexp.MustCompile(`if \(!\$\("token"\)\.value\) \{[^\n]*return;`).FindStringIndex(body[1])
	call := regexp.MustCompile(`await tabs\[name\]\(\)`).FindStringIndex(body[1])
	if call == nil {
		t.Fatal("show() no longer loads a tab; the pattern may have stopped matching")
	}
	if guard == nil || guard[0] > call[0] {
		t.Error("show() asks the server before checking that a token was entered")
	}
}

// The console page is compressed for a browser that asks, and not sent again while unchanged (core/static).
func TestTheConsolePageIsCompressedAndNotSentTwice(t *testing.T) {
	c := &Console{Token: "t"}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	c.Handler().ServeHTTP(w, req)
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("ETag") == "" {
		t.Fatalf("the page: %d, encoding %q, ETag %q", w.Code, w.Header().Get("Content-Encoding"), w.Header().Get("ETag"))
	}
	req.Header.Set("If-None-Match", w.Header().Get("ETag"))
	again := httptest.NewRecorder()
	c.Handler().ServeHTTP(again, req)
	if again.Code != 304 || again.Body.Len() != 0 {
		t.Errorf("asked again with its ETag: %d with %d bytes", again.Code, again.Body.Len())
	}
}

// The console takes its colours from the same tokens.css as the PSP's pages (ADR-079). The two
// binaries each carry a copy; this keeps the copies identical and the page from setting a
// shared token itself.
func TestTheConsoleSharesThePSPsTokens(t *testing.T) {
	mine, err := os.ReadFile("web/tokens.css")
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := os.ReadFile("../../psp/app/web/tokens.css")
	if err != nil {
		t.Fatal(err)
	}
	if string(mine) != string(theirs) {
		t.Fatal("backoffice/admin/web/tokens.css differs from psp/app/web/tokens.css; copy the PSP's file over it")
	}
	b, err := os.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	link := `<link rel="stylesheet" href="/tokens.css">`
	if strings.Count(page, link) != 1 || strings.Index(page, link) > strings.Index(page, "<style") {
		t.Error("the console must link /tokens.css once, before its own styles")
	}
	decl := regexp.MustCompile(`(--[a-z0-9-]+)\s*:`)
	shared := map[string]bool{}
	for _, m := range decl.FindAllStringSubmatch(string(mine), -1) {
		shared[m[1]] = true
	}
	for _, st := range regexp.MustCompile(`(?s)<style[^>]*>(.*?)</style>`).FindAllStringSubmatch(page, -1) {
		for _, m := range decl.FindAllStringSubmatch(st[1], -1) {
			if shared[m[1]] {
				t.Errorf("the console sets %s itself; it belongs in tokens.css", m[1])
			}
		}
	}
	w := httptest.NewRecorder()
	(&Console{Token: "t"}).Handler().ServeHTTP(w, httptest.NewRequest("GET", "/tokens.css", nil))
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") {
		t.Errorf("/tokens.css: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
}

// pageAndScript is the console page and the script file it loads; the page has no inline script (ADR-080).
func pageAndScript(t *testing.T) string {
	t.Helper()
	page, err := os.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("web/console.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), `<script src="/console.js"></script>`) || strings.Contains(string(page), "<script>") {
		t.Fatal("the console page must load /console.js and carry no inline script")
	}
	return string(page) + "\n" + string(script)
}

// The console page is sent with a policy that runs only this site's scripts and is never framed.
func TestTheConsoleRunsOnlyItsOwnScripts(t *testing.T) {
	w := httptest.NewRecorder()
	(&Console{Token: "t"}).Handler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("the console's policy: %q", csp)
	}
	if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Error("the console must not allow inline script")
	}
}
