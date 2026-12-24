package authn

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func idToken(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func goodClaims() map[string]any {
	return map[string]any{"iss": "https://accounts.google.com", "aud": "cid", "exp": time.Now().Add(time.Hour).Unix(), "sub": "1001", "email": "Owner@Shop.Example", "email_verified": true, "nonce": "n1"}
}

// fakeTokenServer answers like Google's token endpoint and records the form it got.
func fakeTokenServer(t *testing.T, claims map[string]any, status int) (*httptest.Server, *url.Values) {
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		got = r.PostForm
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"id_token": idToken(claims)})
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestGoogleAuthURLUsesPKCEAndCarriesStateAndNonce(t *testing.T) {
	g := &Google{ClientID: "cid", RedirectURL: "http://localhost:9000/auth/google/callback"}
	u, _ := url.Parse(g.AuthURL("st", "nn", "verifier"))
	q := u.Query()
	sum := sha256.Sum256([]byte("verifier"))
	if u.Host != "accounts.google.com" || q.Get("state") != "st" || q.Get("nonce") != "nn" || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) || q.Get("response_type") != "code" || q.Get("scope") != "openid email" {
		t.Fatalf("auth url: %s", u)
	}
	if strings.Contains(u.String(), "verifier") {
		t.Fatal("the PKCE verifier itself left the server")
	}
}

func TestGoogleExchangeSendsTheVerifierAndReadsTheIdentity(t *testing.T) {
	srv, got := fakeTokenServer(t, goodClaims(), 200)
	g := &Google{ClientID: "cid", ClientSecret: "sec", RedirectURL: "http://localhost/auth/google/callback", TokenEndpoint: srv.URL}
	id, err := g.Exchange(context.Background(), "the-code", "the-verifier")
	if err != nil {
		t.Fatal(err)
	}
	if id.Sub != "1001" || id.Email != "owner@shop.example" || !id.EmailVerified || id.Nonce != "n1" {
		t.Fatalf("identity: %+v", id)
	}
	if got.Get("code_verifier") != "the-verifier" || got.Get("code") != "the-code" || got.Get("grant_type") != "authorization_code" || got.Get("client_secret") != "sec" {
		t.Fatalf("form: %v", *got)
	}
}

func TestGoogleExchangeRefusesTokensItShouldNot(t *testing.T) {
	cases := map[string]func(map[string]any){
		"other issuer":   func(c map[string]any) { c["iss"] = "https://evil.example" },
		"other audience": func(c map[string]any) { c["aud"] = "someone-else" },
		"expired":        func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
		"no subject":     func(c map[string]any) { c["sub"] = "" },
	}
	for name, change := range cases {
		c := goodClaims()
		change(c)
		srv, _ := fakeTokenServer(t, c, 200)
		g := &Google{ClientID: "cid", ClientSecret: "s", TokenEndpoint: srv.URL}
		if _, err := g.Exchange(context.Background(), "c", "v"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	srv, _ := fakeTokenServer(t, goodClaims(), 400)
	if _, err := (&Google{ClientID: "cid", TokenEndpoint: srv.URL}).Exchange(context.Background(), "c", "v"); err == nil {
		t.Error("a refused code was accepted")
	}
	c := goodClaims()
	c["email_verified"] = false
	srv, _ = fakeTokenServer(t, c, 200)
	if id, _ := (&Google{ClientID: "cid", TokenEndpoint: srv.URL}).Exchange(context.Background(), "c", "v"); id.EmailVerified {
		t.Error("an unverified email read as verified")
	}
	c["aud"] = []string{"x", "cid"}
	c["email_verified"] = "true"
	srv, _ = fakeTokenServer(t, c, 200)
	if id, err := (&Google{ClientID: "cid", TokenEndpoint: srv.URL}).Exchange(context.Background(), "c", "v"); err != nil || !id.EmailVerified {
		t.Errorf("audience list and string flag: %v %+v", err, id)
	}
}

func TestNewGoogleChecksTheRedirect(t *testing.T) {
	for _, bad := range []string{"http://shop.example/auth/google/callback", "https://shop.example/other", "not a url"} {
		if _, err := NewGoogle("id", "secret", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, good := range []string{"https://pay.example/auth/google/callback", "http://localhost:9000/auth/google/callback"} {
		if _, err := NewGoogle("id", "secret", good); err != nil {
			t.Errorf("%q refused: %v", good, err)
		}
	}
	if _, err := NewGoogle("", "s", "https://x/auth/google/callback"); err == nil {
		t.Error("no client id accepted")
	}
}
