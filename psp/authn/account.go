package authn

import (
	"errors"
	"net/http"
	"time"
)

// Account settings for a signed-in person (ADR-098): change the password, and sign out every other
// browser. Both need proof beyond the session cookie: the current password and a code (or a
// recovery code) for a password change, a code for ending other sessions. Each leaves this browser
// signed in on a fresh session, so a stolen cookie for the old one stops working too.

// ErrNoPassword: the account signs in with Google only, so there is no current password to change.
var ErrNoPassword = errors.New("this account signs in with Google and has no password; use “Forgot password” on the sign-in page to set one")

// ChangePassword checks the current password and a second-factor code, sets the new password, ends
// every session of the account and opens a new one for the caller.
func (s *Service) ChangePassword(email, current, next, code string) (string, error) {
	s.mu.Lock()
	a, ok := s.find(email)
	if !ok {
		s.mu.Unlock()
		return "", ErrExpired
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		s.mu.Unlock()
		return "", ErrLocked
	}
	if a.PassHash == "" {
		s.mu.Unlock()
		return "", ErrNoPassword
	}
	if err := ValidatePassword(a.Email, next); err != nil {
		s.mu.Unlock()
		return "", err
	}
	if !CheckPassword(current, a.PassHash) || !s.checkCode(&a, code) {
		err := s.fail(a)
		s.mu.Unlock()
		return "", err
	}
	hash, err := HashPassword(next, s.cfg.Iterations)
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	a.PassHash, a.ResetHash, a.ResetExp, a.Failures = hash, "", time.Time{}, 0
	err = s.store.Put(a)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	tok, err := s.restart(a)
	if err != nil {
		return "", err
	}
	_ = s.send(a.Email, "Your "+s.cfg.Issuer+" password was changed",
		"The password for this account was just changed from the console, and every other signed-in browser was signed out.\nIf this was not you, contact the operator at once.")
	return tok, nil
}

// EndOtherSessions signs out every browser of the account except the caller's, after a code.
func (s *Service) EndOtherSessions(email, code string) (string, error) {
	s.mu.Lock()
	a, ok := s.find(email)
	if !ok {
		s.mu.Unlock()
		return "", ErrExpired
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		s.mu.Unlock()
		return "", ErrLocked
	}
	if !s.checkCode(&a, code) {
		err := s.fail(a)
		s.mu.Unlock()
		return "", err
	}
	a.Failures = 0
	err := s.store.Put(a)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	return s.restart(a)
}

// restart ends every session of the account and opens one new session.
func (s *Service) restart(a Account) (string, error) {
	if err := s.cfg.Sessions.DeleteSessionsFor(a.Email); err != nil {
		return "", err
	}
	_, tok, err := s.startSession(a)
	return tok, err
}

func (s *Service) accountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /auth/password/change", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		tok, err := s.ChangePassword(sess.Email, in.Current, in.Password, in.Code)
		s.record(r, sess.Email, "password_changed", "password+code", err)
		if err == nil {
			s.setCookie(w, tok)
		}
		reply(w, err, map[string]bool{"changed": err == nil})
	}))
	mux.HandleFunc("POST /auth/sessions/end-others", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		tok, err := s.EndOtherSessions(sess.Email, in.Code)
		s.record(r, sess.Email, "sessions_ended", "code", err)
		if err == nil {
			s.setCookie(w, tok)
		}
		reply(w, err, map[string]bool{"ended": err == nil})
	}))
}
