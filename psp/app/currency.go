package app

import (
	"fmt"
	"strings"
)

// Currencies (ADR-068). An amount is a count of the currency's minor unit (paise, cents,
// yen), and the currency says how many digits that unit has (ISO 4217). Nothing outside
// a payment rail may assume the currency is INR: an order says which it is.

// minorDigits is the ISO 4217 exponent of the currencies this gateway knows. Knowing a
// currency is not being able to take it: a rail has to (see railFor).
var minorDigits = map[string]int{
	"INR": 2, "USD": 2, "EUR": 2, "GBP": 2, "BRL": 2, "AED": 2, "SGD": 2, "AUD": 2, "CAD": 2,
	"NPR": 2, "LKR": 2, "BDT": 2, "MYR": 2, "IDR": 2, "PHP": 2, "THB": 2, "ZAR": 2, "KES": 2,
	"JPY": 0, "KRW": 0, "VND": 0,
	"BHD": 3, "KWD": 3, "OMR": 3,
}

// currencyOf is an order's currency; orders saved before currencies existed are INR.
func currencyOf(c string) string {
	if c == "" {
		return "INR"
	}
	return c
}

// normCurrency checks a currency code from a request. Empty means INR.
func normCurrency(c string) (string, error) {
	c = strings.ToUpper(strings.TrimSpace(c))
	if c == "" {
		return "INR", nil
	}
	if _, ok := minorDigits[c]; !ok {
		return "", fmt.Errorf("%w: currency %q is not one this gateway knows (ISO 4217, like INR or EUR)", ErrInvalid, c)
	}
	return c, nil
}

// ParseMoney reads "250" or "250.50" as minor units of currency, refusing more decimals
// than the currency has.
func ParseMoney(currency, s string) (int64, error) {
	d, ok := minorDigits[currency]
	if !ok {
		return 0, fmt.Errorf("%w: unknown currency %q", ErrInvalid, currency)
	}
	s = strings.TrimSpace(s)
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" && frac == "" || len(frac) > d || strings.ContainsAny(s, "+-eE ") || (d == 0 && strings.Contains(s, ".")) {
		if d == 0 {
			return 0, fmt.Errorf("%w: a %s amount has no decimals, like 250", ErrInvalid, currency)
		}
		return 0, fmt.Errorf("%w: a %s amount looks like 250 or 250.%s", ErrInvalid, currency, strings.Repeat("5", d))
	}
	var n int64
	for _, r := range whole + frac + strings.Repeat("0", d-len(frac)) {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("%w: amount must be digits", ErrInvalid)
		}
		if n > (1<<62)/10 {
			return 0, fmt.Errorf("%w: amount is too large", ErrInvalid)
		}
		n = n*10 + int64(r-'0')
	}
	if n <= 0 {
		return 0, fmt.Errorf("%w: amount must be more than zero", ErrInvalid)
	}
	return n, nil
}

// FormatMoney writes minor units as text with the currency's decimals: 49900 INR is "499.00",
// 500 JPY is "500", 1250 BHD is "1.250".
func FormatMoney(currency string, minor int64) string {
	d := minorDigits[currencyOf(currency)]
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	if d == 0 {
		return fmt.Sprintf("%s%d", sign, minor)
	}
	p := int64(1)
	for i := 0; i < d; i++ {
		p *= 10
	}
	return fmt.Sprintf("%s%d.%0*d", sign, minor/p, d, minor%p)
}
