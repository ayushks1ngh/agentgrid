package app_test

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// A payment link carries the customer's language to checkout, and a closed link says so in
// that language (ADR-067).
func TestAPaymentLinkSpeaksTheCustomersLanguage(t *testing.T) {
	g, _ := newKeyed(t)
	id := makeLink(t, g, "INV-HI", "99.00")
	if c, loc := open(t, g, id+"?lang=hi"); c != 302 || !strings.HasPrefix(loc, "/checkout/order_") || !strings.HasSuffix(loc, "?lang=hi") {
		t.Fatalf("a Hindi link: %d %s", c, loc)
	}
	if _, loc := open(t, g, id+"?lang=xx"); strings.Contains(loc, "lang=") {
		t.Errorf("a language we do not have is not passed on: %s", loc)
	}
	// A link nobody has opened yet, then cancelled.
	id = makeLink(t, g, "INV-HI-2", "99.00")
	if c, b := g.do(t, "POST", "/gw/v1/links/"+id+"/cancel", key, ""); c != 200 {
		t.Fatalf("cancel: %d %s", c, b)
	}
	get := func(query, accept string) (int, string) {
		req, _ := http.NewRequest("GET", g.ts.URL+"/pay/"+id+query, nil)
		if accept != "" {
			req.Header.Set("Accept-Language", accept)
		}
		resp, err := noRedirect().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, c := range []struct{ query, accept, want, lang string }{
		{"", "", "This payment link was cancelled.", "en"},
		{"", "hi-IN,hi;q=0.9,en;q=0.8", "यह भुगतान लिंक रद्द कर दिया गया।", "hi"},
		{"?lang=hi", "en-GB", "दुकान से नया लिंक माँगें।", "hi"},
		{"", "fr-FR, en;q=0.5", "Ask the shop for a new link.", "en"},
		{"", "ta-IN,ta;q=0.9", "இந்தக் கட்டண இணைப்பு ரத்து செய்யப்பட்டது.", "ta"},
		{"?lang=kn", "", "ಅಂಗಡಿಯಿಂದ ಹೊಸ ಲಿಂಕ್ ಕೇಳಿ.", "kn"},
	} {
		code, body := get(c.query, c.accept)
		if code != http.StatusGone || !strings.Contains(body, c.want) || !strings.Contains(body, "<html lang="+c.lang+">") {
			t.Errorf("%q / %q: %d, want %q in %s", c.query, c.accept, code, c.want, c.lang)
		}
	}
}

// The invoice page takes every word from the catalogue, so it can be shown in Hindi.
func TestTheInvoicePageIsTranslated(t *testing.T) {
	b, err := webFS.ReadFile("web/invoice.html")
	if err != nil {
		t.Fatal(err)
	}
	page := withScripts(t, string(b))
	if !strings.Contains(page, `<script src="/i18n.js"></script>`) || !strings.Contains(page, `id="lang"`) || !strings.Contains(page, "document.documentElement.lang = LANG") {
		t.Fatal("the invoice page must load the catalogue, offer a language and set the page's language")
	}
	script, _ := webFS.ReadFile("web/invoice.js")
	for _, english := range []string{">Bill to<", ">Taxable value<", "Download PDF</a>", ">Total<", `"Paid"`, "Invoice not found"} {
		if strings.Contains(string(script), english) {
			t.Errorf("the invoice script still writes %q itself", english)
		}
	}
}

// The closed-link page speaks every language the page catalogue has, so a person's choice
// on checkout or an invoice also holds when a link has expired.
func TestTheClosedLinkPageCoversEveryCatalogueLanguage(t *testing.T) {
	b, err := webFS.ReadFile("web/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	cat := string(b)
	start := strings.Index(cat, "const CATALOG = {")
	end := strings.Index(cat, "const LOCALE")
	langs := regexp.MustCompile(`(?m)^    ([a-z]{2}): \{`).FindAllStringSubmatch(cat[start:end], -1)
	if len(langs) < 8 {
		t.Fatalf("found %d catalogue languages; the pattern may have stopped matching", len(langs))
	}
	g, _ := newKeyed(t)
	id := makeLink(t, g, "INV-ALL", "99.00")
	if c, b := g.do(t, "POST", "/gw/v1/links/"+id+"/cancel", key, ""); c != 200 {
		t.Fatalf("cancel: %d %s", c, b)
	}
	for _, m := range langs {
		code, body := open(t, g, id+"?lang="+m[1])
		if code != http.StatusGone || !strings.Contains(body, "<html lang="+m[1]+">") {
			t.Errorf("%s: %d, the page is not in that language", m[1], code)
		}
		if m[1] != "en" && strings.Contains(body, "Ask the shop for a new link.") {
			t.Errorf("%s: the page fell back to English", m[1])
		}
	}
}
