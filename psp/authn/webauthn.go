package authn

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
)

// Passkeys (WebAuthn) as a second factor, verified with the standard library
// only: a small CBOR reader for the attestation object, ES256 (P-256) keys,
// attestation "none". What is checked is what the specification asks a
// relying party to check: the challenge, the origin, the RP id hash, the
// user-present flag, the signature, and a signature counter that must not go
// backwards (a cloned authenticator).

var errWebAuthn = errors.New("authn: the passkey answer did not check out")

// Passkey is one registered authenticator.
type Passkey struct {
	ID        string `json:"id"` // credential id, base64url
	X         []byte `json:"x"`  // P-256 public key
	Y         []byte `json:"y"`
	SignCount uint32 `json:"signCount"`
	Name      string `json:"name"`
	Added     int64  `json:"added"` // unix seconds
}

type clientData struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	Origin    string `json:"origin"`
}

func b64(s string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// checkClientData checks what the browser says it signed.
func checkClientData(raw []byte, wantType, challenge, origin string) error {
	var c clientData
	if err := json.Unmarshal(raw, &c); err != nil {
		return errWebAuthn
	}
	got, err := b64(c.Challenge)
	if err != nil || c.Type != wantType || c.Origin != origin ||
		subtle.ConstantTimeCompare(got, []byte(challenge)) != 1 {
		return errWebAuthn
	}
	return nil
}

const (
	flagUP = 0x01 // user present
	flagUV = 0x04 // user verified
	flagAT = 0x40 // attested credential data included
)

// authData is the authenticator's signed header.
type authData struct {
	rpIDHash  []byte
	flags     byte
	signCount uint32
	credID    []byte
	x, y      []byte
}

func parseAuthData(b []byte, wantCred bool) (authData, error) {
	if len(b) < 37 {
		return authData{}, errWebAuthn
	}
	ad := authData{rpIDHash: b[:32], flags: b[32], signCount: binary.BigEndian.Uint32(b[33:37])}
	if !wantCred {
		return ad, nil
	}
	if ad.flags&flagAT == 0 || len(b) < 37+16+2 {
		return authData{}, errWebAuthn
	}
	rest := b[37+16:] // skip the AAGUID
	n := int(binary.BigEndian.Uint16(rest[:2]))
	rest = rest[2:]
	if n == 0 || n > 1023 || len(rest) < n {
		return authData{}, errWebAuthn
	}
	ad.credID, rest = rest[:n], rest[n:]
	key, _, err := cborDecode(rest, 0)
	if err != nil {
		return authData{}, errWebAuthn
	}
	m, ok := key.(map[any]any)
	if !ok {
		return authData{}, errWebAuthn
	}
	// COSE: kty 2 (EC2), alg -7 (ES256), crv 1 (P-256), x -2, y -3.
	if !intIs(m[int64(1)], 2) || !intIs(m[int64(3)], -7) || !intIs(m[int64(-1)], 1) {
		return authData{}, fmt.Errorf("%w: only ES256 passkeys are accepted", errWebAuthn)
	}
	x, ok1 := m[int64(-2)].([]byte)
	y, ok2 := m[int64(-3)].([]byte)
	if !ok1 || !ok2 || len(x) != 32 || len(y) != 32 || !elliptic.P256().IsOnCurve(new(big.Int).SetBytes(x), new(big.Int).SetBytes(y)) {
		return authData{}, errWebAuthn
	}
	ad.x, ad.y = x, y
	return ad, nil
}

func intIs(v any, want int64) bool { n, ok := v.(int64); return ok && n == want }

// verifyRegistration checks a navigator.credentials.create() answer and returns the new key.
func verifyRegistration(rpID, origin, challenge string, clientDataJSON, attestationObject []byte) (authData, error) {
	if err := checkClientData(clientDataJSON, "webauthn.create", challenge, origin); err != nil {
		return authData{}, err
	}
	obj, _, err := cborDecode(attestationObject, 0)
	if err != nil {
		return authData{}, errWebAuthn
	}
	m, ok := obj.(map[any]any)
	if !ok {
		return authData{}, errWebAuthn
	}
	raw, ok := m["authData"].([]byte)
	if !ok {
		return authData{}, errWebAuthn
	}
	ad, err := parseAuthData(raw, true)
	if err != nil {
		return authData{}, err
	}
	want := sha256.Sum256([]byte(rpID))
	if !bytes.Equal(ad.rpIDHash, want[:]) || ad.flags&flagUP == 0 {
		return authData{}, errWebAuthn
	}
	return ad, nil
}

// verifyAssertion checks a navigator.credentials.get() answer against a stored key
// and returns the authenticator's new signature count.
func verifyAssertion(rpID, origin, challenge string, pk Passkey, clientDataJSON, authenticatorData, signature []byte) (uint32, error) {
	if err := checkClientData(clientDataJSON, "webauthn.get", challenge, origin); err != nil {
		return 0, err
	}
	ad, err := parseAuthData(authenticatorData, false)
	if err != nil {
		return 0, err
	}
	want := sha256.Sum256([]byte(rpID))
	if !bytes.Equal(ad.rpIDHash, want[:]) || ad.flags&flagUP == 0 {
		return 0, errWebAuthn
	}
	cd := sha256.Sum256(clientDataJSON)
	digest := sha256.Sum256(append(append([]byte{}, authenticatorData...), cd[:]...))
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(pk.X), Y: new(big.Int).SetBytes(pk.Y)}
	if !ecdsa.VerifyASN1(pub, digest[:], signature) {
		return 0, errWebAuthn
	}
	if (ad.signCount != 0 || pk.SignCount != 0) && ad.signCount <= pk.SignCount {
		return 0, fmt.Errorf("%w: the counter went backwards (a copied passkey?)", errWebAuthn)
	}
	return ad.signCount, nil
}

