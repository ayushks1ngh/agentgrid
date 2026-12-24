package authn

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"time"
)

// Email verification and password reset (ADR-045). Links carry
// base64url(email) "." secret in the URL fragment; only the secret's SHA-256
// is kept, with an expiry. A reset still needs the second factor: a code or a
// recovery code. Resetting ends every session of the account.

var (
	ErrNoMail  = errors.New("Email is not set up on this server.")
	ErrTooSoon = errors.New("An email was sent a moment ago. Wait a couple of minutes.")
	ErrBadLink = errors.New("This link does not work any more. Ask for a new one.")
)

const (
	verifyFor = 24 * time.Hour
	resetFor  = 30 * time.Minute
	mailGap   = 2 * time.Minute
)

// MailEnabled says whether links can be sent.
func (s *Service) MailEnabled() bool { return s.cfg.Mailer != nil && s.cfg.BaseURL != "" }

func linkToken(email, secret string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(email)) + "." + secret
}

func parseLink(tok string) (email, secret string, ok bool) {
	e, sec, found := strings.Cut(tok, ".")
	b, err := base64.RawURLEncoding.DecodeString(e)
	if !found || err != nil || sec == "" || len(tok) > 400 {
		return "", "", false
	}
	return normEmail(string(b)), sec, true
}

// mint stores a new link secret on the account (caller holds s.mu) and returns the token.
func (s *Service) mint(a *Account, reset bool) string {
	sec, dig := token()
	now := s.cfg.Now()
	if reset {
		a.ResetHash, a.ResetExp = dig, now.Add(resetFor)
	} else {
		a.VerifyHash, a.VerifyExp = dig, now.Add(verifyFor)
	}
	a.LastMail = now
	return linkToken(a.Email, sec)
}

func (s *Service) send(to, subject, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return s.cfg.Mailer.Send(ctx, to, subject, body)
}

// SendVerification emails a link that proves the address is the person's.
func (s *Service) SendVerification(email string) error {
	if !s.MailEnabled() {
		return ErrNoMail
	}
	s.mu.Lock()
	a, ok := s.find(email)
	if !ok || a.EmailVerified {
		s.mu.Unlock()
		return nil
	}
	if s.cfg.Now().Sub(a.LastMail) < mailGap {
		s.mu.Unlock()
		return ErrTooSoon
	}
	tok := s.mint(&a, false)
	err := s.store.Put(a)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.send(a.Email, "Confirm your email for "+s.cfg.Issuer,
		"Open this link to confirm this is your email address:\n\n"+s.cfg.BaseURL+"/login#verify="+tok+"\n\nIt works for 24 hours. If you did not make an account, ignore this email.")
}

// VerifyEmail marks the address confirmed.
func (s *Service) VerifyEmail(tok string) error {
	email, sec, ok := parseLink(tok)
	if !ok {
		return ErrBadLink
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(email)
	if !ok || a.VerifyHash == "" || s.cfg.Now().After(a.VerifyExp) || subtle.ConstantTimeCompare([]byte(digestOf(sec)), []byte(a.VerifyHash)) != 1 {
		return ErrBadLink
	}
	a.EmailVerified, a.VerifyHash, a.VerifyExp = true, "", time.Time{}
	return s.store.Put(a)
}

// ForgotPassword emails a reset link if the account exists, is set up and has a
// confirmed email. The caller tells everyone the same thing either way, so the
// answer does not say whether an account exists.
func (s *Service) ForgotPassword(email string) error {
	if !s.MailEnabled() {
		return ErrNoMail
	}
	s.mu.Lock()
	a, ok := s.find(email)
	if !ok || !a.TOTPConfirmed || !a.EmailVerified {
		s.mu.Unlock()
		return nil
	}
	if s.cfg.Now().Sub(a.LastMail) < mailGap {
		s.mu.Unlock()
		return ErrTooSoon
	}
	tok := s.mint(&a, true)
	err := s.store.Put(a)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.send(a.Email, "Reset your "+s.cfg.Issuer+" password",
		"Someone asked to reset the password for this account. To choose a new one, open:\n\n"+s.cfg.BaseURL+"/login#reset="+tok+
			"\n\nYou will also need a code from your authenticator app (or a recovery code). The link works for 30 minutes.\nIf this was not you, ignore this email: your password has not changed.")
}

// ResetPassword sets a new password from a reset link and a second-factor code,
// and ends every session of the account.
func (s *Service) ResetPassword(tok, password, code string) error {
	email, sec, ok := parseLink(tok)
	if !ok {
		return ErrBadLink
	}
	s.mu.Lock()
	a, ok := s.find(email)
	if !ok || a.ResetHash == "" || s.cfg.Now().After(a.ResetExp) || subtle.ConstantTimeCompare([]byte(digestOf(sec)), []byte(a.ResetHash)) != 1 {
		s.mu.Unlock()
		return ErrBadLink
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		s.mu.Unlock()
		return ErrLocked
	}
	if err := ValidatePassword(a.Email, password); err != nil {
		s.mu.Unlock()
		return err
	}
	if !s.checkCode(&a, code) {
		err := s.fail(a)
		s.mu.Unlock()
		return err
	}
	hash, err := HashPassword(password, s.cfg.Iterations)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	a.PassHash, a.ResetHash, a.ResetExp, a.Failures = hash, "", time.Time{}, 0
	err = s.store.Put(a)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := s.cfg.Sessions.DeleteSessionsFor(a.Email); err != nil {
		return err
	}
	_ = s.send(a.Email, "Your "+s.cfg.Issuer+" password was changed",
		"The password for this account was just changed and every signed-in browser was signed out.\nIf this was not you, contact the operator at once.")
	return nil
}

// EmailState says whether the account's email is confirmed, for its own page.
func (s *Service) EmailState(email string) (verified bool) {
	a, _ := s.find(email)
	return a.EmailVerified
}
