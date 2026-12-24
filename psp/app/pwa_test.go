package app_test

import (
	"bytes"
	"encoding/json"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

func get(t *testing.T, srv *httptest.Server, path string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, b
}

func TestThePayerAppIsInstallable(t *testing.T) {
	srv := httptest.NewServer(app.New(app.Config{ID: "psp-test"}, nil, nil).Handler())
	defer srv.Close()
	resp, b := get(t, srv, "/manifest.webmanifest")
	var m struct {
		Name, StartURL, Display, Scope string
		Icons                          []struct{ Src, Sizes, Purpose string }
		ShareTarget                    struct{ Action, Method string } `json:"share_target"`
	}
	if err := json.Unmarshal(b, &m); err != nil || resp.Header.Get("Content-Type") != "application/manifest+json" {
		t.Fatalf("manifest: %v %q", err, resp.Header.Get("Content-Type"))
	}
	if m.Display != "standalone" || m.ShareTarget.Action != "/app" || m.ShareTarget.Method != "GET" {
		t.Fatalf("manifest fields: %+v", m)
	}
	var maskable bool
	for _, ic := range m.Icons {
		resp, raw := get(t, srv, ic.Src)
		img, err := png.Decode(bytes.NewReader(raw))
		if resp.StatusCode != 200 || err != nil {
			t.Fatalf("icon %s: %d %v", ic.Src, resp.StatusCode, err)
		}
		if want := ic.Sizes; want != "" {
			w := img.Bounds().Dx()
			if !strings.HasPrefix(want, strings.Split(want, "x")[0]) || want != itoa(w)+"x"+itoa(img.Bounds().Dy()) {
				t.Errorf("icon %s is %dx%d, manifest says %s", ic.Src, w, img.Bounds().Dy(), want)
			}
		}
		maskable = maskable || ic.Purpose == "maskable"
	}
	if !maskable {
		t.Fatal("no maskable icon")
	}
	_, page := get(t, srv, "/app")
	for _, want := range []string{`rel="manifest" href="/manifest.webmanifest"`, `name="theme-color"`, `rel="apple-touch-icon"`, `serviceWorker.register('/sw.js')`} {
		if !strings.Contains(withScripts(t, string(page)), want) {
			t.Errorf("the payer app misses %s", want)
		}
	}
}

// The service worker keeps the shell only: anything that moves money, signs in or shows a
// shop's data must go to the network every time.
func TestTheServiceWorkerNeverCachesMoneyOrSignIn(t *testing.T) {
	srv := httptest.NewServer(app.New(app.Config{ID: "psp-test"}, nil, nil).Handler())
	defer srv.Close()
	resp, sw := get(t, srv, "/sw.js")
	if resp.Header.Get("Cache-Control") != "no-cache" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("sw headers: %v", resp.Header)
	}
	for _, path := range []string{`\/api\/`, `\/gw\/`, `\/auth\/`, `\/console`, `\/login`, `\/checkout\/`, `\/pay\/`, `\/invoice\/`} {
		if !strings.Contains(string(sw), path) {
			t.Errorf("the worker does not keep %s on the network", path)
		}
	}
	if !strings.Contains(string(sw), `req.method !== "GET"`) {
		t.Error("the worker would handle requests other than GET")
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
