package app

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Order cancel, order metadata and shop branding (ADR-038).

const (
	metaMaxKeys  = 10
	metaMaxKey   = 40
	metaMaxValue = 200
)

// ValidateMetadata checks a shop's order labels: at most 10 keys, each 1 to 40 characters, values up to 200.
// (A value that is not a string never gets here: the request fails to decode.)
func ValidateMetadata(m map[string]string) error {
	if len(m) > metaMaxKeys {
		return fmt.Errorf("%w: metadata may have at most %d keys", ErrInvalid, metaMaxKeys)
	}
	for k, v := range m {
		if n := utf8.RuneCountInString(k); n < 1 || n > metaMaxKey {
			return fmt.Errorf("%w: a metadata key must be 1 to %d characters", ErrInvalid, metaMaxKey)
		}
		if utf8.RuneCountInString(v) > metaMaxValue {
			return fmt.Errorf("%w: a metadata value may be at most %d characters", ErrInvalid, metaMaxValue)
		}
	}
	return nil
}

func copyMeta(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// metaView is what the API returns: always an object, empty when the shop sent none.
func metaView(m map[string]string) map[string]string {
	if len(m) == 0 {
		return map[string]string{}
	}
	return copyMeta(m)
}

// CancelOrder makes a CREATED order CANCELLED, which is final. It is allowed only while no payment has
// been started: an order with any attempt (even one in doubt, which is PROCESSING) is refused, because
// the customer's money may be moving. Cancelling a cancelled order returns it unchanged. The check and
// the change happen under gmu, the lock CheckoutPay holds when it records an attempt, so a payment
// racing a cancel either gets in first (and the cancel is refused) or finds the order cancelled.
func (a *App) CancelOrder(m Merchant, id string) (Order, error) {
	a.gmu.Lock()
	o, ok := a.orders[id]
	a.gmu.Unlock()
	if !ok || !owns(m, o) {
		return Order{}, ErrNotFound
	}
	a.syncOrder(o) // expiry and payment outcomes first
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if o.Status == "CANCELLED" {
		return *o, nil
	}
	if o.Status != "CREATED" || len(o.Attempts) > 0 {
		return *o, ErrNotCancellable
	}
	prevHooks := len(o.hooks)
	o.Status, o.Message, o.lastHook = "CANCELLED", orderMessage("CANCELLED"), "CANCELLED"
	a.queueHook(o, "order.cancelled", "")
	// The cancel must be remembered or an order the shop was told is cancelled could be paid after a restart.
	if err := a.save(o); err != nil {
		o.Status, o.Message, o.lastHook = "CREATED", orderMessage("CREATED"), ""
		o.hooks = o.hooks[:prevHooks]
		return *o, fmt.Errorf("could not save the cancellation: %w", err)
	}
	return *o, nil
}

// brand is what the checkout page may show about a shop.
type brand struct {
	Name       string `json:"name,omitempty"`
	Color      string `json:"color,omitempty"`
	LogoURL    string `json:"logoUrl,omitempty"`
	Color2     string `json:"color2,omitempty"`
	Radius     *int   `json:"radius,omitempty"`
	Font       string `json:"font,omitempty"`
	Appearance string `json:"appearance,omitempty"`
	Support    string `json:"support,omitempty"`
}

func validHexColor(s string) bool {
	if len(s) != 4 && len(s) != 7 || s[0] != '#' {
		return false
	}
	for _, c := range []byte(s[1:]) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// ValidateBranding checks a shop's branding fields: brandName up to 60 printable characters, brandColor
// #rgb or #rrggbb, logoUrl an https address of at most 300 characters (a data: image is not allowed).
func ValidateBranding(m Merchant) error {
	who := "shop " + m.ID
	if n := utf8.RuneCountInString(m.BrandName); n > 60 {
		return fmt.Errorf("%s: brandName must be at most 60 characters", who)
	}
	for _, r := range m.BrandName {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s: brandName must not contain control characters", who)
		}
	}
	if m.BrandColor != "" && !validHexColor(m.BrandColor) {
		return fmt.Errorf("%s: brandColor must look like #rgb or #rrggbb", who)
	}
	if l := m.LogoURL; l != "" {
		if len(l) > 300 {
			return fmt.Errorf("%s: logoUrl must be at most 300 characters", who)
		}
		u, err := url.Parse(l)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Hostname() == "" {
			return fmt.Errorf("%s: logoUrl must be an https address (a data: image is not allowed)", who)
		}
		if strings.ContainsAny(l, "\"'<>\\`{}|^ \t\r\n") {
			return fmt.Errorf("%s: logoUrl contains a character that is not allowed", who)
		}
	}
	if err := ValidateBrand(Brand{Color2: m.BrandColor2, Radius: m.BrandRadius, Font: m.BrandFont, Appearance: m.BrandAppearance, ReceiptNote: m.ReceiptNote, Support: m.Support}); err != nil {
		return fmt.Errorf("%s: %s", who, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	return nil
}

// ValidateMerchants is run at start: a shop with bad branding stops the PSP with a clear message.
func ValidateMerchants(ms []Merchant) error {
	var errs []error
	for _, m := range ms {
		if err := ValidateBranding(m); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// brandOf is the brand to show, or nil when the shop has none. It is checked again here, so a shop
// configured without ValidateMerchants (a test, another caller) still never hands the page a raw string.
func brandOf(m Merchant) *brand {
	if m.BrandName == "" && m.BrandColor == "" && m.LogoURL == "" && m.BrandColor2 == "" && m.BrandRadius == nil && m.BrandFont == "" && m.BrandAppearance == "" && m.Support == "" {
		return nil
	}
	if ValidateBranding(m) != nil {
		return nil
	}
	return &brand{Name: m.BrandName, Color: m.BrandColor, LogoURL: m.LogoURL, Color2: m.BrandColor2, Radius: m.BrandRadius, Font: m.BrandFont, Appearance: m.BrandAppearance, Support: m.Support}
}
