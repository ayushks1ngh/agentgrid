package authn

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"unicode"
)

// Passkeys (ADR-042) are a second factor, like the authenticator app: after
// the password or Google, a person may answer with a passkey instead of a code.
// A passkey the device unlocks with a fingerprint, face or PIN is also a whole
// sign-in on its own (ADR-085): something held and something known or are.
// Adding one needs a signed-in session and a fresh code, or a sign-in in the
// last 10 minutes; removing one always needs a code.

var (
	ErrNoPasskeys = errors.New("No passkey is set up for this account.")
	ErrPasskeyOff = errors.New("Passkeys are not set up on this server.")
)

const maxPasskeys = 10

type pkPending struct {
	challenge string
	expires   time.Time
}

// PasskeyView is what the account page shows about one passkey.
type PasskeyView struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Added int64  `json:"added"`
}

// PasskeysEnabled says whether the server knows its site name and origin.
func (s *Service) PasskeysEnabled() bool { return s.cfg.RPID != "" && s.cfg.Origin != "" }

// Passkeys lists an account's passkeys.
func (s *Service) Passkeys(email string) []PasskeyView {
	a, _ := s.find(email)
	out := []PasskeyView{}
	for _, p := range a.Passkeys {
		out = append(out, PasskeyView{ID: p.ID, Name: p.Name, Added: p.Added})
	}
	return out
}

// PasskeyRegisterBegin returns the options for navigator.credentials.create.
func (s *Service) PasskeyRegisterBegin(email string) (map[string]any, error) {
	if !s.PasskeysEnabled() {
		return nil, ErrPasskeyOff
	}
	a, ok := s.find(email)
	if !ok || !a.TOTPConfirmed {
		return nil, ErrExpired
	}
	if len(a.Passkeys) >= maxPasskeys {
		return nil, errors.New("an account can have at most 10 passkeys: remove one first")
	}
	ch, _ := token()
	s.mu.Lock()
	s.pkReg[a.Email] = pkPending{challenge: ch, expires: s.cfg.Now().Add(5 * time.Minute)}
	s.mu.Unlock()
	uid := sha256.Sum256([]byte("openupi-user:" + a.Email)) // stable, and not the email itself
	exclude := []map[string]string{}
	for _, p := range a.Passkeys {
		exclude = append(exclude, map[string]string{"type": "public-key", "id": p.ID})
	}
	return map[string]any{
		"challenge": enc(ch), "rp": map[string]string{"id": s.cfg.RPID, "name": s.cfg.Issuer},
		"user":                   map[string]string{"id": base64.RawURLEncoding.EncodeToString(uid[:16]), "name": a.Email, "displayName": a.Email},
		"pubKeyCredParams":       []map[string]any{{"type": "public-key", "alg": -7}},
		"authenticatorSelection": map[string]any{"residentKey": "preferred", "requireResidentKey": false, "userVerification": "preferred"},
		"excludeCredentials":     exclude, "attestation": "none", "timeout": 120000,
	}, nil
}

// PasskeyRegisterFinish checks the authenticator's answer and a fresh code, then saves the passkey.
func (s *Service) PasskeyRegisterFinish(email, code, name string, clientDataJSON, attestationObject []byte) error {
	return s.passkeyRegisterFinish(email, code, false, name, clientDataJSON, attestationObject)
}

// PasskeyRegisterFinishFresh is the same, for a session opened in the last 10
// minutes: the code just typed (or the passkey just used) stands for the fresh code.
func (s *Service) PasskeyRegisterFinishFresh(email, name string, clientDataJSON, attestationObject []byte) error {
	return s.passkeyRegisterFinish(email, "", true, name, clientDataJSON, attestationObject)
}

func (s *Service) passkeyRegisterFinish(email, code string, fresh bool, name string, clientDataJSON, attestationObject []byte) error {
	if !s.PasskeysEnabled() {
		return ErrPasskeyOff
	}
	email = normEmail(email)
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pkReg[email]
	delete(s.pkReg, email) // one answer per challenge
	if !ok || s.cfg.Now().After(p.expires) {
		return ErrExpired
	}
	a, ok := s.find(email)
	if !ok {
		return ErrExpired
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		return ErrLocked
	}
	if !fresh && !s.checkCode(&a, code) {
		return s.fail(a)
	}
	ad, err := verifyRegistration(s.cfg.RPID, s.cfg.Origin, p.challenge, clientDataJSON, attestationObject)
	if err != nil {
		return err
	}
	id := base64.RawURLEncoding.EncodeToString(ad.credID)
	for _, k := range a.Passkeys {
		if k.ID == id {
			return errors.New("this passkey is already registered")
		}
	}
	if len(a.Passkeys) >= maxPasskeys {
		return errors.New("an account can have at most 10 passkeys")
	}
	a.Passkeys = append(a.Passkeys, Passkey{ID: id, X: ad.x, Y: ad.y, SignCount: ad.signCount, Name: cleanName(name), Added: s.cfg.Now().Unix()})
	a.Failures = 0
	return s.store.Put(a)
}

// PasskeyBegin returns the options for navigator.credentials.get at the code
// step of a sign-in (the token from Login or Google).
func (s *Service) PasskeyBegin(tok string) (map[string]any, error) {
	if !s.PasskeysEnabled() {
		return nil, ErrPasskeyOff
	}
	c, err := s.challengeFor(tok, "mfa")
	if err != nil {
		return nil, err
	}
	a, ok := s.find(c.email)
	if !ok || len(a.Passkeys) == 0 {
		return nil, ErrNoPasskeys
	}
	ch, _ := token()
	s.mu.Lock()
	k := digestOf(tok)
	if cur, ok := s.challenges[k]; ok {
		cur.webauthn = ch
		s.challenges[k] = cur
	}
	s.mu.Unlock()
	allow := []map[string]string{}
	for _, p := range a.Passkeys {
		allow = append(allow, map[string]string{"type": "public-key", "id": p.ID})
	}
	return map[string]any{"challenge": enc(ch), "rpId": s.cfg.RPID, "allowCredentials": allow, "userVerification": "preferred", "timeout": 120000}, nil
}

