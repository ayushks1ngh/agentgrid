package upiqr

import (
	"errors"
	"strings"
	"testing"
)

func TestBuildParseRoundTrip(t *testing.T) {
	for _, l := range []Link{
		{PayeeVPA: "bob@beta"},
		{PayeeVPA: "shop.1@beta", PayeeName: "Bob's Café & Sons", AmountMinor: 25050, Note: "lunch + tea", Ref: "ORDER-42"},
		{PayeeVPA: "a_b-c@alpha", AmountMinor: 1},
		{PayeeVPA: "bob@beta", PayeeName: "日本語", Note: "50% off?"},
	} {
		s, err := l.Build()
		if err != nil {
			t.Fatalf("%+v: %v", l, err)
		}
		got, err := Parse(s)
		if err != nil || got != l {
			t.Fatalf("%q -> %+v, %v (want %+v)", s, got, err, l)
		}
	}
}

func TestBuildShape(t *testing.T) {
	s, _ := Link{PayeeVPA: "bob@beta", PayeeName: "Bob S", AmountMinor: 5000, Note: "hi there"}.Build()
	if s != "upi://pay?pa=bob%40beta&pn=Bob%20S&am=50.00&cu=INR&tn=hi%20there" {
		t.Fatal(s)
	}
}

func TestParseRefuses(t *testing.T) {
	for name, s := range map[string]string{
		"empty":            "",
		"wrong scheme":     "https://pay?pa=bob@beta",
		"wrong host":       "upi://collect?pa=bob@beta",
		"no payee":         "upi://pay?am=10",
		"bad payee":        "upi://pay?pa=bob",
		"payee twice":      "upi://pay?pa=bob@beta&pa=eve@beta",
		"amount twice":     "upi://pay?pa=bob@beta&am=1&am=100",
		"zero amount":      "upi://pay?pa=bob@beta&am=0",
		"negative":         "upi://pay?pa=bob@beta&am=-5",
		"exponent":         "upi://pay?pa=bob@beta&am=1e3",
		"three decimals":   "upi://pay?pa=bob@beta&am=1.234",
		"comma":            "upi://pay?pa=bob@beta&am=1,000",
		"huge":             "upi://pay?pa=bob@beta&am=99999999999",
		"other currency":   "upi://pay?pa=bob@beta&cu=USD",
		"control char":     "upi://pay?pa=bob@beta&tn=a%0Ab",
		"long note":        "upi://pay?pa=bob@beta&tn=" + strings.Repeat("x", 81),
		"bad ref":          "upi://pay?pa=bob@beta&tr=a%20b",
		"userinfo":         "upi://evil@pay?pa=bob@beta",
		"fragment":         "upi://pay?pa=bob@beta#x",
		"too long":         "upi://pay?pa=bob@beta&tn=" + strings.Repeat("x", 2000),
		"bad escape":       "upi://pay?pa=bob@beta&tn=%zz",
		"payee with space": "upi://pay?pa=bob%20x@beta",
	} {
		if _, err := Parse(s); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: accepted or wrong error: %v", name, err)
		}
	}
}

func TestParseIgnoresUnknownAndCarriesNothing(t *testing.T) {
	l, err := Parse("upi://pay?pa=bob@beta&mc=5411&mode=02&orgid=000000&sign=abc&url=http://evil&am=10.5")
	if err != nil || l.AmountMinor != 1050 || l.PayeeVPA != "bob@beta" || l.Note != "" {
		t.Fatalf("%+v %v", l, err)
	}
	if _, err := Parse("UPI://PAY?pa=bob@beta"); err != nil {
		t.Fatal("scheme and host are case-insensitive:", err)
	}
	if _, err := Parse("  upi://pay?pa=bob@beta\n"); err != nil {
		t.Fatal("surrounding whitespace from a scanner is fine:", err)
	}
}

func TestAmountHasNoFloatError(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int64
	}{{"0.1", 10}, {"0.29", 29}, {"1.10", 110}, {"19.99", 1999}, {"1000000", 100000000}} {
		got, err := ParseAmount(c.in)
		if err != nil || got != c.want {
			t.Errorf("%s -> %d %v", c.in, got, err)
		}
	}
	if FormatAmount(5) != "0.05" || FormatAmount(1999) != "19.99" {
		t.Fatal("FormatAmount")
	}
}

func TestBuildRefusesInvalid(t *testing.T) {
	for _, l := range []Link{
		{}, {PayeeVPA: "x"}, {PayeeVPA: "bob@beta", AmountMinor: -1},
		{PayeeVPA: "bob@beta", Note: "a\tb"}, {PayeeVPA: "bob@beta", Ref: "a b"},
		{PayeeVPA: "bob@beta", PayeeName: strings.Repeat("n", 100)},
	} {
		if _, err := l.Build(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v built: %v", l, err)
		}
	}
}
