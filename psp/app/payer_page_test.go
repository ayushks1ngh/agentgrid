package app_test

import (
	"embed"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

//go:embed web
var webFS embed.FS

func payerPage(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(app.New(app.Config{ID: "psp-test"}, nil, nil).Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/app")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// The Services shelf only links to things that exist: every /services#x link must point at a section
// of services.html, every #x link at an element of this page, and nothing on it may move money itself.
func TestTheServicesShelfLinksToRealSections(t *testing.T) {
	page := payerPage(t)
	m := regexp.MustCompile(`(?s)<section id="more".*?</section>`).FindString(page)
	if m == "" {
		t.Fatal("the shelf is missing")
	}
	svc, err := webFS.ReadFile("web/services.html")
	if err != nil {
		t.Fatal(err)
	}
	links := regexp.MustCompile(`href="(/services)?#([a-z]+)"`).FindAllStringSubmatch(m, -1)
	if len(links) < 10 {
		t.Fatalf("expected the service links, found %d", len(links))
	}
	for _, l := range links {
		target := page
		if l[1] != "" {
			target = string(svc)
		}
		if !strings.Contains(target, `id="`+l[2]+`"`) {
			t.Errorf("a shelf link points at #%s (%q), which does not exist", l[2], l[1])
		}
	}
	for _, bad := range []string{"<form", "<script", "<input", "onclick"} {
		if strings.Contains(m, bad) {
			t.Errorf("the shelf contains %q; it must only link", bad)
		}
	}
	if !strings.Contains(m, "demo billers") {
		t.Error("the shelf must say the billers are demo billers")
	}
}

// The page's script looks elements up by id. A typo, or an id removed from the markup, makes that
// line throw in a real browser and the rest of the page stop working: nothing else here would
// notice, because no browser runs in the tests. This checks every id the script uses exists.
func TestEveryElementTheScriptsLookUpExistsInThePage(t *testing.T) {
	for _, name := range []string{"index.html", "console.html", "merchant.html", "services.html"} {
		b, err := webFS.ReadFile("web/" + name)
		if err != nil {
			t.Fatal(err)
		}
		page := withScripts(t, string(b))
		defined := map[string]bool{}
		for _, m := range regexp.MustCompile(`\bid="([^"]+)"`).FindAllStringSubmatch(page, -1) {
			defined[m[1]] = true
		}
		used := regexp.MustCompile(`\$\(\s*['"]([A-Za-z0-9_-]+)['"]\s*\)`).FindAllStringSubmatch(page, -1)
		if len(used) < 5 {
			t.Fatalf("%s: found only %d lookups; the pattern may have stopped matching", name, len(used))
		}
		for _, m := range used {
			if !defined[m[1]] {
				t.Errorf("%s looks up #%s, which is not in the page", name, m[1])
			}
		}
	}
}

func TestThePayerPageLoadsItsHelpersAndTheyAreServed(t *testing.T) {
	page := payerPage(t)
	if !strings.Contains(page, `<script src="/payerlib.js"></script>`) {
		t.Fatal("the page does not load its helper script")
	}
	srv := httptest.NewServer(app.New(app.Config{ID: "psp-test"}, nil, nil).Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/payerlib.js")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "javascript") || !strings.Contains(string(b), "receiptRows") {
		t.Fatalf("the helper script: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

// The helpers that decide what a customer is told (a pending payment is never called failed, a receipt
// never overclaims) are plain JavaScript, tested with node when node is installed.
func TestThePayerHelpersPassTheirNodeTests(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	// The files, not the folder: node 22 and later no longer search a folder given by name.
	files, err := filepath.Glob("jstest/*_test.js")
	if err != nil || len(files) == 0 {
		t.Fatalf("no node tests found in jstest: %v", err)
	}
	out, err := exec.Command(node, append([]string{"--test"}, files...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("node --test failed:\n%s", out)
	}
}

// Every page a person opens must scale to a phone and declare its language, and the checkout page must load
// the helper that decides what a customer is told.
func TestEveryPageIsMobileReadyAndTheCheckoutLoadsItsHelper(t *testing.T) {
	for _, name := range []string{"index.html", "merchant.html", "console.html", "checkout.html", "services.html"} {
		b, err := webFS.ReadFile("web/" + name)
		if err != nil {
			t.Fatal(err)
		}
		page := string(b)
		for _, want := range []string{`<html lang="en">`, `name="viewport" content="width=device-width`, `name="color-scheme"`} {
			if !strings.Contains(page, want) {
				t.Errorf("%s lacks %s", name, want)
			}
		}
	}
	b, _ := webFS.ReadFile("web/checkout.html")
	if !strings.Contains(string(b), `<script src="/checkoutlib.js"></script>`) {
		t.Fatal("the checkout does not load its helper")
	}
	srv := httptest.NewServer(app.New(app.Config{ID: "psp-test"}, nil, nil).Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/checkoutlib.js")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	js, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(js), "returnLink") {
		t.Fatalf("checkoutlib.js: %d", resp.StatusCode)
	}
}
