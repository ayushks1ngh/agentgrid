package app

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// A payment link is a URL a shop can send to a customer (a message, an invoice) with no
// website behind it. Opening it takes the customer to the checkout of an order made for it.
// The link lives for days; each order behind it lives for minutes, so a link opened a day
// later gets a fresh order while one already paid keeps pointing at its paid order and is
// not paid twice. Orders are made on the first open, with a reference derived from the link,
// so two people opening it at the same moment get the same order.

// Link is a payment link.
type Link struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"merchantId"`
	Ref        string    `json:"ref"` // the shop's own reference; the same one again is the same link
	Amount     int64     `json:"amount"`
	Note       string    `json:"note,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Cancelled  bool      `json:"cancelled,omitempty"`
	Orders     []string  `json:"orders,omitempty"` // order ids made for it, oldest first
}

// LinkInput is a shop's request for a link.
type LinkInput struct {
	LinkID string `json:"linkId"`
	Amount string `json:"amount"`
	Note   string `json:"note"`
	TTL    int32  `json:"ttlSeconds"` // 3600 to 7776000 (90 days); default 7 days
}

var (
	// ErrLinkMismatch: the shop's linkId exists with another amount.
	ErrLinkMismatch = errors.New("LINK_AMOUNT_MISMATCH: this linkId already exists with a different amount")
	linkOrderTTL    = 15 * time.Minute
)

func (a *App) linkView(l *Link, lastStatus string) map[string]any {
	status := "ACTIVE"
	switch {
	case lastStatus == "PAID" || lastStatus == "PROCESSING" || lastStatus == "REVERSED":
		status = lastStatus
	case l.Cancelled:
		status = "CANCELLED"
	case !a.now().Before(l.ExpiresAt):
		status = "EXPIRED"
	}
	return map[string]any{"id": l.ID, "linkId": l.Ref, "amount": rupees(l.Amount), "amountPaise": l.Amount, "note": l.Note, "status": status,
		"url": a.publicBase(l.MerchantID) + "/pay/" + l.ID, "createdAt": l.CreatedAt, "expiresAt": l.ExpiresAt, "orders": l.Orders}
}

