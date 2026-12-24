// Package upiqr builds and parses UPI payment links, the text a QR code
// carries: upi://pay?pa=bob@beta&pn=Bob&am=250.50&cu=INR&tn=lunch&tr=ORDER42.
// It uses only the standard library and touches no protocol message: a scanned
// link only prefills a payment the payer still approves with their PIN, so
// parsing is strict (a link is untrusted input from whoever printed the code).
package upiqr

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Link is one payment request.
type Link struct {
	PayeeVPA    string // pa, required
	PayeeName   string // pn, as the payee wrote it: not verified, never the identity
	AmountMinor int64  // am in minor units; 0 means the payer chooses (a static code)
	Note        string // tn
	Ref         string // tr, the payee's own reference (an order number)
}

// ErrInvalid is returned for a link that is malformed or not safe to act on.
var ErrInvalid = errors.New("invalid UPI link")

const (
	maxLink = 1024
	maxName = 99
	maxNote = 80
	maxRef  = 35
)

var (
	vpaRe = regexp.MustCompile(`^[A-Za-z0-9._-]{2,64}@[A-Za-z][A-Za-z0-9]{2,31}$`)
	refRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,35}$`)
)

// ValidVPA reports whether s looks like name@handle.
func ValidVPA(s string) bool { return vpaRe.MatchString(s) }

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Validate checks the fields Build would encode.
func (l Link) Validate() error {
	if !ValidVPA(l.PayeeVPA) {
		return bad("payee address must look like name@bank")
	}
	if l.AmountMinor < 0 || l.AmountMinor > 1_00_00_000_00 { // up to 1 crore
		return bad("amount out of range")
	}
	if err := text("name", l.PayeeName, maxName); err != nil {
		return err
	}
	if err := text("note", l.Note, maxNote); err != nil {
		return err
	}
	if l.Ref != "" && !refRe.MatchString(l.Ref) {
		return bad("reference must be 1 to %d letters, digits, dot, dash or underscore", maxRef)
	}
	return nil
}

func text(what, s string, max int) error {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return bad("%s is too long or not text", what)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return bad("%s has a control character", what)
		}
	}
	return nil
}

// Build returns the link for l, or an error if l is not valid.
func (l Link) Build() (string, error) {
	if err := l.Validate(); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("upi://pay?pa=" + esc(l.PayeeVPA))
	if l.PayeeName != "" {
		b.WriteString("&pn=" + esc(l.PayeeName))
	}
	if l.AmountMinor > 0 {
		b.WriteString("&am=" + FormatAmount(l.AmountMinor))
	}
	b.WriteString("&cu=INR")
	if l.Note != "" {
		b.WriteString("&tn=" + esc(l.Note))
	}
	if l.Ref != "" {
		b.WriteString("&tr=" + esc(l.Ref))
	}
	return b.String(), nil
}

// esc percent-encodes, writing a space as %20 as UPI apps expect.
func esc(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

// FormatAmount renders minor units as "250.50" without floating point.
func FormatAmount(minor int64) string {
	return fmt.Sprintf("%d.%02d", minor/100, minor%100)
}

// ParseAmount turns "250", "250.5" or "250.50" into minor units without
// floating point. Zero and negative amounts are refused.
func ParseAmount(s string) (int64, error) {
	whole, frac, _ := strings.Cut(strings.TrimSpace(s), ".")
	if whole == "" || len(whole) > 10 || len(frac) > 2 {
		return 0, bad("amount must look like 250 or 250.50")
	}
	var n int64
	for _, r := range whole + frac + strings.Repeat("0", 2-len(frac)) {
		if r < '0' || r > '9' {
			return 0, bad("amount must look like 250 or 250.50")
		}
		n = n*10 + int64(r-'0')
	}
	if n <= 0 {
		return 0, bad("amount must be more than zero")
	}
	return n, nil
}

// Parse reads a UPI payment link. It is strict: the scheme and host must be
// upi://pay, a parameter given twice is refused (two different `pa` values would
// let one app and another disagree on who is paid), the currency must be INR,
// and the payee address, amount and text fields are validated. Unknown
// parameters (mc, mode, orgid, sign, url and so on) are ignored, not carried.
func Parse(raw string) (Link, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxLink {
		return Link{}, bad("empty or too long")
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "upi") || !strings.EqualFold(u.Host, "pay") ||
		(u.Path != "" && u.Path != "/") || u.User != nil || u.Fragment != "" {
		return Link{}, bad("not a upi://pay link")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return Link{}, bad("bad query")
	}
	get := func(k string) (string, error) {
		v := q[k]
		if len(v) > 1 {
			return "", bad("%q is given more than once", k)
		}
		if len(v) == 0 {
			return "", nil
		}
		return v[0], nil
	}
	var l Link
	for _, k := range []string{"pa", "pn", "am", "cu", "tn", "tr"} {
		v, err := get(k)
		if err != nil {
			return Link{}, err
		}
		switch k {
		case "pa":
			l.PayeeVPA = v
		case "pn":
			l.PayeeName = v
		case "am":
			if v != "" {
				if l.AmountMinor, err = ParseAmount(v); err != nil {
					return Link{}, err
				}
			}
		case "cu":
			if v != "" && v != "INR" {
				return Link{}, bad("only INR is supported")
			}
		case "tn":
			l.Note = v
		case "tr":
			l.Ref = v
		}
	}
	if err := l.Validate(); err != nil {
		return Link{}, err
	}
	return l, nil
}
