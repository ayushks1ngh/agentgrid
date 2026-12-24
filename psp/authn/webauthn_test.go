package authn

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"sort"
	"testing"
)

// A tiny CBOR writer and a software authenticator, so the tests speak WebAuthn byte for byte.

func cborHead(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n < 256:
		return []byte{major<<5 | 24, byte(n)}
	default:
		b := []byte{major<<5 | 25, 0, 0}
		binary.BigEndian.PutUint16(b[1:], uint16(n))
		return b
	}
}

func cborEnc(v any) []byte {
	switch x := v.(type) {
	case int:
		if x >= 0 {
			return cborHead(0, uint64(x))
		}
		return cborHead(1, uint64(-1-x))
	case []byte:
		return append(cborHead(2, uint64(len(x))), x...)
	case string:
		return append(cborHead(3, uint64(len(x))), x...)
	case map[any]any:
		keys := make([]any, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return string(cborEnc(keys[i])) < string(cborEnc(keys[j])) })
		out := cborHead(5, uint64(len(x)))
		for _, k := range keys {
			out = append(out, cborEnc(k)...)
			out = append(out, cborEnc(x[k])...)
		}
		return out
	}
	panic("cborEnc")
}

type softKey struct {
	priv  *ecdsa.PrivateKey
	id    []byte
	count uint32
	rpID  string
}

func newSoftKey(rpID string) *softKey {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := make([]byte, 16)
	rand.Read(id)
	return &softKey{priv: k, id: id, rpID: rpID}
}

func clientJSON(typ, challenge, origin string) []byte {
	b, _ := json.Marshal(map[string]string{"type": typ, "challenge": base64.RawURLEncoding.EncodeToString([]byte(challenge)), "origin": origin})
	return b
}

func (k *softKey) authData(flags byte, withCred bool) []byte {
	h := sha256.Sum256([]byte(k.rpID))
	out := append([]byte{}, h[:]...)
	out = append(out, flags)
	c := make([]byte, 4)
	binary.BigEndian.PutUint32(c, k.count)
	out = append(out, c...)
	if withCred {
		out = append(out, make([]byte, 16)...) // AAGUID
		l := make([]byte, 2)
		binary.BigEndian.PutUint16(l, uint16(len(k.id)))
		out = append(out, l...)
		out = append(out, k.id...)
		x, y := make([]byte, 32), make([]byte, 32)
		k.priv.X.FillBytes(x)
		k.priv.Y.FillBytes(y)
		out = append(out, cborEnc(map[any]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})...)
	}
	return out
}

func (k *softKey) create(challenge, origin string) (cd, att []byte) {
	cd = clientJSON("webauthn.create", challenge, origin)
	att = cborEnc(map[any]any{"fmt": "none", "attStmt": map[any]any{}, "authData": k.authData(flagUP|flagUV|flagAT, true)})
	return cd, att
}

func (k *softKey) get(challenge, origin string) (cd, ad, sig []byte) {
	k.count++
	cd = clientJSON("webauthn.get", challenge, origin)
	ad = k.authData(flagUP|flagUV, false)
	h := sha256.Sum256(cd)
	d := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, _ = ecdsa.SignASN1(rand.Reader, k.priv, d[:])
	return cd, ad, sig
}

const rp, origin = "shop.example", "https://shop.example"

func registered(t *testing.T, k *softKey) Passkey {
	t.Helper()
	cd, att := k.create("chal-1", origin)
	ad, err := verifyRegistration(rp, origin, "chal-1", cd, att)
	if err != nil {
		t.Fatal(err)
	}
	return Passkey{ID: base64.RawURLEncoding.EncodeToString(ad.credID), X: ad.x, Y: ad.y, SignCount: ad.signCount}
}