// CreateLink makes a payment link, or returns the one the shop already made with this linkId.
func (a *App) CreateLink(m Merchant, in LinkInput) (map[string]any, error) {
	amt, err := ParseAmount(in.Amount)
	if err != nil {
		return nil, err
	}
	if !refRE.MatchString(in.LinkID) {
		return nil, fmt.Errorf("%w: linkId must be 1 to 64 letters, digits or . _ : -", ErrInvalid)
	}
	if len(in.Note) > 100 {
		return nil, fmt.Errorf("%w: note is too long", ErrInvalid)
	}
	ttl := time.Duration(in.TTL) * time.Second
	if ttl == 0 {
		ttl = 7 * 24 * time.Hour
	}
	if ttl < time.Hour || ttl > 90*24*time.Hour {
		return nil, fmt.Errorf("%w: ttlSeconds must be between 3600 and 7776000", ErrInvalid)
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if id, ok := a.linkRef[m.ID+"/"+in.LinkID]; ok {
		l := a.links[id]
		if l.Amount != amt {
			return nil, ErrLinkMismatch
		}
		return a.linkView(l, ""), nil
	}
	now := a.now()
	l := &Link{ID: randID("link_"), MerchantID: m.ID, Ref: in.LinkID, Amount: amt, Note: in.Note, CreatedAt: now, ExpiresAt: now.Add(ttl)}
	if err := a.putDoc(docLink, l.ID, l); err != nil {
		return nil, fmt.Errorf("could not save the link: %w", err)
	}
	a.links[l.ID] = l
	a.linkRef[m.ID+"/"+in.LinkID] = l.ID
	return a.linkView(l, ""), nil
}

// Links lists a shop's links, newest first, each with the state of its latest order.
func (a *App) Links(m Merchant) []map[string]any {
	a.gmu.Lock()
	var mine []*Link
	for _, l := range a.links {
		if l.MerchantID == m.ID {
			mine = append(mine, l)
		}
	}
	sort.Slice(mine, func(i, j int) bool {
		if !mine[i].CreatedAt.Equal(mine[j].CreatedAt) {
			return mine[i].CreatedAt.After(mine[j].CreatedAt)
		}
		return mine[i].ID > mine[j].ID
	})
	if len(mine) > 200 {
		mine = mine[:200]
	}
	snap := make([]Link, len(mine))
	for i, l := range mine {
		snap[i] = *l
	}
	a.gmu.Unlock()
	out := make([]map[string]any, 0, len(snap))
	for i := range snap {
		last := ""
		if n := len(snap[i].Orders); n > 0 {
			if o, ok := a.GetOrder(snap[i].Orders[n-1]); ok {
				last = o.Status
			}
		}
		out = append(out, a.linkView(&snap[i], last))
	}
	return out
}

// CancelLink stops a link from making new orders. An order already made keeps working: a
// customer part-way through paying is not cut off.
func (a *App) CancelLink(m Merchant, id string) error {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	l, ok := a.links[id]
	if !ok || l.MerchantID != m.ID {
		return ErrNotFound
	}
	if l.Cancelled {
		return nil
	}
	l.Cancelled = true
	if err := a.putDoc(docLink, l.ID, l); err != nil {
		l.Cancelled = false
		return fmt.Errorf("could not save the link: %w", err)
	}
	return nil
}

// OpenLink decides where a customer who opened a link goes: the order id to pay or see, or a
// reason there is nothing to pay.
func (a *App) OpenLink(ctx context.Context, id string) (orderID, why string, err error) {
	a.gmu.Lock()
	l, ok := a.links[id]
	if !ok {
		a.gmu.Unlock()
		return "", "", ErrNotFound
	}
	snap := *l
	a.gmu.Unlock()
	if a.afterLinkSnap != nil {
		a.afterLinkSnap() // a test seam: lets a test hold two openers at the same decision
	}
	m, ok := a.merchant(snap.MerchantID)
	if !ok {
		return "", "", ErrNotFound
	}
	last := ""
	status := ""
	if n := len(snap.Orders); n > 0 {
		last = snap.Orders[n-1]
		if o, ok := a.GetOrder(last); ok {
			status = o.Status
		}
	}
	switch status {
	case "PAID", "PROCESSING", "REVERSED":
		return last, "", nil // single use: a paid link shows its paid order
	}
	if status == "CREATED" || status == "FAILED" {
		return last, "", nil // still open; the customer can pay or try again, even if the link was cancelled meanwhile
	}
	if snap.Cancelled {
		return "", "This payment link was cancelled.", nil
	}
	if !a.now().Before(snap.ExpiresAt) {
		return "", "This payment link has expired.", nil
	}
	// No order yet, or the last one ran out: make the next, with a reference derived from the
	// link so that two openers at once share it.
	ref := fmt.Sprintf("%s:%d", snap.ID, len(snap.Orders)+1)
	o, err := a.CreateOrder(m, OrderInput{OrderID: ref, Amount: rupees(snap.Amount), Note: snap.Note, TTL: int32(linkOrderTTL / time.Second)})
	if err != nil {
		return "", "", err
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	cur := a.links[id]
	have := false
	for _, x := range cur.Orders {
		have = have || x == o.ID
	}
	if !have {
		cur.Orders = append(cur.Orders, o.ID)
		if err := a.putDoc(docLink, cur.ID, cur); err != nil {
			cur.Orders = cur.Orders[:len(cur.Orders)-1]
			return "", "", fmt.Errorf("could not save the link: %w", err)
		}
	}
	return o.ID, "", nil
}

func (a *App) linkRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("POST /gw/v1/links", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in LinkInput
		if !readBody(w, r, &in) {
			return
		}
		v, err := a.CreateLink(m, in)
		switch {
		case errors.Is(err, ErrLinkMismatch):
			writeJSON(w, 409, map[string]string{"error": err.Error(), "code": "LINK_AMOUNT_MISMATCH"})
		case err != nil:
			gwErr(w, err)
		default:
			writeJSON(w, 200, v)
		}
	})
	mux.HandleFunc("GET /gw/v1/links", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		writeJSON(w, 200, map[string]any{"links": a.Links(m)})
	})
	mux.HandleFunc("POST /gw/v1/links/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		if err := a.CancelLink(m, r.PathValue("id")); err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"cancelled": true})
	})
	// The customer's side: no key, the link id is the capability.
	mux.HandleFunc("GET /pay/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		orderID, why, err := a.OpenLink(r.Context(), r.PathValue("id"))
		switch {
		case errors.Is(err, ErrNotFound):
			http.NotFound(w, r)
		case err != nil:
			http.Error(w, "something went wrong, please try again", http.StatusInternalServerError)
		case why != "":
			lang := linkLanguage(r)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusGone)
			fmt.Fprintf(w, "<!doctype html><html lang=%s><meta charset=utf-8><meta name=viewport content='width=device-width,initial-scale=1'><title>%s</title><body style='font-family:system-ui;max-width:28rem;margin:4rem auto;padding:0 1rem'><h1>%s</h1><p>%s</p>",
				lang, linkWords[lang]["title"], html.EscapeString(linkWords[lang][why]), linkWords[lang]["again"])
		default:
			q := url.Values{}
			if t := r.URL.Query().Get("theme"); t == "light" || t == "dark" { // from the embedded checkout (ADR-065)
				q.Set("theme", t)
			}
			if l := r.URL.Query().Get("lang"); linkWords[l] != nil { // from a Hindi invoice (ADR-067)
				q.Set("lang", l)
			}
			to := "/checkout/" + orderID
			if len(q) > 0 {
				to += "?" + q.Encode()
			}
			http.Redirect(w, r, to, http.StatusFound)
		}
	})
}

