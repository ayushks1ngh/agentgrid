package authn

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Identity is who an identity provider says signed in. Sub is the stable
// account id; an email can change hands, so accounts are matched by Sub.
type Identity struct {
	Sub           string
	Email         string
	EmailVerified bool
	Nonce         string
}

// Provider is an OpenID Connect provider (a port: Google is one adapter).
type Provider interface {
	// AuthURL is where the browser goes to sign in.
	AuthURL(state, nonce, verifier string) string
	// Exchange trades the code for the signed-in identity.
	Exchange(ctx context.Context, code, verifier string) (Identity, error)
}

// Google signs in with a Google account (authorization code flow with PKCE).
type Google struct {
	ClientID, ClientSecret, RedirectURL string
	AuthEndpoint, TokenEndpoint         string // default Google's; tests point TokenEndpoint at a fake
	Client                              *http.Client
	Now                                 func() time.Time
}

// NewGoogle checks the settings an operator gives.
func NewGoogle(clientID, secret, redirect string) (*Google, error) {
	if clientID == "" || secret == "" {
		return nil, errors.New("authn: Google needs a client id and secret")
	}
	u, err := url.Parse(redirect)
	if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname()))) || !strings.HasSuffix(u.Path, "/auth/google/callback") {
		return nil, errors.New("authn: the Google redirect URL must be https (or http on localhost) and end in /auth/google/callback")
	}
	return &Google{ClientID: clientID, ClientSecret: secret, RedirectURL: redirect}, nil
}

func isLoopback(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

func (g *Google) AuthURL(state, nonce, verifier string) string {
	ep := g.AuthEndpoint
	if ep == "" {
		ep = "https://accounts.google.com/o/oauth2/v2/auth"
	}
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {g.ClientID}, "redirect_uri": {g.RedirectURL}, "response_type": {"code"}, "scope": {"openid email"},
		"state": {state}, "nonce": {nonce}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "prompt": {"select_account"}}
	return ep + "?" + q.Encode()
}

// Exchange posts the code to the token endpoint over TLS. The ID token comes
// straight from Google on that connection, so its claims are checked without
// fetching Google's signing keys (OpenID Connect Core 3.1.3.7).
func (g *Google) Exchange(ctx context.Context, code, verifier string) (Identity, error) {
	ep := g.TokenEndpoint
	if ep == "" {
		ep = "https://oauth2.googleapis.com/token"
	}
	c := g.Client
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	form := url.Values{"code": {code}, "client_id": {g.ClientID}, "client_secret": {g.ClientSecret}, "redirect_uri": {g.RedirectURL},
		"grant_type": {"authorization_code"}, "code_verifier": {verifier}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep, strings.NewReader(form.Encode()))
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		return Identity{}, fmt.Errorf("authn: Google did not answer: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != 200 {
		return Identity{}, fmt.Errorf("authn: Google refused the code (%d)", resp.StatusCode)
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil || tok.IDToken == "" {
		return Identity{}, errors.New("authn: Google sent no ID token")
	}
	return g.claims(tok.IDToken)
}

func (g *Google) claims(idToken string) (Identity, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return Identity{}, errors.New("authn: malformed ID token")
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Identity{}, errors.New("authn: malformed ID token")
	}
	var c struct {
		Iss           string          `json:"iss"`
		Aud           json.RawMessage `json:"aud"`
		Exp           int64           `json:"exp"`
		Sub           string          `json:"sub"`
		Email         string          `json:"email"`
		EmailVerified any             `json:"email_verified"`
		Nonce         string          `json:"nonce"`
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return Identity{}, errors.New("authn: malformed ID token")
	}
	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	switch {
	case c.Iss != "https://accounts.google.com" && c.Iss != "accounts.google.com":
		return Identity{}, errors.New("authn: the ID token is not from Google")
	case !audHas(c.Aud, g.ClientID):
		return Identity{}, errors.New("authn: the ID token is for another app")
	case c.Exp <= now().Unix():
		return Identity{}, errors.New("authn: the ID token has expired")
	case c.Sub == "":
		return Identity{}, errors.New("authn: the ID token names no account")
	}
	verified := c.EmailVerified == true || c.EmailVerified == "true" // Google has sent both
	return Identity{Sub: c.Sub, Email: normEmail(c.Email), EmailVerified: verified, Nonce: c.Nonce}, nil
}

func audHas(raw json.RawMessage, id string) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == id
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		for _, a := range many {
			if a == id {
				return true
			}
		}
	}
	return false
}
