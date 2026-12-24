package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Offers (ADR-057): a shop posts a short offer (a title, details, an optional
// code, an end date) and payers see the active ones in the payer app. An offer
// is words only: nothing is applied to a payment automatically; the shop honours
// its code at its own checkout. Text is shown as text, never as markup.

const docOffer = "offer"

// Offer is a shop's offer to payers.
type Offer struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"-"`
	Shop       string    `json:"shop"`
	Title      string    `json:"title"`
	Details    string    `json:"details,omitempty"`
	Code       string    `json:"code,omitempty"`
	Until      time.Time `json:"until"`
	Withdrawn  bool      `json:"withdrawn,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

type storedOffer struct {
	Offer
	ShopID string `json:"shopId"`
}

const maxOffers = 10

// PostOffer adds an offer; a shop has at most ten active at once.
func (a *App) PostOffer(m Merchant, title, details, code, until string) (Offer, error) {
	title, details, code = strings.TrimSpace(title), strings.TrimSpace(details), strings.ToUpper(strings.TrimSpace(code))
	end, err := time.ParseInLocation("2006-01-02", until, ist)
	switch {
	case title == "" || len(title) > 80 || strings.ContainsAny(title, "\r\n"):
		return Offer{}, fmt.Errorf("%w: a title of up to 80 characters on one line", ErrInvalid)
	case len(details) > 300:
		return Offer{}, fmt.Errorf("%w: details are at most 300 characters", ErrInvalid)
	case code != "" && !prefixRE.MatchString(code) && !refRE.MatchString(code):
		return Offer{}, fmt.Errorf("%w: a code is letters, digits, dot, dash or underscore", ErrInvalid)
	case len(code) > 20:
		return Offer{}, fmt.Errorf("%w: a code is at most 20 characters", ErrInvalid)
	case err != nil:
		return Offer{}, fmt.Errorf("%w: until is a date like 2026-11-30", ErrInvalid)
	}
	end = end.Add(24*time.Hour - time.Second) // the whole last day
	if !end.After(a.now()) || end.Sub(a.now()) > 180*24*time.Hour {
		return Offer{}, fmt.Errorf("%w: an offer ends within the next 180 days", ErrInvalid)
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	active := 0
	for _, o := range a.offers {
		if o.MerchantID == m.ID && !o.Withdrawn && o.Until.After(a.now()) {
			active++
		}
	}
	if active >= maxOffers {
		return Offer{}, fmt.Errorf("%w: a shop has at most %d active offers", ErrInvalid, maxOffers)
	}
	name := m.Name
	if b := brandOf(m); b != nil && b.Name != "" {
		name = b.Name
	}
	o := Offer{ID: randID("off_"), MerchantID: m.ID, Shop: name, Title: title, Details: details, Code: code, Until: end, CreatedAt: a.now()}
	if err := a.putDoc(docOffer, o.ID, storedOffer{o, m.ID}); err != nil {
		return Offer{}, err
	}
	a.offers[o.ID] = &o
	return o, nil
}

// WithdrawOffer ends an offer early.
func (a *App) WithdrawOffer(m Merchant, id string) error {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	o, ok := a.offers[id]
	if !ok || o.MerchantID != m.ID {
		return ErrNotFound
	}
	o.Withdrawn = true
	return a.putDoc(docOffer, o.ID, storedOffer{*o, m.ID})
}

// Offers lists offers ending soonest first: a shop's own (all), or every shop's active ones.
func (a *App) Offers(m *Merchant) []Offer {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	out := []Offer{}
	for _, o := range a.offers {
		if m != nil {
			if o.MerchantID == m.ID {
				out = append(out, *o)
			}
		} else if !o.Withdrawn && o.Until.After(a.now()) {
			out = append(out, *o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Until.Before(out[j].Until) })
	return out
}

func (a *App) loadOfferDocsLocked(ctx context.Context, d DocStore) error {
	docs, err := d.LoadDocs(ctx, docOffer)
	if err != nil {
		return err
	}
	for _, raw := range docs {
		var s storedOffer
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("a stored offer cannot be read: %w", err)
		}
		o := s.Offer
		o.MerchantID = s.ShopID
		a.offers[o.ID] = &o
	}
	return nil
}

func (a *App) offerRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/offers", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			writeJSON(w, 200, map[string]any{"offers": a.Offers(&m)})
		}
	})
	mux.HandleFunc("POST /gw/v1/offers", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct{ Title, Details, Code, Until string }
		if !readBody(w, r, &in) {
			return
		}
		o, err := a.PostOffer(m, in.Title, in.Details, in.Code, in.Until)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, o)
	})
	mux.HandleFunc("POST /gw/v1/offers/{id}/withdraw", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		if err := a.WithdrawOffer(m, r.PathValue("id")); err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"withdrawn": true})
	})
	// The payer app's list: every shop's active offers, no shop ids.
	mux.HandleFunc("GET /api/offers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, map[string]any{"offers": a.Offers(nil)})
	})
}