func TestARegistrationIsReadAndCheckedByteForByte(t *testing.T) {
	k := newSoftKey(rp)
	pk := registered(t, k)
	if pk.ID != base64.RawURLEncoding.EncodeToString(k.id) || len(pk.X) != 32 {
		t.Fatalf("key: %+v", pk)
	}
	cd, att := k.create("chal-1", origin)
	for name, c := range map[string]struct{ rp, origin, chal string }{
		"other challenge": {rp, origin, "chal-2"}, "other origin": {rp, "https://evil.example", "chal-1"}, "other rp": {"evil.example", origin, "chal-1"},
	} {
		if _, err := verifyRegistration(c.rp, c.origin, c.chal, cd, att); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := verifyRegistration(rp, origin, "chal-1", clientJSON("webauthn.get", "chal-1", origin), att); err == nil {
		t.Error("an assertion's client data was accepted for a registration")
	}
	noUP := cborEnc(map[any]any{"fmt": "none", "attStmt": map[any]any{}, "authData": k.authData(flagAT, true)})
	if _, err := verifyRegistration(rp, origin, "chal-1", cd, noUP); err == nil {
		t.Error("no user presence accepted")
	}
	for _, junk := range [][]byte{nil, {0xff}, {0xa1, 0x61}, cborEnc(map[any]any{"authData": []byte{1, 2, 3}})} {
		if _, err := verifyRegistration(rp, origin, "chal-1", cd, junk); err == nil {
			t.Errorf("junk %x accepted", junk)
		}
	}
}

func TestAnAssertionNeedsTheRightKeyChallengeAndARisingCounter(t *testing.T) {
	k := newSoftKey(rp)
	pk := registered(t, k)
	cd, ad, sig := k.get("c1", origin)
	n, err := verifyAssertion(rp, origin, "c1", pk, cd, ad, sig)
	if err != nil || n != 1 {
		t.Fatalf("good assertion: %v %d", err, n)
	}
	pk.SignCount = n
	if _, err := verifyAssertion(rp, origin, "c1", pk, cd, ad, sig); err == nil {
		t.Fatal("a replayed assertion (same counter) was accepted")
	}
	cd, ad, sig = k.get("c2", origin)
	if _, err := verifyAssertion(rp, origin, "c3", pk, cd, ad, sig); err == nil {
		t.Fatal("wrong challenge accepted")
	}
	if _, err := verifyAssertion(rp, "https://evil.example", "c2", pk, cd, ad, sig); err == nil {
		t.Fatal("wrong origin accepted")
	}
	other := newSoftKey(rp)
	ocd, oad, osig := other.get("c2", origin)
	if _, err := verifyAssertion(rp, origin, "c2", pk, ocd, oad, osig); err == nil {
		t.Fatal("another key's signature accepted")
	}
	bad := append([]byte{}, sig...)
	bad[len(bad)-1] ^= 1
	if _, err := verifyAssertion(rp, origin, "c2", pk, cd, ad, bad); err == nil {
		t.Fatal("a damaged signature accepted")
	}
	if _, err := verifyAssertion(rp, origin, "c2", pk, cd, ad, sig); err != nil {
		t.Fatalf("the good one after all that: %v", err)
	}
}

func TestAnAssertionMustBeForThisSiteWithTheUserPresent(t *testing.T) {
	k := newSoftKey(rp)
	pk := registered(t, k)
	sign := func(ad, cd []byte) []byte {
		h := sha256.Sum256(cd)
		d := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
		sig, _ := ecdsa.SignASN1(rand.Reader, k.priv, d[:])
		return sig
	}
	cd := clientJSON("webauthn.get", "c1", origin)
	k.count = 5
	noUP := k.authData(flagUV, false)
	if _, err := verifyAssertion(rp, origin, "c1", pk, cd, noUP, sign(noUP, cd)); err == nil {
		t.Fatal("an assertion without user presence was accepted")
	}
	other := &softKey{priv: k.priv, id: k.id, rpID: "evil.example", count: 6}
	ad := other.authData(flagUP, false)
	if _, err := verifyAssertion(rp, origin, "c1", pk, cd, ad, sign(ad, cd)); err == nil {
		t.Fatal("an assertion for another site was accepted")
	}
	if _, err := verifyAssertion(rp, origin, "c1", pk, clientJSON("webauthn.create", "c1", origin), ad, sign(ad, cd)); err == nil {
		t.Fatal("a registration's client data was accepted for a sign-in")
	}
}
