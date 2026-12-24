package authn

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"
)

// fakeIdP plays an honest provider: it hands back the nonce it was given, for
// whichever identity the test says signed in.
type fakeIdP struct {
	id        Identity
	nonce     string
	verifier  string
	gotVerif  string
	exchanges int
}

func (f *fakeIdP) AuthURL(state, nonce, verifier string) string {
	f.nonce, f.verifier = nonce, verifier
	return "https://idp.example/auth?" + url.Values{"state": {state}}.Encode()
}

func (f *fakeIdP) Exchange(_ context.Context, code, verifier string) (Identity, error) {
	f.exchanges++
	f.gotVerif = verifier
	if code != "good" {
		return Identity{}, errors.New("bad code")
	}
	id := f.id
	if id.Nonce == "" {
		id.Nonce = f.nonce
	}
	return id, nil
}

func googleFixture(t *testing.T) (*fixture, *fakeIdP) {
	f := newFixture(t)
	idp := &fakeIdP{id: Identity{Sub: "g-1", Email: "owner@shop.example", EmailVerified: true}}
	f.s.cfg.Google = idp
	return f, idp
}

// googleIn runs the provider round trip and returns the result.
func (f *fixture) googleIn(linkEmail string) (GoogleResult, error) {
	_, state, err := f.s.GoogleStart(linkEmail)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.s.GoogleCallback(context.Background(), state, state, "good")
}

// googleAccount makes an account through Google and its authenticator, and returns the recovery codes.
func (f *fixture) googleAccount() []string {
	r, err := f.googleIn("")
	if err != nil || r.Next != "signup" {
		f.t.Fatalf("first Google sign-in: %v %+v", err, r)
	}
	e, err := f.s.GoogleSignup(r.Token, "shop-1", "sk_good")
	if err != nil {
		f.t.Fatal(err)
	}
	rec, _, _, err := f.s.Confirm(e.Token, f.code(r.Email))
	if err != nil {
		f.t.Fatal(err)
	}
	f.now = f.now.Add(31 * time.Second)
	return rec
}

func TestGoogleAloneNeverOpensASession(t *testing.T) {
	f, idp := googleFixture(t)
	f.googleAccount()
	r, err := f.googleIn("")
	if err != nil || r.Next != "code" {
		t.Fatalf("returning sign-in: %v %+v", err, r)
	}
	if _, ok := f.s.Session(r.Token); ok {
		t.Fatal("the Google step's token worked as a session")
	}
	if idp.gotVerif != idp.verifier || idp.verifier == "" {
		t.Fatal("the PKCE verifier was not sent with the code")
	}
	if _, _, err := f.s.Verify(r.Token, "000000"); err == nil {
		t.Fatal("a wrong code was accepted after Google")
	}
	sess, tok, err := f.s.Verify(r.Token, f.code("owner@shop.example"))
	if err != nil || sess.ShopID != "shop-1" || tok == "" {
		t.Fatalf("code after Google: %v %+v", err, sess)
	}
}

func TestGoogleStateMustMatchTheCookieAndIsUsedOnce(t *testing.T) {
	f, _ := googleFixture(t)
	_, state, _ := f.s.GoogleStart("")
	if _, err := f.s.GoogleCallback(context.Background(), state, "other", "good"); !errors.Is(err, ErrExpired) {
		t.Fatalf("cookie mismatch: %v", err)
	}
	if _, err := f.s.GoogleCallback(context.Background(), "", "", "good"); !errors.Is(err, ErrExpired) {
		t.Fatalf("empty state: %v", err)
	}
	_, state, _ = f.s.GoogleStart("")
	if _, err := f.s.GoogleCallback(context.Background(), state, state, "good"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.GoogleCallback(context.Background(), state, state, "good"); !errors.Is(err, ErrExpired) {
		t.Fatalf("a state was used twice: %v", err)
	}
	_, state, _ = f.s.GoogleStart("")
	f.now = f.now.Add(11 * time.Minute)
	if _, err := f.s.GoogleCallback(context.Background(), state, state, "good"); !errors.Is(err, ErrExpired) {
		t.Fatalf("an old state was accepted: %v", err)
	}
}

func TestGoogleNonceAndVerifiedEmailAreRequired(t *testing.T) {
	f, idp := googleFixture(t)
	idp.id.Nonce = "not-the-nonce"
	if _, err := f.googleIn(""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a replayed ID token (wrong nonce) was accepted: %v", err)
	}
	idp.id.Nonce = ""
	idp.id.EmailVerified = false
	if _, err := f.googleIn(""); !errors.Is(err, ErrUnverified) {
		t.Fatalf("an unverified email was accepted: %v", err)
	}
	_, state, _ := f.s.GoogleStart("")
	if _, err := f.s.GoogleCallback(context.Background(), state, state, "bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a code Google refused: %v", err)
	}
}

