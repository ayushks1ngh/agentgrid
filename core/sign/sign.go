// Package sign signs and verifies the messages participants send each other
// (ADR-023): Ed25519 over the exact bytes on the wire, with the sender known
// from a key ring and limited to the procedures its entry allows.
package sign

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderKey  = "X-Openupi-Key"
	HeaderTime = "X-Openupi-Time"
	HeaderSig  = "X-Openupi-Sig"

	// PathPrefix marks the calls that are signed. Health checks and the
	// console are outside it.
	PathPrefix = "/openupi."

	// MaxBody bounds what is buffered to hash.
	MaxBody = 4 << 20

	// DefaultWindow is how far a message time may differ from the receiver's clock.
	DefaultWindow = 5 * time.Minute
)

// Why a message was refused. The caller is told only "unauthenticated" or
// "forbidden"; the reason is for logs.
type Reason string

const (
	Missing    Reason = "missing"
	Malformed  Reason = "malformed"
	UnknownKey Reason = "unknown_key"
	KeyExpired Reason = "key_not_valid_now"
	KeyRevoked Reason = "key_revoked"
	Stale      Reason = "stale"
	BadSig     Reason = "bad_signature"
	Forbidden  Reason = "forbidden"
	WrongPeer  Reason = "wrong_peer"
	Unsigned   Reason = "unsigned_response"
)

// Error is a refused message.
type Error struct {
	Reason Reason
	Detail string
}

func (e *Error) Error() string {
	if e.Detail == "" {
		return "sign: " + string(e.Reason)
	}
	return "sign: " + string(e.Reason) + ": " + e.Detail
}

// Reasoner returns the Reason of a sign error, or "" for any other error.
func ReasonOf(err error) Reason {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

// Signer holds one participant's private key.
type Signer struct {
	KeyID string
	Key   ed25519.PrivateKey
}

// NewSigner checks the key.
func NewSigner(keyID string, key ed25519.PrivateKey) (*Signer, error) {
	if keyID == "" || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("sign: a signer needs a key id and an Ed25519 private key")
	}
	return &Signer{KeyID: keyID, Key: key}, nil
}

func bodyHash(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func requestInput(method, path, keyID string, ts int64, body []byte) []byte {
	return []byte(strings.Join([]string{"openupi-v1", "REQ", method, path, keyID, strconv.FormatInt(ts, 10), bodyHash(body)}, "\n"))
}

func responseInput(status int, keyID string, ts int64, requestSig string, body []byte) []byte {
	return []byte(strings.Join([]string{"openupi-v1", "RESP", strconv.Itoa(status), keyID, strconv.FormatInt(ts, 10), requestSig, bodyHash(body)}, "\n"))
}

func (s *Signer) sign(in []byte) string {
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.Key, in))
}

// SignRequest sets the three headers on h for a request with this method, path and body.
func (s *Signer) SignRequest(h http.Header, method, path string, body []byte, now time.Time) {
	ts := now.Unix()
	h.Set(HeaderKey, s.KeyID)
	h.Set(HeaderTime, strconv.FormatInt(ts, 10))
	h.Set(HeaderSig, s.sign(requestInput(method, path, s.KeyID, ts, body)))
}

// SignResponse sets the headers on h for a response to the request signed with requestSig.
func (s *Signer) SignResponse(h http.Header, status int, requestSig string, body []byte, now time.Time) {
	ts := now.Unix()
	h.Set(HeaderKey, s.KeyID)
	h.Set(HeaderTime, strconv.FormatInt(ts, 10))
	h.Set(HeaderSig, s.sign(responseInput(status, s.KeyID, ts, requestSig, body)))
}

// Sender is who a verified message came from.
type Sender struct {
	Participant string
	Role        string
	KeyID       string
}

type ctxKey struct{}

// WithSender returns ctx carrying the verified sender.
func WithSender(ctx context.Context, s Sender) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

// SenderFrom returns the verified sender of the request being handled, if it was signed.
func SenderFrom(ctx context.Context) (Sender, bool) {
	s, ok := ctx.Value(ctxKey{}).(Sender)
	return s, ok
}

// verifier is the shared part of both directions.
type verifier struct {
	ring   KeyRing
	window time.Duration
	now    func() time.Time
}

func (v verifier) clock() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

func (v verifier) win() time.Duration {
	if v.window > 0 {
		return v.window
	}
	return DefaultWindow
}

// check reads the headers, finds the key and checks validity and freshness,
// then verifies sig over in(keyID, ts).
func (v verifier) check(h http.Header, in func(keyID string, ts int64) []byte) (Entry, string, error) {
	keyID, tsS, sig := h.Get(HeaderKey), h.Get(HeaderTime), h.Get(HeaderSig)
	if keyID == "" || tsS == "" || sig == "" {
		return Entry{}, "", &Error{Reason: Missing}
	}
	ts, err := strconv.ParseInt(tsS, 10, 64)
	if err != nil {
		return Entry{}, "", &Error{Reason: Malformed, Detail: "time"}
	}
	raw, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return Entry{}, "", &Error{Reason: Malformed, Detail: "signature"}
	}
	e, ok := v.ring.Lookup(keyID)
	if !ok {
		return Entry{}, "", &Error{Reason: UnknownKey}
	}
	now := v.clock()
	if e.Revoked {
		return Entry{}, "", &Error{Reason: KeyRevoked}
	}
	if (!e.NotBefore.IsZero() && now.Before(e.NotBefore)) || (!e.NotAfter.IsZero() && now.After(e.NotAfter)) {
		return Entry{}, "", &Error{Reason: KeyExpired}
	}
	if d := now.Sub(time.Unix(ts, 0)); d > v.win() || d < -v.win() {
		return Entry{}, "", &Error{Reason: Stale, Detail: fmt.Sprintf("%s apart", d.Round(time.Second))}
	}
	if !ed25519.Verify(e.Key, in(keyID, ts), raw) {
		return Entry{}, "", &Error{Reason: BadSig}
	}
	return e, sig, nil
}
