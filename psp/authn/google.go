package authn

import (
	"context"
	"crypto/subtle"
	"errors"
	"time"
)

// Google sign-in (ADR-040). Google proves who the person is, in place of the
// password; the authenticator code is still asked every time, so Google alone
// never opens a session. Accounts are matched by Google's subject id, never by
// email, and a Google account is never joined to an existing account because
// the emails match: the person signs in the old way and links it themselves.

// Errors for Google sign-in that a page may show.
var (
	ErrEmailInUse  = errors.New("An account with this email signs in with a password. Sign in that way, then connect Google from the console.")
	ErrUnverified  = errors.New("Google has not verified this email address.")
	ErrLinked      = errors.New("That Google account is already connected to an account.")
	ErrNeedsPasswd = errors.New("This account has no password, so Google is its only way in. It cannot be disconnected.")
	ErrNoGoogle    = errors.New("Google sign-in is not set up on this server.")
)

type oidcState struct {
	nonce, verifier string
	link            string // the signed-in email, when connecting Google to an account
	expires         time.Time
}

// GoogleResult says what the page does next: "code" (enter the authenticator
// code), "signup" (prove the shop, then set up an authenticator) or "link"
// (enter a code to confirm connecting Google). Token is good only for that step.
type GoogleResult struct {
	Next  string
	Token string
	Email string
}

// GoogleEnabled says whether a provider is configured.
func (s *Service) GoogleEnabled() bool { return s.cfg.Google != nil }

// GoogleStart begins a sign-in. linkEmail is the signed-in person when they are
// connecting Google, else empty. The state goes back to the browser twice, in
// the provider's redirect and in a cookie, and must match both.
func (s *Service) GoogleStart(linkEmail string) (authURL, state string, err error) {
	if s.cfg.Google == nil {
		return "", "", ErrNoGoogle
	}
	state, dig := token()
	nonce, _ := token()
	verifier, _ := token()
	s.mu.Lock()
	now := s.cfg.Now()
	for k, v := range s.oidc { // forget the abandoned
		if now.After(v.expires) {
			delete(s.oidc, k)
		}
	}
	s.oidc[dig] = oidcState{nonce: nonce, verifier: verifier, link: normEmail(linkEmail), expires: now.Add(10 * time.Minute)}
	s.mu.Unlock()
	return s.cfg.Google.AuthURL(state, nonce, verifier), state, nil
}

// GoogleCallback finishes the provider's part. state is from the redirect,
// cookie from the browser; a state is used once.
func (s *Service) GoogleCallback(ctx context.Context, state, cookie, code string) (GoogleResult, error) {
	if s.cfg.Google == nil {
		return GoogleResult{}, ErrNoGoogle
	}
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(cookie)) != 1 {
		return GoogleResult{}, ErrExpired
	}
	s.mu.Lock()
	st, ok := s.oidc[digestOf(state)]
	delete(s.oidc, digestOf(state))
	s.mu.Unlock()
	if !ok || s.cfg.Now().After(st.expires) {
		return GoogleResult{}, ErrExpired
	}
	id, err := s.cfg.Google.Exchange(ctx, code, st.verifier)
	if err != nil {
		return GoogleResult{}, ErrInvalid
	}
	if subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(st.nonce)) != 1 {
		return GoogleResult{}, ErrInvalid
	}
	if !id.EmailVerified || id.Email == "" {
		return GoogleResult{}, ErrUnverified
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.link != "" {
		a, ok := s.find(st.link)
		if !ok || !a.TOTPConfirmed {
			return GoogleResult{}, ErrExpired
		}
		if other, ok := s.findSub(id.Sub); (ok && other.Email != a.Email) || a.GoogleSub != "" {
			return GoogleResult{}, ErrLinked
		}
		return GoogleResult{Next: "link", Token: s.newSubChallengeLocked(a.Email, id.Sub, "glink"), Email: a.Email}, nil
	}
	if a, ok := s.findSub(id.Sub); ok && a.TOTPConfirmed {
		if s.cfg.Now().Before(a.LockedUntil) {
			return GoogleResult{}, ErrLocked
		}
		return GoogleResult{Next: "code", Token: s.newChallengeLocked(a.Email, "mfa"), Email: a.Email}, nil
	}
	if a, ok := s.find(id.Email); ok && a.TOTPConfirmed {
		return GoogleResult{}, ErrEmailInUse
	}
	return GoogleResult{Next: "signup", Token: s.newSubChallengeLocked(id.Email, id.Sub, "gsignup"), Email: id.Email}, nil
}

// GoogleSignup makes an account for a Google identity, for the shop the person proves or, with
// no id and key, a new sandbox shop (ADR-096); like any new account it works only after its authenticator is set
// up (Confirm with the returned token).
func (s *Service) GoogleSignup(tok, shopID, apiKey string) (Enrolment, error) {
	c, err := s.challengeFor(tok, "gsignup")
	if err != nil {
		return Enrolment{}, err
	}
	a, ok, err := s.store.Get(c.email)
	if err != nil {
		return Enrolment{}, err
	}
	if ok && a.TOTPConfirmed {
		return Enrolment{}, ErrEmailInUse
	}
	b, ok, err := s.store.BySub(c.sub)
	if err != nil {
		return Enrolment{}, err
	}
	if ok && b.TOTPConfirmed {
		return Enrolment{}, ErrLinked
	}
	shop, self, err := s.shopFor(c.email, shopID, apiKey, a, ok)
	if err != nil {
		return Enrolment{}, err
	}
	s.mu.Lock()
	s.dropChallenge(tok)
	s.mu.Unlock()
	return s.enrol(Account{Email: c.email, ShopID: shop, SelfServe: self, GoogleSub: c.sub, EmailVerified: true, Role: RoleOwner}) // Google verified it; the key, or a new shop, makes them its owner
}

// GoogleLink connects Google to the signed-in account after a fresh code.
func (s *Service) GoogleLink(tok, email, code string) error {
	c, err := s.challengeFor(tok, "glink")
	if err != nil || c.email != normEmail(email) {
		return ErrExpired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(c.email)
	if !ok || a.GoogleSub != "" {
		return ErrLinked
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		return ErrLocked
	}
	if other, ok := s.findSub(c.sub); ok && other.Email != a.Email {
		return ErrLinked
	}
	if !s.checkCode(&a, code) {
		s.bumpChallenge(tok)
		return s.fail(a)
	}
	a.GoogleSub, a.Failures = c.sub, 0
	s.dropChallenge(tok)
	return s.store.Put(a)
}

// GoogleUnlink disconnects Google after a fresh code, if a password remains.
func (s *Service) GoogleUnlink(email, code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(email)
	if !ok {
		return ErrInvalid
	}
	if a.PassHash == "" {
		return ErrNeedsPasswd
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		return ErrLocked
	}
	if !s.checkCode(&a, code) {
		return s.fail(a)
	}
	a.GoogleSub, a.Failures = "", 0
	return s.store.Put(a)
}

// AccountInfo is what the signed-in person may see about their own sign-in.
func (s *Service) AccountInfo(email string) (google, password bool) {
	a, _ := s.find(email)
	return a.GoogleSub != "", a.PassHash != ""
}

func (s *Service) newSubChallengeLocked(email, sub, purpose string) string {
	tok := s.newChallengeLocked(email, purpose)
	c := s.challenges[digestOf(tok)]
	c.sub = sub
	s.challenges[digestOf(tok)] = c
	return tok
}
