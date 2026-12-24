package app

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// A shop owner's WhatsApp, through Twilio (ADR-081). The owner sends an order as they would
// type it to a person ("2 cotton tees @ 499 for Asha Traders, due in 15 days"); the message
// is read like a pasted one (ADR-074) and, when everything in it is known, saved as a draft
// invoice. Nothing is issued, sent or paid from WhatsApp: the owner issues the draft in the
// console. The reply goes back in the same HTTP response (TwiML), so receiving needs only
// the auth token.
//
// The handler is served on a port of its own (WHATSAPP_ADDR) that answers this one path, so
// a tunnel to it exposes nothing else of the PSP.

// WhatsAppConfig links Twilio to shops.
type WhatsAppConfig struct {
	AuthToken string // signs Twilio's requests; a request without a valid signature is refused
	// PublicURL is the address Twilio calls, exactly as set in its console. Empty: taken from
	// the request (https and its Host), which still needs the token to be signed.
	PublicURL string
	// Shops maps an owner's WhatsApp number (+919876543210) to their shop's id. A number not
	// here is told it is not linked, and nothing is read.
	Shops map[string]string
}

const whatsAppPath = "/webhooks/twilio/whatsapp"

const whatsAppHelp = "Send an order to draft an invoice, for example: 2 cotton tees @ 499 and 1 kurta @ 899 for Asha Traders, due in 15 days. The customer must already be in your console. Drafts are issued from the console, never from here. Send \"today\" or \"yesterday\" for that day's summary."

// WhatsAppHandler serves Twilio's incoming-message webhook and nothing else.
func (a *App) WhatsAppHandler(cfg WhatsAppConfig) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+whatsAppPath, func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		url := cfg.PublicURL
		if url == "" {
			url = "https://" + r.Host + r.URL.RequestURI()
		}
		if cfg.AuthToken == "" || !twilioSigned(cfg.AuthToken, url, r.PostForm, r.Header.Get("X-Twilio-Signature")) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		from := strings.TrimPrefix(r.PostForm.Get("From"), "whatsapp:")
		shop, ok := a.merchant(cfg.Shops[from])
		if !ok {
			twiml(w, "This number is not linked to an Agentgrid business. Ask the shop's owner to add it.")
			return
		}
		twiml(w, a.whatsAppReply(shop, strings.TrimSpace(r.PostForm.Get("Body"))))
	})
	return mux
}

// whatsAppReply reads one message from shop m's owner and says what was done with it.
func (a *App) whatsAppReply(m Merchant, text string) string {
	switch strings.ToLower(text) {
	case "", "help", "hi", "hello":
		return whatsAppHelp
	case "today", "yesterday": // the daily summary (ADR-073), read-only
		day := a.now().In(shopZone)
		if strings.EqualFold(text, "yesterday") {
			day = day.AddDate(0, 0, -1)
		}
		return strings.Join(a.DigestFor(m, day).Lines, " ")
	}
	p, err := a.ProposeInvoice(m, text)
	if err != nil {
		return "That message could not be read: keep it under 2000 characters. " + whatsAppHelp
	}
	var missing []string
	switch {
	case p.CustomerID == "" && p.NewCustomer != nil && p.NewCustomer.Name != "":
		missing = append(missing, fmt.Sprintf("%q is not a customer yet; add them in the console first", p.NewCustomer.Name))
	case p.CustomerID == "":
		missing = append(missing, "which customer it is for")
	}
	if len(p.Lines) == 0 {
		missing = append(missing, "the items, like 2 cotton tees @ 499")
	}
	lines := make([]invoiceLineIn, 0, len(p.Lines))
	for _, l := range p.Lines {
		if l.ProductID == "" && l.Price == "" {
			missing = append(missing, "a price for "+l.Name)
		}
		lines = append(lines, invoiceLineIn{ProductID: l.ProductID, Name: l.Name, Qty: l.Qty, Price: l.Price, GSTRate: l.GSTRate})
	}
	if len(missing) > 0 {
		return "No draft was saved. Missing: " + strings.Join(missing, "; ") + "."
	}
	inv, err := a.DraftInvoice(m, invoiceIn{CustomerID: p.CustomerID, Lines: lines, DueDays: p.DueDays, Notes: "Drafted from the owner's WhatsApp message."})
	if err != nil {
		return "No draft was saved: " + strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ") + "."
	}
	reply := fmt.Sprintf("Draft invoice saved for %s: %d line(s), total ₹%d.%02d including GST. Issue it from your console under Invoices.", p.Customer, len(inv.Lines), inv.Total/100, inv.Total%100)
	if len(p.Questions) > 0 {
		reply += " Check: " + strings.Join(p.Questions, "; ") + "."
	}
	if len(p.Unread) > 0 {
		reply += " Not read: " + strings.Join(p.Unread, "; ") + "."
	}
	return reply
}

// twilioSigned checks X-Twilio-Signature: base64 of HMAC-SHA1, keyed by the auth token, over
// the full URL followed by every POST parameter's name and value, sorted by name.
func twilioSigned(token, url string, form map[string][]string, sig string) bool {
	if sig == "" {
		return false
	}
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(url)
	for _, k := range keys {
		for _, v := range form[k] {
			b.WriteString(k)
			b.WriteString(v)
		}
	}
	mac := hmac.New(sha1.New, []byte(token))
	mac.Write([]byte(b.String()))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(want), []byte(sig)) == 1
}

// twiml answers Twilio with one message, as text: nothing in it is markup.
func twiml(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	var esc strings.Builder
	_ = xml.EscapeText(&esc, []byte(text))
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Response><Message>%s</Message></Response>`, esc.String())
}

// ParseWhatsAppShops reads WHATSAPP_SHOPS: "+919876543210=shop-id,+91...=other".
func ParseWhatsAppShops(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		phone, shop, ok := strings.Cut(part, "=")
		phone, shop = strings.TrimSpace(phone), strings.TrimSpace(shop)
		if !ok || !strings.HasPrefix(phone, "+") || len(phone) < 8 || shop == "" {
			return nil, fmt.Errorf("want +countrycodenumber=shop-id, got %q", part)
		}
		out[phone] = shop
	}
	return out, nil
}
