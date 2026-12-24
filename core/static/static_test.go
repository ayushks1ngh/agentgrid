package static

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

var page = strings.Repeat("<p>a payment page says the same thing many times</p>\n", 200)

func files(t *testing.T) *Files {
	t.Helper()
	s, err := New(fstest.MapFS{
		"index.html": {Data: []byte(page)},
		"app.js":     {Data: []byte("const a = 1;\n")},
		"icon.png":   {Data: bytes.Repeat([]byte{0x89, 'P', 'N', 'G', 0, 0, 0, 0}, 400)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func get(s *Files, method, name string, hdr map[string]string, pre func(http.Header)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/"+name, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	if pre != nil {
		pre(w.Header())
	}
	s.Serve(w, r, name)
	return w
}

func TestAPageIsCompressedOnlyForABrowserThatAsks(t *testing.T) {
	s := files(t)
	plain := get(s, "GET", "index.html", nil, nil)
	if plain.Code != 200 || plain.Header().Get("Content-Encoding") != "" || plain.Body.String() != page {
		t.Fatalf("without Accept-Encoding: %d, encoding %q", plain.Code, plain.Header().Get("Content-Encoding"))
	}
	if plain.Header().Get("Vary") != "Accept-Encoding" {
		t.Error("a file with a compressed copy must say the answer varies by Accept-Encoding")
	}
	z := get(s, "GET", "index.html", map[string]string{"Accept-Encoding": "br, gzip"}, nil)
	if z.Header().Get("Content-Encoding") != "gzip" || z.Body.Len() >= len(page)/4 {
		t.Fatalf("with gzip accepted: encoding %q, %d bytes of %d", z.Header().Get("Content-Encoding"), z.Body.Len(), len(page))
	}
	zr, err := gzip.NewReader(z.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != page {
		t.Error("the compressed page does not unpack to the page")
	}
	if z.Header().Get("ETag") == plain.Header().Get("ETag") {
		t.Error("the compressed and plain copies must not share an ETag")
	}
	if no := get(s, "GET", "index.html", map[string]string{"Accept-Encoding": "gzip;q=0, identity"}, nil); no.Header().Get("Content-Encoding") != "" {
		t.Error("gzip;q=0 refuses gzip")
	}
}

func TestAnUnchangedFileIsNotSentAgain(t *testing.T) {
	s := files(t)
	first := get(s, "GET", "index.html", map[string]string{"Accept-Encoding": "gzip"}, nil)
	tag := first.Header().Get("ETag")
	for _, sent := range []string{tag, "W/" + tag, `"other", ` + tag} {
		again := get(s, "GET", "index.html", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": sent}, nil)
		if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
			t.Errorf("If-None-Match %s: %d with %d bytes", sent, again.Code, again.Body.Len())
		}
		if again.Header().Get("ETag") != tag || again.Header().Get("Content-Encoding") != "" {
			t.Errorf("a 304 repeats the ETag and has no encoding: %v", again.Header())
		}
	}
	if changed := get(s, "GET", "index.html", map[string]string{"If-None-Match": `"an-older-build"`}, nil); changed.Code != 200 {
		t.Errorf("another ETag must get the file, got %d", changed.Code)
	}
}

func TestTheCallersHeadersWin(t *testing.T) {
	s := files(t)
	if d := get(s, "GET", "index.html", nil, nil); d.Header().Get("Cache-Control") != "no-cache" || !strings.HasPrefix(d.Header().Get("Content-Type"), "text/html") {
		t.Errorf("defaults: %v", d.Header())
	}
	w := get(s, "GET", "index.html", map[string]string{"Accept-Encoding": "gzip"}, func(h http.Header) {
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Type", "text/plain")
	})
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "text/plain" || w.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("a no-store page keeps its headers and is still compressed: %v", w.Header())
	}
}

func TestWhatIsNotCompressedAndWhatIsRefused(t *testing.T) {
	s := files(t)
	png := get(s, "GET", "icon.png", map[string]string{"Accept-Encoding": "gzip"}, nil)
	if png.Header().Get("Content-Encoding") != "" || png.Header().Get("Vary") != "" || png.Header().Get("Content-Type") != "image/png" {
		t.Errorf("an image is sent as it is: %v", png.Header())
	}
	if js := get(s, "GET", "app.js", nil, nil); !strings.Contains(js.Header().Get("Content-Type"), "javascript") {
		t.Errorf("a script's type: %q", js.Header().Get("Content-Type"))
	}
	head := get(s, "HEAD", "index.html", nil, nil)
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") == "" {
		t.Errorf("HEAD: %d, %d bytes, length %q", head.Code, head.Body.Len(), head.Header().Get("Content-Length"))
	}
	if get(s, "GET", "missing.html", nil, nil).Code != 404 {
		t.Error("a missing file is 404")
	}
	if get(s, "POST", "index.html", nil, nil).Code != http.StatusMethodNotAllowed {
		t.Error("a file is read, never posted to")
	}
}

func TestThePathPicksTheFile(t *testing.T) {
	s := files(t)
	for path, want := range map[string]int{"/": 200, "/app.js": 200, "/../app.js": 200, "/nope": 404, "/sub/../index.html": 200} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "http://x/", nil)
		r.URL.Path = path
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
	if !s.Has("app.js") || s.Has("nope") {
		t.Error("Has reports what is in the set")
	}
}

func TestPagesGetThePolicyAndOtherFilesDoNot(t *testing.T) {
	s := files(t)
	s.PagePolicy = "script-src 'self'"
	if p := get(s, "GET", "index.html", nil, nil).Header().Get("Content-Security-Policy"); p != "script-src 'self'" {
		t.Errorf("a page's policy: %q", p)
	}
	if p := get(s, "GET", "app.js", nil, nil).Header().Get("Content-Security-Policy"); p != "" {
		t.Errorf("a script needs no page policy: %q", p)
	}
	own := get(s, "GET", "index.html", nil, func(h http.Header) { h.Set("Content-Security-Policy", "default-src 'none'") })
	if p := own.Header().Get("Content-Security-Policy"); p != "default-src 'none'" {
		t.Errorf("the caller's own policy wins: %q", p)
	}
}
