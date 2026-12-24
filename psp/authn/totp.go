package authn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 authenticator apps use HMAC-SHA1
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"time"
)

const totpPeriod = 30

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewTOTPSecret is 20 random bytes, the size authenticator apps expect.
func NewTOTPSecret() ([]byte, error) {
	s := make([]byte, 20)
	_, err := rand.Read(s)
	return s, err
}

// TOTPCode is the six-digit code for a 30-second step (RFC 4226 / 6238).
func TOTPCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	n := (binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff) % 1_000_000
	return fmt.Sprintf("%06d", n)
}

// TOTPStep is the step number of an instant.
func TOTPStep(t time.Time) int64 { return t.Unix() / totpPeriod }

// MatchTOTP accepts the code for the current step or one either side (clock
// drift), and only a step later than last, so a code seen once cannot be used
// again. It returns the step that matched.
func MatchTOTP(secret []byte, code string, now time.Time, last int64) (int64, bool) {
	if len(code) != 6 {
		return 0, false
	}
	cur := TOTPStep(now)
	matched := int64(-1)
	for _, s := range []int64{cur - 1, cur, cur + 1} { // every step is compared
		if subtle.ConstantTimeCompare([]byte(TOTPCode(secret, s)), []byte(code)) == 1 && s > last {
			matched = s
		}
	}
	return matched, matched >= 0
}

// OTPAuthURL is what an authenticator app reads from a QR code or accepts typed.
func OTPAuthURL(issuer, account string, secret []byte) string {
	q := url.Values{"secret": {b32.EncodeToString(secret)}, "issuer": {issuer}, "algorithm": {"SHA1"}, "digits": {"6"}, "period": {"30"}}
	return "otpauth://totp/" + url.PathEscape(issuer+":"+account) + "?" + q.Encode()
}

// SecretText is the secret as typed into an app, in groups of four.
func SecretText(secret []byte) string {
	s := b32.EncodeToString(secret)
	out := ""
	for i := 0; i < len(s); i += 4 {
		if i > 0 {
			out += " "
		}
		end := i + 4
		if end > len(s) {
			end = len(s)
		}
		out += s[i:end]
	}
	return out
}
