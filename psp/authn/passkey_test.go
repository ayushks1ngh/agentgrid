package authn

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func passkeyFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.s.cfg.RPID, f.s.cfg.Origin = rp, origin
	return f
}

func challengeOf(t *testing.T, opts map[string]any) string {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(opts["challenge"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// addPasskey registers k on the account with a fresh code.
func (f *fixture) addPasskey(email string, k *softKey) error {
	opts, err := f.s.PasskeyRegisterBegin(email)
	if err != nil {
		return err
	}
	cd, att := k.create(challengeOf(f.t, opts), origin)
	err = f.s.PasskeyRegisterFinish(email, f.code(email), "Laptop", cd, att)
	f.now = f.now.Add(31 * time.Second)
	return err
}

func (f *fixture) passkeySignIn(email string, k *softKey) (string, error) {
	ch, err := f.s.Login(email, "a long enough password")
	if err != nil {
		f.t.Fatal(err)
	}
	opts, err := f.s.PasskeyBegin(ch)
	if err != nil {
		return "", err
	}
	cd, ad, sig := k.get(challengeOf(f.t, opts), origin)
	_, tok, err := f.s.PasskeyFinish(ch, base64.RawURLEncoding.EncodeToString(k.id), cd, ad, sig)
	return tok, err
}

func TestAPasskeyAnswersTheSecondStep(t *testing.T) {
	f := passkeyFixture(t)
	f.register("a@x.io")
	k := newSoftKey(rp)
	if err := f.addPasskey("a@x.io", k); err != nil {
		t.Fatal(err)
	}
	if v := f.s.Passkeys("a@x.io"); len(v) != 1 || v[0].Name != "Laptop" {
		t.Fatalf("list: %+v", v)
	}
	tok, err := f.passkeySignIn("a@x.io", k)
	if err != nil {
		t.Fatal(err)
	}
	if sess, ok := f.s.Session(tok); !ok || sess.Email != "a@x.io" {
		t.Fatal("no session after a passkey")
	}
}

func TestAddingAPasskeyNeedsAFreshCodeAndItsOwnChallenge(t *testing.T) {
	f := passkeyFixture(t)
	f.register("a@x.io")
	k := newSoftKey(rp)
	opts, _ := f.s.PasskeyRegisterBegin("a@x.io")
	cd, att := k.create(challengeOf(t, opts), origin)
	if err := f.s.PasskeyRegisterFinish("a@x.io", "000000", "x", cd, att); err == nil {
		t.Fatal("added without the right code")
	}
	if err := f.s.PasskeyRegisterFinish("a@x.io", f.code("a@x.io"), "x", cd, att); !errors.Is(err, ErrExpired) {
		t.Fatalf("a registration challenge was used twice: %v", err)
	}
	opts, _ = f.s.PasskeyRegisterBegin("a@x.io")
	cd, att = k.create("not-the-challenge", origin)
	if err := f.s.PasskeyRegisterFinish("a@x.io", f.code("a@x.io"), "x", cd, att); err == nil {
		t.Fatal("an answer to another challenge was saved")
	}
	_ = opts
	if len(f.s.Passkeys("a@x.io")) != 0 {
		t.Fatal("a refused passkey was saved")
	}
	f.now = f.now.Add(31 * time.Second)
	if err := f.addPasskey("a@x.io", k); err != nil {
		t.Fatal(err)
	}
	if err := f.addPasskey("a@x.io", k); err == nil {
		t.Fatal("the same passkey was registered twice")
	}
}

func TestAPasskeySignInIsCheckedLikeACode(t *testing.T) {
	f := passkeyFixture(t)
	f.register("a@x.io")
	k := newSoftKey(rp)
	f.addPasskey("a@x.io", k)
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	if _, _, err := f.s.PasskeyFinish(ch, base64.RawURLEncoding.EncodeToString(k.id), nil, nil, nil); !errors.Is(err, ErrExpired) {
		t.Fatalf("an answer without a passkey challenge: %v", err)
	}
	opts, _ := f.s.PasskeyBegin(ch)
	other := newSoftKey(rp)
	cd, ad, sig := other.get(challengeOf(t, opts), origin)
	if _, _, err := f.s.PasskeyFinish(ch, base64.RawURLEncoding.EncodeToString(k.id), cd, ad, sig); err == nil {
		t.Fatal("another key's answer was accepted")
	}
	if _, _, err := f.s.PasskeyFinish(ch, "unknown-id", cd, ad, sig); err == nil {
		t.Fatal("an unknown passkey was accepted")
	}
	if a, _, _ := f.st.Get("a@x.io"); a.Failures != 2 {
		t.Fatalf("wrong passkey answers are not counted: %d", a.Failures)
	}
	if _, err := f.s.PasskeyBegin("forged"); !errors.Is(err, ErrExpired) {
		t.Fatalf("passkey options without a password step: %v", err)
	}
}

func TestACopiedPasskeyIsCaughtByItsCounter(t *testing.T) {
	f := passkeyFixture(t)
	f.register("a@x.io")
	k := newSoftKey(rp)
	f.addPasskey("a@x.io", k)
	if _, err := f.passkeySignIn("a@x.io", k); err != nil {
		t.Fatal(err)
	}
	k.count = 0 // a copy that has not seen the original's use
	if _, err := f.passkeySignIn("a@x.io", k); err == nil {
		t.Fatal("a counter that went backwards was accepted")
	}
}

func TestRemovingAPasskeyNeedsACode(t *testing.T) {
	f := passkeyFixture(t)
	f.register("a@x.io")
	k := newSoftKey(rp)
	f.addPasskey("a@x.io", k)
	id := f.s.Passkeys("a@x.io")[0].ID
	if err := f.s.PasskeyRemove("a@x.io", id, "000000"); err == nil {
		t.Fatal("removed without a code")
	}
	if err := f.s.PasskeyRemove("a@x.io", id, f.code("a@x.io")); err != nil {
		t.Fatal(err)
	}
	if len(f.s.Passkeys("a@x.io")) != 0 {
		t.Fatal("still there")
	}
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	if _, err := f.s.PasskeyBegin(ch); !errors.Is(err, ErrNoPasskeys) {
		t.Fatalf("passkey sign-in offered with none left: %v", err)
	}
}

func TestPasskeysAreOffWithoutASiteName(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	if _, err := f.s.PasskeyRegisterBegin("a@x.io"); !errors.Is(err, ErrPasskeyOff) {
		t.Fatalf("begin: %v", err)
	}
}

func TestPasskeyRoutesSignInAndNeedTheSessionToAdd(t *testing.T) {
	f := passkeyFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	f.register("a@x.io")
	k := newSoftKey(rp)
	f.addPasskey("a@x.io", k)
	if w := post(mux, "/auth/passkey/register/begin", `{}`, nil, nil); w.Code != 401 {
		t.Fatalf("register without a session: %d", w.Code)
	}
	lw := post(mux, "/auth/login", `{"email":"a@x.io","password":"a long enough password"}`, nil, nil)
	ch := between(lw.Body.String(), `"challenge":"`, `"`)
	bw := post(mux, "/auth/passkey/begin", `{"token":"`+ch+`"}`, nil, nil)
	var opts map[string]any
	json.Unmarshal(bw.Body.Bytes(), &opts)
	if bw.Code != 200 || opts["rpId"] != rp {
		t.Fatalf("begin: %d %s", bw.Code, bw.Body)
	}
	cd, ad, sig := k.get(challengeOf(t, opts), origin)
	e := base64.RawURLEncoding.EncodeToString
	fw := post(mux, "/auth/passkey/finish", `{"token":"`+ch+`","id":"`+e(k.id)+`","clientDataJSON":"`+e(cd)+`","authenticatorData":"`+e(ad)+`","signature":"`+e(sig)+`"}`, nil, nil)
	if fw.Code != 200 || cookieNamed(fw, CookieName) == nil {
		t.Fatalf("finish: %d %s", fw.Code, fw.Body)
	}
	me := get(mux, "/auth/me", cookieNamed(fw, CookieName))
	if !strings.Contains(me.Body.String(), `"name":"Laptop"`) || strings.Contains(me.Body.String(), `"x":`) {
		t.Fatalf("me should list the passkey and never its key: %s", me.Body)
	}
}