func TestAMatchingEmailNeverJoinsAGoogleAccountToAPasswordAccount(t *testing.T) {
	f, _ := googleFixture(t)
	f.register("owner@shop.example") // password account with the same email
	if _, err := f.googleIn(""); !errors.Is(err, ErrEmailInUse) {
		t.Fatalf("Google with a matching email: %v", err)
	}
	if a, _, _ := f.st.Get("owner@shop.example"); a.GoogleSub != "" {
		t.Fatal("the password account was joined to Google")
	}
}

func TestAccountsAreMatchedBySubjectNotEmail(t *testing.T) {
	f, idp := googleFixture(t)
	f.googleAccount()
	idp.id.Sub = "g-2" // a different Google account claiming the same email
	if r, err := f.googleIn(""); err == nil && r.Next == "code" {
		t.Fatal("another Google account with the same email reached the code step")
	}
}

func TestGoogleSignupNeedsTheShopAndLeavesNoPassword(t *testing.T) {
	f, _ := googleFixture(t)
	r, _ := f.googleIn("")
	if _, err := f.s.GoogleSignup(r.Token, "shop-1", "wrong"); !errors.Is(err, ErrShop) {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err := f.s.GoogleSignup("forged", "shop-1", "sk_good"); !errors.Is(err, ErrExpired) {
		t.Fatalf("forged token: %v", err)
	}
	if _, err := f.s.Login("owner@shop.example", "anything at all"); err == nil {
		t.Fatal("an unfinished Google account could start a login")
	}
	f.googleAccount()
	if _, err := f.s.Login("owner@shop.example", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a Google-only account took an empty password: %v", err)
	}
	if g, p := f.s.AccountInfo("owner@shop.example"); !g || p {
		t.Fatalf("info: google %v password %v", g, p)
	}
}

func TestLinkingNeedsAFreshCodeAndAGoogleAccountLinksOnce(t *testing.T) {
	f, idp := googleFixture(t)
	f.register("a@x.io")
	idp.id = Identity{Sub: "g-9", Email: "a.personal@gmail.example", EmailVerified: true}
	r, err := f.googleIn("a@x.io")
	if err != nil || r.Next != "link" {
		t.Fatalf("link start: %v %+v", err, r)
	}
	if err := f.s.GoogleLink(r.Token, "someone@else.io", f.code("a@x.io")); !errors.Is(err, ErrExpired) {
		t.Fatalf("another session used the link token: %v", err)
	}
	if err := f.s.GoogleLink(r.Token, "a@x.io", "000000"); err == nil {
		t.Fatal("linked with a wrong code")
	}
	if a, _, _ := f.st.Get("a@x.io"); a.GoogleSub != "" {
		t.Fatal("a wrong code linked anyway")
	}
	if err := f.s.GoogleLink(r.Token, "a@x.io", f.code("a@x.io")); err != nil {
		t.Fatalf("link: %v", err)
	}
	f.now = f.now.Add(31 * time.Second)
	if r, err := f.googleIn(""); err != nil || r.Next != "code" || r.Email != "a@x.io" {
		t.Fatalf("sign in with the linked Google: %v %+v", err, r)
	}
	f.register("b@x.io")
	if _, err := f.googleIn("b@x.io"); !errors.Is(err, ErrLinked) {
		t.Fatalf("one Google account linked to two accounts: %v", err)
	}
	if err := f.s.GoogleUnlink("a@x.io", "000000"); err == nil {
		t.Fatal("unlinked with a wrong code")
	}
	f.now = f.now.Add(31 * time.Second)
	if err := f.s.GoogleUnlink("a@x.io", f.code("a@x.io")); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	if g, _ := f.s.AccountInfo("a@x.io"); g {
		t.Fatal("still linked")
	}
}

func TestAGoogleOnlyAccountCannotDropGoogle(t *testing.T) {
	f, _ := googleFixture(t)
	f.googleAccount()
	if err := f.s.GoogleUnlink("owner@shop.example", f.code("owner@shop.example")); !errors.Is(err, ErrNeedsPasswd) {
		t.Fatalf("the only way in was removed: %v", err)
	}
}

func TestWithoutAProviderGoogleIsOff(t *testing.T) {
	f := newFixture(t)
	if f.s.GoogleEnabled() {
		t.Fatal("enabled with no provider")
	}
	if _, _, err := f.s.GoogleStart(""); !errors.Is(err, ErrNoGoogle) {
		t.Fatalf("start: %v", err)
	}
}
