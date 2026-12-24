package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"
)

// White-label (ADR-066). A shop sets how its customer pages look and what its receipt
// says, from the console. Each field it sets wins over the operator's merchants file;
// a field it leaves empty falls back to the file, then to OpenUPI's own look. Nothing
// here is HTML or CSS: names and text are plain text, colours are #rrggbb, sizes and
// fonts come from fixed lists, and the page checks them again before use.

const docBrand = "brand"

// Brand is what a shop may set. Every field is optional.
type Brand struct {
	Name        string `json:"name,omitempty"`
	LogoURL     string `json:"logoUrl,omitempty"`
	Color       string `json:"color,omitempty"`       // the accent
	Color2      string `json:"color2,omitempty"`      // the second accent of the gradient; empty: a lighter Color
	Radius      *int   `json:"radius,omitempty"`      // corner radius in px, 0 to 24
	Font        string `json:"font,omitempty"`        // one of brandFonts
	Appearance  string `json:"appearance,omitempty"`  // auto, light or dark
	ReceiptNote string `json:"receiptNote,omitempty"` // shown once paid; {shop} {amount} {order} are filled in
	Support     string `json:"support,omitempty"`     // how a customer reaches the shop, shown on the receipt
}

var brandFonts = map[string]bool{"system": true, "rounded": true, "serif": true, "mono": true}

type brandStore struct {
	mu sync.Mutex // taken after gmu, never before it
	by map[string]Brand
}

func (s *brandStore) get(mid string) (Brand, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.by[mid]
	return b, ok
}

func (s *brandStore) put(mid string, b Brand) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.by == nil {
		s.by = map[string]Brand{}
	}
	s.by[mid] = b
}

func plainLine(s string, max int) bool {
	if utf8.RuneCountInString(s) > max {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// ValidateBrand checks what a shop sends. who names it in errors.
func ValidateBrand(b Brand) error {
	switch {
	case !plainLine(b.Name, 60):
		return fmt.Errorf("%w: name is at most 60 characters on one line", ErrInvalid)
	case b.Color != "" && !validHexColor(b.Color), b.Color2 != "" && !validHexColor(b.Color2):
		return fmt.Errorf("%w: colours look like #rgb or #rrggbb", ErrInvalid)
	case b.Radius != nil && (*b.Radius < 0 || *b.Radius > 24):
		return fmt.Errorf("%w: radius is 0 to 24", ErrInvalid)
	case b.Font != "" && !brandFonts[b.Font]:
		return fmt.Errorf("%w: font is system, rounded, serif or mono", ErrInvalid)
	case b.Appearance != "" && b.Appearance != "auto" && b.Appearance != "light" && b.Appearance != "dark":
		return fmt.Errorf("%w: appearance is auto, light or dark", ErrInvalid)
	case !plainLine(b.ReceiptNote, 280):
		return fmt.Errorf("%w: the receipt note is at most 280 characters on one line", ErrInvalid)
	case !plainLine(b.Support, 120):
		return fmt.Errorf("%w: support is at most 120 characters on one line", ErrInvalid)
	}
	if b.LogoURL != "" {
		if err := ValidateBranding(Merchant{ID: "brand", LogoURL: b.LogoURL}); err != nil {
			return fmt.Errorf("%w: the logo must be an https address of at most 300 characters", ErrInvalid)
		}
	}
	return nil
}

// withBrand lays the shop's own brand over what the operator's file says.
func (a *App) withBrand(m Merchant) Merchant {
	b, ok := a.brands.get(m.ID)
	if !ok {
		return m
	}
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	set(&m.BrandName, b.Name)
	set(&m.LogoURL, b.LogoURL)
	set(&m.BrandColor, b.Color)
	set(&m.BrandColor2, b.Color2)
	set(&m.BrandFont, b.Font)
	set(&m.BrandAppearance, b.Appearance)
	set(&m.ReceiptNote, b.ReceiptNote)
	set(&m.Support, b.Support)
	if b.Radius != nil {
		r := *b.Radius
		m.BrandRadius = &r
	}
	return m
}

// SetBrand saves the shop's brand. An empty field clears it back to the operator's file.
func (a *App) SetBrand(m Merchant, b Brand) (Brand, error) {
	b.Name, b.LogoURL, b.ReceiptNote, b.Support = strings.TrimSpace(b.Name), strings.TrimSpace(b.LogoURL), strings.TrimSpace(b.ReceiptNote), strings.TrimSpace(b.Support)
	b.Color, b.Color2 = strings.ToLower(strings.TrimSpace(b.Color)), strings.ToLower(strings.TrimSpace(b.Color2))
	if err := ValidateBrand(b); err != nil {
		return Brand{}, err
	}
	if err := a.putDoc(docBrand, m.ID, b); err != nil {
		return Brand{}, err
	}
	a.brands.put(m.ID, b)
	return b, nil
}

// receiptText fills the shop's receipt note for a paid order. The result is plain text.
func receiptText(m Merchant, o Order) string {
	if m.ReceiptNote == "" {
		return ""
	}
	name := m.Name
	if m.BrandName != "" {
		name = m.BrandName
	}
	return strings.NewReplacer("{shop}", name, "{amount}", "₹"+rupees(o.Amount), "{order}", o.ID).Replace(m.ReceiptNote)
}

func (a *App) loadBrandDocs(ctx context.Context, d DocStore) error {
	docs, err := d.LoadDocs(ctx, docBrand)
	if err != nil {
		return err
	}
	for id, raw := range docs {
		var b Brand
		if err := json.Unmarshal(raw, &b); err != nil {
			return fmt.Errorf("a stored brand cannot be read: %w", err)
		}
		a.brands.put(id, b)
	}
	return nil
}

func (a *App) brandRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/brand", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		saved, _ := a.brands.get(m.ID)
		writeJSON(w, 200, map[string]any{"brand": saved, "shown": brandOf(m), "fonts": []string{"system", "rounded", "serif", "mono"}})
	})
	mux.HandleFunc("POST /gw/v1/brand", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in Brand
		if !readBody(w, r, &in) {
			return
		}
		b, err := a.SetBrand(m, in)
		if err != nil {
			gwErr(w, err)
			return
		}
		m, _ = a.merchant(m.ID)
		writeJSON(w, 200, map[string]any{"brand": b, "shown": brandOf(m)})
	})
}
