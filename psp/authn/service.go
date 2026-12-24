package authn

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"sync"
	"time"
)

// Errors a caller may show. ErrInvalid is deliberately one answer for an
// unknown email, a wrong password and a wrong code, so none can be told apart.
var (
	ErrInvalid = errors.New("That did not match. Check it and try again.")
	ErrLocked  = errors.New("Too many wrong tries. Wait a few minutes, then try again.")
	ErrExpired = errors.New("That took too long. Start again.")
	ErrShop    = errors.New("That shop id and API key do not belong together.")
)

// Config sets the service. It knows shops only through these functions: ShopOK says whether an
// id and API key belong together (proof of owning an existing shop); NewShop, when set, makes a
// sandbox shop for a person who signs up with neither (ADR-096); NameShop, when set, gives that
// shop the name the person types in the welcome questions.
type Config struct {
	Issuer       string // shown in the authenticator app
	Key          []byte // 32 bytes, seals authenticator secrets
	Iterations   int    // PBKDF2 work factor; default DefaultIterations
	ShopOK       func(shopID, apiKey string) bool
	NewShop      func(email string) (shopID string, err error)
	NameShop     func(shopID, name string) error
	Now          func() time.Time
	ChallengeTTL time.Duration // password -> code window; default 5m
	SessionTTL   time.Duration // absolute; default 12h
	IdleTTL      time.Duration // default 2h
	RememberTTL  time.Duration // absolute, for "keep me signed in"; default 30 days (ADR-085)
	RememberIdle time.Duration // idle, for "keep me signed in"; default 14 days
	MaxFailures  int           // before a lock; default 5
	LockFor      time.Duration // default 15m
	SecureCookie bool          // set the Secure flag: true whenever the site is served over HTTPS
	Google       Provider      // nil: no Google sign-in
	RPID         string        // passkeys: the site's host name, such as pay.example.com; empty turns passkeys off
	Origin       string        // passkeys: the exact origin pages are served from, such as https://pay.example.com
	Audit        AuditLog      // sign-in events; nil keeps them in memory only
	Sessions     SessionStore  // nil keeps sessions in this process only
	Mailer       Mailer        // email verification and password reset; nil turns both off
	BaseURL      string        // where links in emails point, such as https://pay.example.com
}

// Service is the sign-in logic. It is safe for concurrent use.
type Service struct {
	cfg   Config
	store Store
	dummy string // hash compared when the email is unknown, so timing does not tell

	mu         sync.Mutex
	challenges map[string]challenge   // by SHA-256 of the token
	attempts   map[string][]time.Time // by remote address
	oidc       map[string]oidcState   // Google sign-ins in flight, by SHA-256 of the state
	pkReg      map[string]pkPending   // passkey registrations in flight, by account email
	pkLogin    map[string]pkPending   // one-tap passkey sign-ins in flight, by SHA-256 of their token
}

type challenge struct {
	email    string
	sub      string // the Google account, for "gsignup" and "glink"
	webauthn string // the passkey challenge issued for this sign-in, if any
	purpose  string // "enrol", "mfa", "gsignup" or "glink"
	expires  time.Time
	failures int
}

// Session is a signed-in person.
type Session struct {
	Email  string
	ShopID string
	CSRF   string
	Role   string // read from the account on every request
	Fresh  bool   // signed in within the last 10 minutes: may add a passkey without another code
}

// New builds a service over a store.
func New(cfg Config, st Store) (*Service, error) {
	if len(cfg.Key) != 32 {
		return nil, fmt.Errorf("authn: the sealing key must be 32 bytes")
	}
	if cfg.ShopOK == nil {
		return nil, fmt.Errorf("authn: ShopOK is required")
	}
	if cfg.Issuer == "" {
		cfg.Issuer = "Agentgrid"
	}
	if cfg.Sessions == nil {
		cfg.Sessions = NewMemSessions()
	}
	if cfg.Audit == nil {
		cfg.Audit = &MemAudit{}
	}
	if cfg.Iterations == 0 {
		cfg.Iterations = DefaultIterations
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&cfg.ChallengeTTL, 5*time.Minute)
	def(&cfg.SessionTTL, 12*time.Hour)
	def(&cfg.IdleTTL, 2*time.Hour)
	def(&cfg.RememberTTL, 30*24*time.Hour)
	def(&cfg.RememberIdle, 14*24*time.Hour)
	def(&cfg.LockFor, 15*time.Minute)
	if cfg.MaxFailures == 0 {
		cfg.MaxFailures = 5
	}
	d, err := HashPassword("not a real password", cfg.Iterations)
	if err != nil {
		return nil, err
	}
	return &Service{cfg: cfg, store: st, dummy: d, challenges: map[string]challenge{}, attempts: map[string][]time.Time{}, oidc: map[string]oidcState{}, pkReg: map[string]pkPending{}, pkLogin: map[string]pkPending{}}, nil
}