// The page a closed payment link shows, in the customer's language (ADR-067): every language
// of the page catalogue (psp/app/web/i18n.js), a test checks. The keys of a language are
// OpenLink's reasons, in English, plus the title and the next step. Only English is reviewed.
var linkWords = map[string]map[string]string{
	"en": {"title": "Payment link", "again": "Ask the shop for a new link.",
		"This payment link was cancelled.": "This payment link was cancelled.",
		"This payment link has expired.":   "This payment link has expired."},
	"hi": {"title": "भुगतान लिंक", "again": "दुकान से नया लिंक माँगें।",
		"This payment link was cancelled.": "यह भुगतान लिंक रद्द कर दिया गया।",
		"This payment link has expired.":   "इस भुगतान लिंक की समय सीमा समाप्त हो गई।"},
	"ta": {"title": "கட்டண இணைப்பு", "again": "கடையிடம் புதிய இணைப்பைக் கேளுங்கள்.",
		"This payment link was cancelled.": "இந்தக் கட்டண இணைப்பு ரத்து செய்யப்பட்டது.",
		"This payment link has expired.":   "இந்தக் கட்டண இணைப்பின் நேரம் முடிந்துவிட்டது."},
	"bn": {"title": "পেমেন্ট লিংক", "again": "দোকানের কাছে নতুন লিংক চান।",
		"This payment link was cancelled.": "এই পেমেন্ট লিংকটি বাতিল করা হয়েছে।",
		"This payment link has expired.":   "এই পেমেন্ট লিংকের সময় শেষ হয়ে গেছে।"},
	"mr": {"title": "पेमेंट लिंक", "again": "दुकानाकडून नवीन लिंक मागा.",
		"This payment link was cancelled.": "ही पेमेंट लिंक रद्द केली आहे.",
		"This payment link has expired.":   "या पेमेंट लिंकची मुदत संपली आहे."},
	"te": {"title": "చెల్లింపు లింక్", "again": "షాప్‌ను కొత్త లింక్ అడగండి.",
		"This payment link was cancelled.": "ఈ చెల్లింపు లింక్ రద్దు చేయబడింది.",
		"This payment link has expired.":   "ఈ చెల్లింపు లింక్ గడువు ముగిసింది."},
	"gu": {"title": "ચુકવણી લિંક", "again": "દુકાન પાસેથી નવી લિંક માંગો.",
		"This payment link was cancelled.": "આ ચુકવણી લિંક રદ કરવામાં આવી છે.",
		"This payment link has expired.":   "આ ચુકવણી લિંકની મુદત પૂરી થઈ ગઈ છે."},
	"kn": {"title": "ಪಾವತಿ ಲಿಂಕ್", "again": "ಅಂಗಡಿಯಿಂದ ಹೊಸ ಲಿಂಕ್ ಕೇಳಿ.",
		"This payment link was cancelled.": "ಈ ಪಾವತಿ ಲಿಂಕ್ ರದ್ದಾಗಿದೆ.",
		"This payment link has expired.":   "ಈ ಪಾವತಿ ಲಿಂಕ್‌ನ ಅವಧಿ ಮುಗಿದಿದೆ."},
}

// linkLanguage is ?lang= when it names a language we have, else the first language of the
// browser's list we have, else English.
func linkLanguage(r *http.Request) string {
	if l := r.URL.Query().Get("lang"); linkWords[l] != nil {
		return l
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		tag, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		base, _, _ := strings.Cut(strings.ToLower(tag), "-")
		if linkWords[base] != nil {
			return base
		}
	}
	return "en"
}