// PasskeyFinish is the second step answered with a passkey; it opens a session.
func (s *Service) PasskeyFinish(tok, credID string, clientDataJSON, authenticatorData, signature []byte) (Session, string, error) {
	c, err := s.challengeFor(tok, "mfa")
	if err != nil {
		return Session{}, "", err
	}
	if c.webauthn == "" {
		return Session{}, "", ErrExpired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(c.email)
	if !ok || !a.TOTPConfirmed {
		return Session{}, "", ErrInvalid
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		return Session{}, "", ErrLocked
	}
	i := -1
	for j, p := range a.Passkeys {
		if p.ID == credID {
			i = j
		}
	}
	var n uint32
	if i >= 0 {
		n, err = verifyAssertion(s.cfg.RPID, s.cfg.Origin, c.webauthn, a.Passkeys[i], clientDataJSON, authenticatorData, signature)
	}
	if i < 0 || err != nil {
		s.bumpChallenge(tok)
		return Session{}, "", s.fail(a)
	}
	a.Passkeys[i].SignCount, a.Failures = n, 0
	if err := s.store.Put(a); err != nil {
		return Session{}, "", err
	}
	s.dropChallenge(tok)
	return s.startSession(a)
}

// PasskeySignInBegin starts a one-tap sign-in (ADR-085): no email, no password.
// The browser offers whichever of this site's passkeys the device holds; the
// token names this attempt for PasskeySignInFinish.
func (s *Service) PasskeySignInBegin() (string, map[string]any, error) {
	if !s.PasskeysEnabled() {
		return "", nil, ErrPasskeyOff
	}
	tok, dig := token()
	ch, _ := token()
	now := s.cfg.Now()
	s.mu.Lock()
	for k, p := range s.pkLogin { // forget the expired
		if now.After(p.expires) {
			delete(s.pkLogin, k)
		}
	}
	if len(s.pkLogin) > 10000 {
		s.mu.Unlock()
		return "", nil, ErrLocked
	}
	s.pkLogin[dig] = pkPending{challenge: ch, expires: now.Add(5 * time.Minute)}
	s.mu.Unlock()
	return tok, map[string]any{"challenge": enc(ch), "rpId": s.cfg.RPID, "allowCredentials": []any{}, "userVerification": "required", "timeout": 300000}, nil
}

// PasskeySignInFinish checks the answer: the passkey must belong to an account,
// the signature must hold, and the device must have checked the person (UV).
// It returns the email (for the audit log) and opens a session.
func (s *Service) PasskeySignInFinish(tok, credID string, clientDataJSON, authenticatorData, signature []byte) (string, Session, string, error) {
	if !s.PasskeysEnabled() {
		return "", Session{}, "", ErrPasskeyOff
	}
	dig := digestOf(tok)
	s.mu.Lock()
	p, ok := s.pkLogin[dig]
	delete(s.pkLogin, dig) // one answer per attempt
	s.mu.Unlock()
	if !ok || s.cfg.Now().After(p.expires) {
		return "", Session{}, "", ErrExpired
	}
	found, ok, err := s.store.ByPasskey(credID)
	if err != nil {
		return "", Session{}, "", err
	}
	if !ok {
		return "", Session{}, "", ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(found.Email) // read again under the lock
	if !ok || !a.TOTPConfirmed {
		return "", Session{}, "", ErrInvalid
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		return a.Email, Session{}, "", ErrLocked
	}
	i := -1
	for j, k := range a.Passkeys {
		if k.ID == credID {
			i = j
		}
	}
	if i < 0 {
		return a.Email, Session{}, "", ErrInvalid
	}
	n, err := VerifyPasskeyAssertion(s.cfg.RPID, s.cfg.Origin, p.challenge, a.Passkeys[i], clientDataJSON, authenticatorData, signature, true)
	if err != nil {
		return a.Email, Session{}, "", s.fail(a)
	}
	a.Passkeys[i].SignCount, a.Failures = n, 0
	if err := s.store.Put(a); err != nil {
		return a.Email, Session{}, "", err
	}
	sess, out, err := s.startSession(a)
	return a.Email, sess, out, err
}

// PasskeyRemove deletes a passkey after a fresh code.
func (s *Service) PasskeyRemove(email, id, code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(email)
	if !ok {
		return ErrInvalid
	}
	if s.cfg.Now().Before(a.LockedUntil) {
		return ErrLocked
	}
	if !s.checkCode(&a, code) {
		return s.fail(a)
	}
	keep := a.Passkeys[:0]
	found := false
	for _, p := range a.Passkeys {
		if p.ID == id {
			found = true
			continue
		}
		keep = append(keep, p)
	}
	if !found {
		return ErrNoPasskeys
	}
	a.Passkeys, a.Failures = keep, 0
	return s.store.Put(a)
}

func enc(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// cleanName keeps a passkey's label short and printable.
func cleanName(n string) string {
	n = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.TrimSpace(n))
	if r := []rune(n); len(r) > 40 {
		n = string(r[:40])
	}
	if n == "" {
		n = "Passkey"
	}
	return n
}