// Enrolment is what a new person is shown once: the secret to add to an app.
type Enrolment struct {
	Token   string `json:"token"`
	Secret  string `json:"secret"`
	OTPAuth string `json:"otpauth"`
	QR      string `json:"qr,omitempty"` // a data: PNG of the same, set by the HTTP layer
}

// ValidatePassword is the password rule: length is what protects, so no
// character-class rules, but not the email and not a trivially short one.
func ValidatePassword(email, pw string) error {
	switch {
	case len(pw) < 10:
		return errors.New("use at least 10 characters")
	case len(pw) > 128:
		return errors.New("use at most 128 characters")
	case strings.EqualFold(strings.TrimSpace(pw), strings.TrimSpace(email)):
		return errors.New("the password must not be your email")
	}
	return nil
}

// Signup creates an account that cannot sign in until its authenticator is
// confirmed, so no account ever exists without a second factor. The person
// proves they own the shop with its API key. A repeat for an unconfirmed
// account starts over; a confirmed one is refused without saying so.
func (s *Service) Signup(email, password, shopID, apiKey string) (Enrolment, error) {
	email = normEmail(email)
	if a, err := mail.ParseAddress(email); err != nil || a.Address != email || len(email) > 120 {
		return Enrolment{}, errors.New("enter a valid email address")
	}
	if err := ValidatePassword(email, password); err != nil {
		return Enrolment{}, err
	}
	old, ok, err := s.store.Get(email)
	if err != nil {
		return Enrolment{}, err // never treat an unreadable account as a free email
	}
	if ok && old.TOTPConfirmed {
		return Enrolment{}, ErrInvalid
	}
	shop, self, err := s.shopFor(email, shopID, apiKey, old, ok)
	if err != nil {
		return Enrolment{}, err
	}
	hash, err := HashPassword(password, s.cfg.Iterations)
	if err != nil {
		return Enrolment{}, err
	}
	return s.enrol(Account{Email: email, ShopID: shop, SelfServe: self, PassHash: hash, Role: RoleOwner}) // the key, or a new shop, makes them its owner
}

// ErrNoSelfServe: the id and key were left empty, and this server makes no shops at sign-up.
var ErrNoSelfServe = errors.New("Enter your shop id and an API key: this server does not create shops at sign-up.")

