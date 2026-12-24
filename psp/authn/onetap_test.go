package authn

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"testing"
	"time"
)

// signInOneTap runs the passwordless sign-in (ADR-085) with k; uv says whether the device checked the person.
func (f *fixture) signInOneTap(k *softKey, uv bool) (string, string, error) {
	tok, opts, err := f.s.PasskeySignInBegin()
	if err != nil {
		return "", "", err
	}
	if opts["userVerification"] != "required" || len(opts["allowCredentials"].([]any)) != 0 {
		f.t.Fatalf("options: %+v", opts)
	}
	cd, ad, sig := k.get(challengeOf(f.t, opts), origin)
	if !uv {
		k.count++
		ad = k.authData(flagUP, false)
		h := sha256.Sum256(cd)
		d := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
		sig, _ = ecdsa.SignASN1(rand.Reader, k.priv, d[:])
	}
	email, _, s, err := f.s.PasskeySignInFinish(tok, base64.RawURLEncoding.EncodeToString(k.id), cd, ad, sig)
	return email, s, err
}

func TestAPasskeyAloneSignsInWhenTheDeviceChecksThePerson(t *testing.T) {
	f := passkeyFixture(t)
	f.register("a@x.io")
	k := newSoftKey(rp)
	if err := f.addPasskey("a@x.io", k); err != nil {
		t.Fatal(err)
	}
	email, tok, err := f.signInOneTap(k, true)
	if err != nil || email != "a@x.io" {
		t.Fatalf("one tap: %q %v", email, err)
	}
	if sess, ok := f.s.Session(tok); !ok || sess.Email != "a@x.io" {
		t.Fatal("no session after a one-tap sign-in")
	}
	if _, _, err := f.signInOneTap(k, false); err == nil {
		t.Fatal("a touch without a fingerprint, face or PIN signed in on its own")
	}
	if _, _, err := f.signInOneTap(newSoftKey(rp), true); err == nil {
		t.Fatal("a passkey no account holds signed in")
	}
}

func TestAOneTapAttemptIsAnsweredOnce(t *testing.T) {
	f := passkeyFixture(t)
	f.register("a@x.io")
	k := newSoftKey(rp)
	if err := f.addPasskey("a@x.io", k); err != nil {
		t.Fatal(err)
	}
	tok, opts, _ := f.s.PasskeySignInBegin()
	cd, ad, sig := k.get(challengeOf(t, opts), origin)
	id := base64.RawURLEncoding.EncodeToString(k.id)
	if _, _, _, err := f.s.PasskeySignInFinish(tok, id, cd, ad, sig); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := f.s.PasskeySignInFinish(tok, id, cd, ad, sig); err == nil {
		t.Fatal("the same answer signed in twice")
	}
	tok, opts, _ = f.s.PasskeySignInBegin()
	cd, ad, sig = k.get(challengeOf(t, opts), origin)
	f.now = f.now.Add(6 * time.Minute)
	if _, _, _, err := f.s.PasskeySignInFinish(tok, id, cd, ad, sig); err == nil {
		t.Fatal("an attempt older than five minutes signed in")
	}
}

func TestAKeptSessionOutlastsAnOrdinaryOne(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	ordinary := f.signIn("a@x.io")
	kept := f.signIn("a@x.io")
	if err := f.s.Keep(kept); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(3 * time.Hour) // past the 2h idle limit
	if _, ok := f.s.Session(ordinary); ok {
		t.Fatal("an ordinary session lived past its idle limit")
	}
	if _, ok := f.s.Session(kept); !ok {
		t.Fatal("a kept session ended after 3 idle hours")
	}
	for i := 0; i < 3; i++ { // used every 10 days: still in, until the 30-day limit
		f.now = f.now.Add(10 * 24 * time.Hour)
		_, ok := f.s.Session(kept)
		if want := i < 2; ok != want {
			t.Fatalf("after %d days: signed in %v, want %v", 10*(i+1), ok, want)
		}
	}
	idle := f.signIn("a@x.io")
	_ = f.s.Keep(idle)
	f.now = f.now.Add(15 * 24 * time.Hour)
	if _, ok := f.s.Session(idle); ok {
		t.Fatal("a kept session lived past 14 idle days")
	}
}

func TestAPasskeyCanBeAddedWithoutACodeOnlyRightAfterSigningIn(t *testing.T) {
	f := passkeyFixture(t)
	f.register("a@x.io")
	tok := f.signIn("a@x.io")
	if sess, _ := f.s.Session(tok); !sess.Fresh {
		t.Fatal("a session just opened is not fresh")
	}
	k := newSoftKey(rp)
	opts, _ := f.s.PasskeyRegisterBegin("a@x.io")
	cd, att := k.create(challengeOf(t, opts), origin)
	if err := f.s.PasskeyRegisterFinishFresh("a@x.io", "Laptop", cd, att); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(11 * time.Minute)
	if sess, ok := f.s.Session(tok); !ok || sess.Fresh {
		t.Fatalf("after 11 minutes: ok=%v fresh=%v", ok, sess.Fresh)
	}
}

// signIn signs in with the password and a code and returns the session token.
func (f *fixture) signIn(email string) string {
	f.t.Helper()
	ch, err := f.s.Login(email, "a long enough password")
	if err != nil {
		f.t.Fatal(err)
	}
	_, tok, err := f.s.Verify(ch, f.code(email))
	if err != nil {
		f.t.Fatal(err)
	}
	f.now = f.now.Add(31 * time.Second)
	return tok
}
