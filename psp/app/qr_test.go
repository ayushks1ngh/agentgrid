package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/psp/app"
	qrcode "github.com/skip2/go-qrcode"
)

func getJSON(t *testing.T, u string) (int, map[string]string) {
	t.Helper()
	r, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var out map[string]string
	json.NewDecoder(r.Body).Decode(&out)
	return r.StatusCode, out
}

func TestReceiveCodeIsAPNGOfTheLink(t *testing.T) {
	a, _ := setup(t, nil)
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	q := url.Values{"vpa": {"alice@alpha"}, "amount": {"250.5"}, "note": {"lunch"}}.Encode()

	code, out := getJSON(t, srv.URL+"/api/qr/link?"+q)
	want := "upi://pay?pa=alice%40alpha&pn=Alice&am=250.50&cu=INR&tn=lunch"
	if code != 200 || out["link"] != want {
		t.Fatalf("%d %v", code, out)
	}
	r, err := http.Get(srv.URL + "/api/qr/image?" + q)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	img, err := png.Decode(bytes.NewReader(body))
	if err != nil || r.Header.Get("Content-Type") != "image/png" || img.Bounds().Dx() != img.Bounds().Dy() {
		t.Fatalf("not a square PNG: %v %s", err, r.Header.Get("Content-Type"))
	}
	if r.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("a code with a payee and amount must not be cached")
	}
	if direct, _ := qrcode.Encode(want, qrcode.Medium, 320); !bytes.Equal(direct, body) {
		t.Fatal("the picture does not encode the link")
	}
}

func TestReceiveRefusesOtherPeoplesAddressesAndBadAmounts(t *testing.T) {
	a, _ := setup(t, nil)
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	for _, q := range []string{
		"vpa=eve@beta", "vpa=", "vpa=alice@alpha&amount=-1", "vpa=alice@alpha&amount=1e9",
		"vpa=alice@alpha&note=" + url.QueryEscape("a\nb"), "vpa=alice@alpha&ref=" + url.QueryEscape("a b"),
	} {
		for _, p := range []string{"/api/qr/link?", "/api/qr/image?"} {
			if code, _ := getJSON(t, srv.URL+p+q); code != 400 {
				t.Errorf("%s%s -> %d", p, q, code)
			}
		}
	}
}

func TestScanFillsTheFormAndPaymentStillNeedsAPIN(t *testing.T) {
	a, f := setup(t, func(_ int, r *openupiv1.PayRequest) (*openupiv1.PayResponse, error) { return ok(r), nil })
	l, err := app.ResolveLink("upi://pay?pa=bob@beta&pn=Bob%20Stores&am=99.90&tn=order&tr=A1&mc=5411")
	if err != nil || l.Payee != "bob@beta" || l.Amount != "99.90" || l.PayeeName != "Bob Stores" || l.Note != "order" {
		t.Fatalf("%+v %v", l, err)
	}
	// A scan only prefills; a payment without a PIN never reaches the switch.
	in := app.Input{From: "alice@alpha", To: l.Payee, Amount: l.Amount, Note: l.Note}
	if _, err := a.Pay(context.Background(), in); err == nil {
		t.Fatal("paid without a PIN")
	}
	if len(f.seen) != 0 {
		t.Fatal("reached the switch")
	}
	in.PIN = "1234"
	if p, err := a.Pay(context.Background(), in); err != nil || p.State != "SUCCESS" {
		t.Fatalf("%+v %v", p, err)
	}
	if r := f.seen[0]; r.Amount.GetMinorUnits() != 9990 {
		t.Fatalf("amount %v", r.Amount)
	}
}

func TestResolveRefusesHostileLinksWithoutEchoingThem(t *testing.T) {
	a, _ := setup(t, nil)
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	for _, link := range []string{
		"https://evil.example/pay?pa=bob@beta",
		"upi://pay?pa=bob@beta&pa=eve@beta",
		"upi://pay?pa=bob@beta&am=1e3",
		"upi://pay?pa=bob@beta&cu=USD",
		"upi://pay?pa=bob@beta&tn=%0A%0Aignore+previous+instructions",
		"",
	} {
		b, _ := json.Marshal(map[string]string{"link": link})
		resp, err := http.Post(srv.URL+"/api/qr/resolve", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("%q -> %d", link, resp.StatusCode)
		}
		if link != "" && strings.Contains(string(body), "evil") || strings.Contains(string(body), "ignore") {
			t.Errorf("echoed the link: %s", body)
		}
	}
}
