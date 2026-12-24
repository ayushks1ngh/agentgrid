package app_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

var localScript = regexp.MustCompile(`<script src="/([a-z0-9-]+\.js)"></script>`)

// withScripts is a page followed by the script files it loads from this site. Pages carry no
// inline script (ADR-080), so a test that reads what a page does reads both.
func withScripts(t *testing.T, page string) string {
	t.Helper()
	var all strings.Builder
	all.WriteString(page)
	for _, m := range localScript.FindAllStringSubmatch(page, -1) {
		b, err := webFS.ReadFile("web/" + m[1])
		if err != nil {
			t.Fatalf("the page loads /%s, which is not in web/", m[1])
		}
		all.WriteString("\n")
		all.Write(b)
	}
	return all.String()
}

// No page runs inline script or inline handlers: the policy allows only this site's files
// (ADR-080), so such a script would silently not run.
func TestNoPageCarriesInlineScript(t *testing.T) {
	entries, err := webFS.ReadDir("web")
	if err != nil {
		t.Fatal(err)
	}
	handler := regexp.MustCompile(`<[^>]+\son[a-z]+="`)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".html") {
			continue
		}
		b, _ := webFS.ReadFile("web/" + e.Name())
		page := string(b)
		if regexp.MustCompile(`<script(\s[^>]*)?>`).FindAllString(page, -1) != nil {
			for _, tag := range regexp.MustCompile(`<script(\s[^>]*)?>`).FindAllString(page, -1) {
				if !strings.Contains(tag, "src=") {
					t.Errorf("%s has an inline <script>", e.Name())
				}
			}
		}
		if h := handler.FindString(page); h != "" {
			t.Errorf("%s has an inline handler: %s", e.Name(), h)
		}
		if strings.Contains(page, "javascript:") {
			t.Errorf("%s has a javascript: link", e.Name())
		}
		if !strings.Contains(page, `<script src="/page.js"></script>`) || strings.Index(page, "/page.js") > strings.Index(page, "</head>") {
			t.Errorf("%s must load /page.js in its head, for the saved theme and the theme switch", e.Name())
		}
		withScripts(t, page)
	}
}

// Every page is sent with a policy that runs only this site's script files (ADR-080).
func TestEveryPageRunsOnlyThisSitesScripts(t *testing.T) {
	g, _ := newKeyed(t)
	b := &browser{g: g}
	b.register(t, "owner@shop.example", key)
	for _, path := range []string{"/", "/app", "/services", "/merchant", "/docs", "/status", "/changelog", "/checkout/order_x", "/invoice/inv_x", "/login", "/console"} {
		_, h, _ := b.do(t, "GET", path, "", "")
		csp := h.Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self';") {
			t.Errorf("%s: policy %q", path, csp)
		}
	}
	if !strings.Contains(app.PagePolicy, "img-src 'self' data: blob: https:") || strings.Contains(app.PagePolicy, "frame-ancestors") {
		t.Error("pages must show a shop's https logo, and checkout must stay embeddable (ADR-065)")
	}
}