// cborDecode reads one CBOR item: enough of RFC 8949 for WebAuthn (integers,
// byte and text strings, arrays, maps, true/false/null), with definite lengths only.
func cborDecode(b []byte, depth int) (any, []byte, error) {
	if depth > 8 || len(b) == 0 {
		return nil, nil, errWebAuthn
	}
	major, info := b[0]>>5, b[0]&0x1f
	b = b[1:]
	var n uint64
	switch {
	case info < 24:
		n = uint64(info)
	case info == 24 && len(b) >= 1:
		n, b = uint64(b[0]), b[1:]
	case info == 25 && len(b) >= 2:
		n, b = uint64(binary.BigEndian.Uint16(b)), b[2:]
	case info == 26 && len(b) >= 4:
		n, b = uint64(binary.BigEndian.Uint32(b)), b[4:]
	case info == 27 && len(b) >= 8:
		n, b = binary.BigEndian.Uint64(b), b[8:]
	default:
		return nil, nil, errWebAuthn // indefinite lengths and reserved values are not needed
	}
	switch major {
	case 0:
		if n > 1<<62 {
			return nil, nil, errWebAuthn
		}
		return int64(n), b, nil
	case 1:
		if n > 1<<62 {
			return nil, nil, errWebAuthn
		}
		return -1 - int64(n), b, nil
	case 2, 3:
		if n > uint64(len(b)) {
			return nil, nil, errWebAuthn
		}
		v := append([]byte(nil), b[:n]...)
		if major == 3 {
			return string(v), b[n:], nil
		}
		return v, b[n:], nil
	case 4:
		if n > 64 {
			return nil, nil, errWebAuthn
		}
		arr := make([]any, 0, n)
		for i := uint64(0); i < n; i++ {
			v, rest, err := cborDecode(b, depth+1)
			if err != nil {
				return nil, nil, err
			}
			arr, b = append(arr, v), rest
		}
		return arr, b, nil
	case 5:
		if n > 64 {
			return nil, nil, errWebAuthn
		}
		m := make(map[any]any, n)
		for i := uint64(0); i < n; i++ {
			k, rest, err := cborDecode(b, depth+1)
			if err != nil {
				return nil, nil, err
			}
			switch k.(type) {
			case int64, string:
			default:
				return nil, nil, errWebAuthn
			}
			v, rest2, err := cborDecode(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			m[k], b = v, rest2
		}
		return m, b, nil
	case 7:
		switch info {
		case 20:
			return false, b, nil
		case 21:
			return true, b, nil
		case 22:
			return nil, b, nil
		}
	}
	return nil, nil, errWebAuthn
}

// VerifyPasskeyRegistration checks a navigator.credentials.create() answer for
// another part of the PSP (the payer app's device binding, ADR-058) and returns
// the new key.
func VerifyPasskeyRegistration(rpID, origin, challenge string, clientDataJSON, attestationObject []byte) (Passkey, error) {
	ad, err := verifyRegistration(rpID, origin, challenge, clientDataJSON, attestationObject)
	if err != nil {
		return Passkey{}, err
	}
	return Passkey{ID: base64.RawURLEncoding.EncodeToString(ad.credID), X: ad.x, Y: ad.y, SignCount: ad.signCount}, nil
}

// VerifyPasskeyAssertion checks a navigator.credentials.get() answer and, when
// requireUV is set, that the device checked the person (fingerprint, face or
// device PIN), not only that someone touched it. It returns the new counter.
func VerifyPasskeyAssertion(rpID, origin, challenge string, pk Passkey, clientDataJSON, authenticatorData, signature []byte, requireUV bool) (uint32, error) {
	if requireUV && (len(authenticatorData) < 33 || authenticatorData[32]&flagUV == 0) {
		return 0, fmt.Errorf("%w: the device did not check who is holding it", errWebAuthn)
	}
	return verifyAssertion(rpID, origin, challenge, pk, clientDataJSON, authenticatorData, signature)
}
