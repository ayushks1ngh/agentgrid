package app_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/psp/app"
)

const (
	waToken = "test-auth-token"
	waOwner = "+919305000001"
)

// sign is what Twilio sends in X-Twilio-Signature for a POST of form to addr.
func sign(addr string, form url.Values) string {
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	s := addr
	for _, k := range keys {
		s += k + form.Get(k)
	}
	m := hmac.New(sha1.New, []byte(waToken))
	m.Write([]byte(s))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

type waWorld struct {
	g   *gw
	srv *httptest.Server
	url string
}

func newWA(t *testing.T) *waWorld {
	t.Helper()
	g := newGW(t, false, paidReply)
	setupBilling(t, g, "29") // Asha Traders; Cotton tee at 333.33
	shop := g.cfg.Gateway.Merchants[0].ID
	w := &waWorld{g: g}
	w.srv = httptest.NewServer(g.a.WhatsAppHandler(app.WhatsAppConfig{AuthToken: waToken, Shops: map[string]string{waOwner: shop}}))
	t.Cleanup(w.srv.Close)
	w.url = w.srv.URL + "/webhooks/twilio/whatsapp"
	return w
}

// send posts a message as Twilio would. The handler takes the URL from the request (https and
// the Host), so the test signs that.
func (w *waWorld) send(t *testing.T, from, body string, tamper func(url.Values, *http.Request)) (int, string) {
	t.Helper()
	form := url.Values{"From": {"whatsapp:" + from}, "To": {"whatsapp:+14155238886"}, "Body": {body}, "MessageSid": {"SM1"}}
	host := strings.TrimPrefix(w.srv.URL, "http://")
	sig := sign("https://"+host+"/webhooks/twilio/whatsapp", form)
	req, _ := http.NewRequest("POST", w.url, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Twilio-Signature", sig)
	if tamper != nil {
		tamper(form, req)
		req.Body = io.NopCloser(strings.NewReader(form.Encode()))
		req.ContentLength = int64(len(form.Encode()))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func invoicesOf(t *testing.T, g *gw) string {
	t.Helper()
	_, b := g.do(t, "GET", "/gw/v1/invoices", key, "")
	return b
}

func TestAnOwnersWhatsAppOrderBecomesADraftInvoice(t *testing.T) {
	w := newWA(t)
	code, reply := w.send(t, waOwner, "2 cotton tees and 1 kurta @ 899 for Asha Traders, due in 15 days", nil)
	if code != 200 || !strings.Contains(reply, "<Response><Message>Draft invoice saved for Asha Traders: 2 line(s)") || !strings.Contains(reply, "Issue it from your console") {
		t.Fatalf("reply: %d %s", code, reply)
	}
	inv := invoicesOf(t, w.g)
	if !strings.Contains(inv, `"status":"DRAFT"`) || !strings.Contains(inv, "Drafted from the owner") || strings.Contains(inv, `"status":"ISSUED"`) {
		t.Fatalf("one draft, not issued: %s", inv)
	}
}

func TestAnIncompleteMessageSavesNothingAndSaysWhatIsMissing(t *testing.T) {
	w := newWA(t)
	for body, want := range map[string]string{
		"2 cotton tees for Ravi Stores":       `&#34;Ravi Stores&#34; is not a customer yet`,
		"1 brass lamp for Asha Traders":       "a price for brass lamp",
		"please send it soon to Asha Traders": "the items",
		"help":                                "Send an order to draft an invoice",
	} {
		if code, reply := w.send(t, waOwner, body, nil); code != 200 || !strings.Contains(reply, want) {
			t.Errorf("%q: %d %s", body, code, reply)
		}
	}
	if inv := invoicesOf(t, w.g); strings.Contains(inv, `"id":"inv_`) {
		t.Fatalf("nothing should be saved: %s", inv)
	}
}

// Only Twilio, signing with the shop's auth token, reaches the reader, and only a linked
// number is read. Markup in a message comes back as text.
func TestOnlySignedMessagesFromLinkedNumbersAreRead(t *testing.T) {
	w := newWA(t)
	if code, _ := w.send(t, waOwner, "2 cotton tees for Asha Traders", func(_ url.Values, r *http.Request) { r.Header.Del("X-Twilio-Signature") }); code != 403 {
		t.Errorf("no signature: %d", code)
	}
	if code, _ := w.send(t, waOwner, "2 cotton tees for Asha Traders", func(f url.Values, _ *http.Request) { f.Set("Body", "100 cotton tees for Asha Traders") }); code != 403 {
		t.Errorf("a body changed after signing: %d", code)
	}
	if code, reply := w.send(t, "+919999999999", "2 cotton tees for Asha Traders", nil); code != 200 || !strings.Contains(reply, "not linked to an Agentgrid business") {
		t.Errorf("a stranger: %d %s", code, reply)
	}
	if inv := invoicesOf(t, w.g); strings.Contains(inv, `"id":"inv_`) {
		t.Fatalf("nothing should be saved: %s", inv)
	}
	if _, reply := w.send(t, waOwner, "1 <b>lamp</b> for Asha Traders", nil); strings.Contains(reply, "<b>") {
		t.Errorf("markup must come back escaped: %s", reply)
	}
	resp, err := http.Get(w.srv.URL + "/gw/v1/orders")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 && resp.StatusCode != 405 {
		t.Errorf("the WhatsApp port must serve nothing else: /gw/v1/orders is %d", resp.StatusCode)
	}
}

func TestTheShopListIsReadStrictly(t *testing.T) {
	m, err := app.ParseWhatsAppShops(" +919800000001=dev-shop, +14155550100=other ")
	if err != nil || m["+919800000001"] != "dev-shop" || m["+14155550100"] != "other" {
		t.Fatalf("%v %v", m, err)
	}
	for _, bad := range []string{"919800000001=dev-shop", "+91=dev", "+919800000001=", "+919800000001"} {
		if _, err := app.ParseWhatsAppShops(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

// The owner can ask for a day's summary (ADR-073); it reads and saves nothing.
func TestTheOwnerCanAskForTheDaysSummary(t *testing.T) {
	w := newWA(t)
	for _, ask := range []string{"today", "Yesterday"} {
		code, reply := w.send(t, waOwner, ask, nil)
		if code != 200 || !strings.Contains(reply, "you took") || !strings.Contains(reply, "paid order(s)") {
			t.Errorf("%s: %d %s", ask, code, reply)
		}
	}
	if inv := invoicesOf(t, w.g); strings.Contains(inv, `"id":"inv_`) {
		t.Fatalf("a summary saves nothing: %s", inv)
	}
}

// The Twilio sender posts the message as WhatsApp from the shop's number, signed in with the
// account, and reports a refusal without Twilio's words.
func TestTwilioSendsTheCodeAsWhatsApp(t *testing.T) {
	var got url.Values
	var user, pass string
	status := 201
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ = r.BasicAuth()
		_ = r.ParseForm()
		got = r.PostForm
		if r.URL.Path != "/2010-04-01/Accounts/AC00000000000000000000000000000001/Messages.json" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(status)
		io.WriteString(w, `{"message":"secret detail"}`)
	}))
	defer api.Close()
	n, err := app.NewTwilioNotifier("AC00000000000000000000000000000001", "tok", "+14155238886")
	if err != nil {
		t.Fatal(err)
	}
	n.BaseURL = api.URL
	if err := n.Send(context.Background(), "+919800000001", "Your payment code is 123456."); err != nil {
		t.Fatal(err)
	}
	if user != "AC00000000000000000000000000000001" || pass != "tok" || got.Get("From") != "whatsapp:+14155238886" || got.Get("To") != "whatsapp:+919800000001" || got.Get("Body") != "Your payment code is 123456." {
		t.Fatalf("sent %v as %s", got, user)
	}
	status = 400
	if err := n.Send(context.Background(), "+919800000001", "x"); err == nil || !errors.Is(err, app.ErrNotifier) || strings.Contains(err.Error(), "secret detail") {
		t.Errorf("a refusal: %v", err)
	}
	for _, bad := range [][3]string{{"US00000000000000000000000000000001", "tok", "+1415"}, {"AC00000000000000000000000000000001", "", "+14155238886"}, {"AC00000000000000000000000000000001", "tok", "14155238886"}} {
		if _, err := app.NewTwilioNotifier(bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("%v should be refused", bad)
		}
	}
}