// shopFor decides whose shop a new account joins. With an id and key, the key proves an
// existing shop. With neither, a new sandbox shop is made (ADR-096); a person starting sign-up
// again before finishing keeps the shop made the first time, and never one they proved with a key.
func (s *Service) shopFor(email, shopID, apiKey string, old Account, had bool) (string, bool, error) {
	shopID, apiKey = strings.TrimSpace(shopID), strings.TrimSpace(apiKey)
	if shopID != "" || apiKey != "" {
		if !s.cfg.ShopOK(shopID, apiKey) {
			return "", false, ErrShop
		}
		return shopID, false, nil
	}
	if s.cfg.NewShop == nil {
		return "", false, ErrNoSelfServe
	}
	if had && !old.TOTPConfirmed && old.SelfServe && old.ShopID != "" {
		return old.ShopID, true, nil
	}
	id, err := s.cfg.NewShop(email)
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// enrol saves a new, unconfirmed account with a fresh authenticator secret and
// returns what the person adds to their app.
func (s *Service) enrol(a Account) (Enrolment, error) {
	email := a.Email
	secret, err := NewTOTPSecret()
	if err != nil {
		return Enrolment{}, err
	}
	sealed, err := seal(s.cfg.Key, secret, email)
	if err != nil {
		return Enrolment{}, err
	}
	a.TOTPSealed, a.Created = sealed, s.cfg.Now()
	if err := s.store.Put(a); err != nil {
		return Enrolment{}, err
	}
	return Enrolment{Token: s.newChallenge(email, "enrol"), Secret: SecretText(secret), OTPAuth: OTPAuthURL(s.cfg.Issuer, email, secret)}, nil
}

// Confirm checks the first code from the app, turns the account on, and
// returns ten recovery codes (shown once; only their hashes are kept) and a session.
func (s *Service) Confirm(tok, code string) (recovery []string, sess Session, tokenOut string, err error) {
	email, err := s.useChallenge(tok, "enrol")
	if err != nil {
		return nil, Session{}, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(email)
	if !ok || a.TOTPConfirmed {
		return nil, Session{}, "", ErrExpired
	}
	secret, err := open(s.cfg.Key, a.TOTPSealed, a.Email)
	if err != nil {
		return nil, Session{}, "", err
	}
	step, ok := MatchTOTP(secret, strings.TrimSpace(code), s.cfg.Now(), a.LastStep)
	if !ok {
		s.bumpChallenge(tok)
		return nil, Session{}, "", ErrInvalid
	}
	recovery, hashes := newRecoveryCodes(10)
	a.TOTPConfirmed, a.LastStep, a.Recovery = true, step, hashes
	if err := s.store.Put(a); err != nil {
		return nil, Session{}, "", err
	}
	s.dropChallenge(tok)
	sess, tokenOut, err = s.startSession(a)
	if err != nil {
		// The recovery codes would be lost with the reply: undo, so sign-up can simply be repeated.
		a.TOTPConfirmed, a.Recovery = false, nil
		_ = s.store.Put(a)
		return nil, Session{}, "", err
	}
	return recovery, sess, tokenOut, nil
}

// Login checks the password and, if right, returns a short-lived token that
// is good only for the second step. The password alone opens nothing.
func (s *Service) Login(email, password string) (string, error) {
	email = normEmail(email)
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(email)
	now := s.cfg.Now()
	if !ok || !a.TOTPConfirmed {
		CheckPassword(password, s.dummy) // same work as a real check
		return "", ErrInvalid
	}
	if now.Before(a.LockedUntil) {
		return "", ErrLocked
	}
	if !CheckPassword(password, a.PassHash) {
		return "", s.fail(a)
	}
	return s.newChallengeLocked(email, "mfa"), nil
}

// Verify is the second step: a code from the app or an unused recovery code.
// A recovery code is spent when it is accepted.
func (s *Service) Verify(tok, code string) (Session, string, error) {
	email, err := s.useChallenge(tok, "mfa")
	if err != nil {
		return Session{}, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(email)
	if !ok || !a.TOTPConfirmed {
		return Session{}, "", ErrInvalid
	}
	now := s.cfg.Now()
	if now.Before(a.LockedUntil) {
		return Session{}, "", ErrLocked
	}
	good := s.checkCode(&a, code)
	if !good {
		s.bumpChallenge(tok)
		return Session{}, "", s.fail(a)
	}
	a.Failures = 0
	if err := s.store.Put(a); err != nil {
		return Session{}, "", err
	}
	s.dropChallenge(tok)
	return s.startSession(a)
}

// find and findSub read an account. An unreadable store reads as "no account",
// which refuses every sign-in step; the steps that would create an account
// read the store directly and stop on its error instead.
func (s *Service) find(email string) (Account, bool) {
	a, ok, err := s.store.Get(email)
	return a, ok && err == nil
}

func (s *Service) findSub(sub string) (Account, bool) {
	a, ok, err := s.store.BySub(sub)
	return a, ok && err == nil
}

// checkCode accepts a code from the app (a step later than the last used) or an
// unused recovery code, which it spends. It changes a only on success; the
// caller saves it and holds s.mu.
func (s *Service) checkCode(a *Account, code string) bool {
	code = strings.TrimSpace(code)
	if secret, err := open(s.cfg.Key, a.TOTPSealed, a.Email); err == nil {
		if step, ok := MatchTOTP(secret, code, s.cfg.Now(), a.LastStep); ok {
			a.LastStep = step
			return true
		}
	}
	if r := normRecovery(code); len(r) == recoveryLen {
		h := digestOf(r)
		for i, x := range a.Recovery {
			if subtle.ConstantTimeCompare([]byte(x), []byte(h)) == 1 {
				a.Recovery = append(a.Recovery[:i:i], a.Recovery[i+1:]...)
				return true
			}
		}
	}
	return false
}

// fail counts a wrong answer against the account and locks it after too many.
// The caller holds s.mu.
func (s *Service) fail(a Account) error {
	a.Failures++
	err := ErrInvalid
	if a.Failures >= s.cfg.MaxFailures {
		a.LockedUntil, a.Failures = s.cfg.Now().Add(s.cfg.LockFor), 0
		err = ErrLocked
	}
	_ = s.store.Put(a)
	return err
}

// Session returns the signed-in person for a session token, extending the
// idle window, or false when it is unknown, idle too long or too old.
func (s *Service) Session(tok string) (Session, bool) {
	if tok == "" {
		return Session{}, false
	}
	k := digestOf(tok)
	x, ok, err := s.cfg.Sessions.GetSession(k)
	if err != nil || !ok {
		return Session{}, false // an unreadable store signs no one in
	}
	now := s.cfg.Now()
	ttl, idle := s.cfg.SessionTTL, s.cfg.IdleTTL
	if x.Long {
		ttl, idle = s.cfg.RememberTTL, s.cfg.RememberIdle
	}
	if now.Sub(x.Created) > ttl || now.Sub(x.Last) > idle {
		_ = s.cfg.Sessions.DeleteSession(k)
		return Session{}, false
	}
	// The account decides, every time: a removed member or a moved account has no session.
	a, ok := s.find(x.Email)
	if !ok || !a.TOTPConfirmed || a.ShopID != x.ShopID {
		return Session{}, false
	}
	if now.Sub(x.Last) > time.Minute { // the idle clock moves in minutes, not one write per request
		_ = s.cfg.Sessions.TouchSession(k, now)
	}
	return Session{Email: x.Email, ShopID: x.ShopID, CSRF: x.CSRF, Role: roleOf(a), Fresh: now.Sub(x.Created) < 10*time.Minute}, true
}

// Keep turns a session just opened into a kept one ("keep me signed in on this device"):
// the same token, with the longer limits.
func (s *Service) Keep(tok string) error {
	k := digestOf(tok)
	x, ok, err := s.cfg.Sessions.GetSession(k)
	if err != nil || !ok {
		return ErrExpired
	}
	if x.Long {
		return nil
	}
	x.Long = true
	if err := s.cfg.Sessions.DeleteSession(k); err != nil {
		return err
	}
	return s.cfg.Sessions.PutSession(k, x)
}

// Logout ends a session.
func (s *Service) Logout(tok string) { _ = s.cfg.Sessions.DeleteSession(digestOf(tok)) }

// Allow is a small per-address limit for the sign-in endpoints: n tries per minute.
func (s *Service) Allow(addr string, n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	keep := s.attempts[addr][:0]
	for _, t := range s.attempts[addr] {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	if len(keep) >= n {
		s.attempts[addr] = keep
		return false
	}
	s.attempts[addr] = append(keep, now)
	if len(s.attempts) > 10000 { // forget idle addresses
		for k, v := range s.attempts {
			if len(v) == 0 || now.Sub(v[len(v)-1]) >= time.Minute {
				delete(s.attempts, k)
			}
		}
	}
	return true
}

func (s *Service) startSession(a Account) (Session, string, error) {
	tok, dig := token()
	csrf, _ := token()
	now := s.cfg.Now()
	if err := s.cfg.Sessions.PutSession(dig, SessionRecord{Email: a.Email, ShopID: a.ShopID, CSRF: csrf, Created: now, Last: now}); err != nil {
		return Session{}, "", err
	}
	return Session{Email: a.Email, ShopID: a.ShopID, CSRF: csrf, Role: roleOf(a)}, tok, nil
}

func (s *Service) newChallenge(email, purpose string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newChallengeLocked(email, purpose)
}

func (s *Service) newChallengeLocked(email, purpose string) string {
	tok, dig := token()
	now := s.cfg.Now()
	for k, c := range s.challenges { // forget the expired
		if now.After(c.expires) {
			delete(s.challenges, k)
		}
	}
	s.challenges[dig] = challenge{email: email, purpose: purpose, expires: now.Add(s.cfg.ChallengeTTL)}
	return tok
}

// useChallenge looks a challenge up without spending it (a wrong code must
// not burn it, but it is capped by bumpChallenge).
func (s *Service) useChallenge(tok, purpose string) (string, error) {
	c, err := s.challengeFor(tok, purpose)
	return c.email, err
}

func (s *Service) challengeFor(tok, purpose string) (challenge, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.challenges[digestOf(tok)]
	if !ok || c.purpose != purpose || s.cfg.Now().After(c.expires) {
		return challenge{}, ErrExpired
	}
	return c, nil
}

func (s *Service) bumpChallenge(tok string) { // caller holds s.mu, or calls before taking it
	k := digestOf(tok)
	if c, ok := s.challenges[k]; ok {
		if c.failures++; c.failures >= s.cfg.MaxFailures {
			delete(s.challenges, k)
		} else {
			s.challenges[k] = c
		}
	}
}

func (s *Service) dropChallenge(tok string) { delete(s.challenges, digestOf(tok)) }

const recoveryLen = 10 // characters, without the dash

func newRecoveryCodes(n int) (shown, hashes []string) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // no 0 O 1 I
	for i := 0; i < n; i++ {
		b := make([]byte, recoveryLen)
		if _, err := rand.Read(b); err != nil {
			panic(err)
		}
		for j := range b {
			b[j] = alphabet[int(b[j])%len(alphabet)]
		}
		c := string(b)
		shown = append(shown, c[:5]+"-"+c[5:])
		hashes = append(hashes, digestOf(c))
	}
	return shown, hashes
}

func normRecovery(s string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(s))
}
