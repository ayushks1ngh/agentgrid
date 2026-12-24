package app_test

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

var (
	styleBlock = regexp.MustCompile(`(?s)<style[^>]*>(.*?)</style>`)
	tokenDecl  = regexp.MustCompile(`(--[a-z0-9-]+)\s*:`)
	tokenSet   = regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*([^;}]+)`)
	tokenLink  = `<link rel="stylesheet" href="/tokens.css">`
)

// sharedTokens is every name tokens.css sets.
func sharedTokens(t *testing.T) (map[string]bool, string) {
	t.Helper()
	b, err := webFS.ReadFile("web/tokens.css")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, m := range tokenDecl.FindAllStringSubmatch(string(b), -1) {
		names[m[1]] = true
	}
	if len(names) < 30 {
		t.Fatalf("found only %d tokens; the pattern may have stopped matching", len(names))
	}
	return names, string(b)
}

// A colour is set in one file (ADR-079). A page links that file and does not set a shared token
// again to a literal in its own styles, or a change to the file would silently not reach that page.
// A page may deepen its own shadow, and a shop's branding overrides tokens from script.
func TestEveryPageTakesItsColoursFromTheSharedFile(t *testing.T) {
	shared, _ := sharedTokens(t)
	entries, err := webFS.ReadDir("web")
	if err != nil {
		t.Fatal(err)
	}
	pages := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".html") {
			continue
		}
		pages++
		b, _ := webFS.ReadFile("web/" + e.Name())
		page := string(b)
		if strings.Count(page, tokenLink) != 1 {
			t.Errorf("%s must link /tokens.css once", e.Name())
		}
		if strings.Index(page, tokenLink) > strings.Index(page, "<style") {
			t.Errorf("%s links /tokens.css after its own styles, so its own styles could not build on it", e.Name())
		}
		for _, st := range styleBlock.FindAllStringSubmatch(page, -1) {
			for _, m := range tokenSet.FindAllStringSubmatch(st[1], -1) {
				// A value worked out from other tokens follows the shared file (checkout's
				// tint of a shop's brand colour); a literal is a second copy of it.
				if shared[m[1]] && m[1] != "--shadow" && !strings.Contains(m[2], "var(--") {
					t.Errorf("%s sets %s to %s itself; it belongs in tokens.css", e.Name(), m[1], strings.TrimSpace(m[2]))
				}
			}
		}
	}
	if pages < 11 {
		t.Fatalf("checked only %d pages", pages)
	}
}

// Dark is written twice in tokens.css: for the system's choice and for a person's own. The two
// must not drift apart, and every short name must point at a long name that exists.
func TestTheSharedTokensAgreeWithThemselves(t *testing.T) {
	shared, css := sharedTokens(t)
	block := func(open string) string {
		i := strings.Index(css, open)
		if i < 0 {
			t.Fatalf("tokens.css has no %q block", open)
		}
		body := css[i+len(open):]
		return strings.Join(strings.Fields(body[:strings.Index(body, "}")]), " ")
	}
	system, chosen := block(":root:not([data-theme=light]) {"), block(":root[data-theme=dark] {")
	if system != chosen || !strings.Contains(chosen, "color-scheme: dark") {
		t.Errorf("the two dark blocks differ:\n system: %s\n chosen: %s", system, chosen)
	}
	for _, m := range regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*var\((--[a-z0-9-]+)\)`).FindAllStringSubmatch(css, -1) {
		if !shared[m[2]] {
			t.Errorf("%s points at %s, which tokens.css never sets", m[1], m[2])
		}
	}
	// What a shop's branding and the pages' styles rely on by name.
	for _, name := range []string{"--bg", "--card", "--ink", "--muted", "--line", "--accent", "--accent-2", "--accent-ink", "--ok", "--bad", "--wait", "--info", "--radius", "--radius-sm", "--shadow",
		"--color-background-body", "--color-background-surface", "--color-text-primary", "--color-border", "--color-accent", "--radius-container"} {
		if !shared[name] {
			t.Errorf("tokens.css no longer sets %s", name)
		}
	}
	if !strings.Contains(css, "--radius-container: 16px") || !strings.Contains(css, "--radius-element: 12px") {
		t.Error("the corner radii changed; checkout's branding scales from 16px and 12px")
	}
}

// The file reaches a browser as a stylesheet, the page that takes a password may load it, and the
// payer app keeps it for offline use.
func TestTheSharedTokensAreServedAndAllowed(t *testing.T) {
	a, _ := setup(t, nil)
	h := a.UIHandler()
	get := func(path string) (int, string, string, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code, w.Header().Get("Content-Type"), w.Header().Get("Content-Security-Policy"), w.Body.String()
	}
	if code, ctype, _, body := get("/tokens.css"); code != 200 || !strings.HasPrefix(ctype, "text/css") || !strings.Contains(body, "--color-accent") {
		t.Errorf("/tokens.css: %d %q", code, ctype)
	}
	if _, _, csp, _ := get("/login"); !strings.Contains(csp, "style-src 'self' 'unsafe-inline'") {
		t.Errorf("the login page's policy must let it load the shared stylesheet: %q", csp)
	}
	if _, _, _, sw := get("/sw.js"); !strings.Contains(sw, `"/tokens.css"`) {
		t.Error("the offline shell must keep /tokens.css, or the payer app loses its colours offline")
	}
}
