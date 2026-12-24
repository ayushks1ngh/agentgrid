package authn

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/skip2/go-qrcode"
	"net/http"
	"net/url"
	"strings"
)

// CookieName is the session cookie: HttpOnly, SameSite=Strict, Secure over HTTPS.
const CookieName = "openupi_session"

// Routes registers /auth/* on mux. Every POST must be JSON and, when the
// browser names an origin, from this site; the cookie is SameSite=Strict, and
// signing out and the console's own calls also need the session's CSRF token.
func (s *Service) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /auth/signup", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		e, err := s.Signup(in.Email, in.Password, in.ShopID, in.APIKey)
		s.record(r, in.Email, "signup", "password", err)
		if err == nil {
			if png, qerr := qrcode.Encode(e.OTPAuth, qrcode.Medium, 220); qerr == nil {
				e.QR = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
			}
		}
		reply(w, err, e)
	}))
	mux.HandleFunc("POST /auth/enrol", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		email, _ := s.useChallenge(in.Token, "enrol")
		rec, sess, tok, err := s.Confirm(in.Token, in.Code)
		s.record(r, email, "enrolled", "code", err)
		if err != nil {
			reply(w, err, nil)
			return
		}
		s.openSession(w, tok, in.Remember)
		if s.MailEnabled() {
			go func() { _ = s.SendVerification(sess.Email) }() // the reply does not wait for the mail server
		}
		reply(w, nil, map[string]any{"recoveryCodes": rec, "email": sess.Email, "shopId": sess.ShopID, "csrf": sess.CSRF})
	}))
	mux.HandleFunc("POST /auth/login", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		tok, err := s.Login(in.Email, in.Password)
		s.record(r, in.Email, "first_step", "password", err)
		reply(w, err, map[string]string{"challenge": tok})
	}))
	mux.HandleFunc("POST /auth/verify", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		email, _ := s.useChallenge(in.Token, "mfa")
		sess, tok, err := s.Verify(in.Token, in.Code)
		s.record(r, email, "signin", codeKind(in.Code), err)
		if err != nil {
			reply(w, err, nil)
			return
		}
		s.openSession(w, tok, in.Remember)
		reply(w, nil, map[string]string{"email": sess.Email, "shopId": sess.ShopID, "csrf": sess.CSRF})
	}))
	mux.HandleFunc("POST /auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if sess, ok := s.FromRequest(r); ok {
			c, _ := r.Cookie(CookieName)
			s.Logout(c.Value)
			s.record(r, sess.Email, "signout", "", nil)
		}
		http.SetCookie(w, &http.Cookie{Name: CookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteStrictMode})
		reply(w, nil, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /auth/me", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		sess, ok := s.FromRequest(r)
		if !ok {
			reply(w, ErrExpired, nil)
			return
		}
		g, p := s.AccountInfo(sess.Email)
		reply(w, nil, map[string]any{"email": sess.Email, "shopId": sess.ShopID, "csrf": sess.CSRF, "role": sess.Role, "google": g, "password": p, "googleAvailable": s.GoogleEnabled(),
			"passkeys": s.Passkeys(sess.Email), "passkeysAvailable": s.PasskeysEnabled(), "emailVerified": s.EmailState(sess.Email), "mailAvailable": s.MailEnabled(), "profile": s.ProfileOf(sess.Email)})
	})
	mux.HandleFunc("GET /auth/options", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, map[string]bool{"google": s.GoogleEnabled(), "passkeys": s.PasskeysEnabled(), "mail": s.MailEnabled(), "selfServe": s.cfg.NewShop != nil})
	})
	mux.HandleFunc("GET /auth/activity", func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.FromRequest(r)
		if !ok {
			reply(w, ErrExpired, nil)
			return
		}
		reply(w, nil, map[string]any{"events": s.cfg.Audit.ForAccount(sess.Email, 30)})
	})
	mux.HandleFunc("POST /auth/profile", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		p, err := s.SetProfile(sess.Email, Profile{Name: in.Name, Lang: in.Lang, Use: in.Use, Agent: in.Agent, Business: in.Business})
		if err != nil && !errors.Is(err, ErrExpired) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		reply(w, err, p)
	}))
	s.googleRoutes(mux)
	s.passkeyRoutes(mux)
	s.recoveryRoutes(mux)
	s.teamRoutes(mux)
	s.accountRoutes(mux)
}

// RecentEvents is every account's latest sign-in events, for operators.
func (s *Service) RecentEvents(n int) []Event { return s.cfg.Audit.Recent(n) }

// record notes a sign-in event. A wrong answer is "signin_failed" whatever the
// step, and one that locked the account is "locked".
func (s *Service) record(r *http.Request, email, kind, factor string, err error) {
	switch {
	case errors.Is(err, ErrLocked):
		kind = "locked"
	case err != nil && (kind == "first_step" || kind == "signin"):
		kind = "signin_failed"
	}
	s.cfg.Audit.Record(Event{At: s.cfg.Now(), Email: email, Kind: kind, Factor: factor, Addr: remote(r), Agent: Agent(r.UserAgent()), OK: err == nil})
}

// codeKind says which kind of code a person typed, without keeping it.
func codeKind(code string) string {
	if len(strings.TrimSpace(code)) == 6 {
		return "code"
	}
	return "recovery"
}

type body struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Current  string `json:"current"` // the current password, to change it (ADR-098)
	ShopID   string `json:"shopId"`
	Role     string `json:"role"`
	APIKey   string `json:"apiKey"`
	Token    string `json:"token"`
	Code     string `json:"code"`
	Remember bool   `json:"remember"` // keep me signed in on this device (ADR-085)
	// the welcome answers (ADR-086)
	Lang     string `json:"lang"`
	Use      string `json:"use"`
	Agent    string `json:"agent"`
	Business string `json:"business"`
	// passkeys
	ID                string `json:"id"`
	Name              string `json:"name"`
	ClientDataJSON    string `json:"clientDataJSON"`
	AttestationObject string `json:"attestationObject"`
	AuthenticatorData string `json:"authenticatorData"`
	Signature         string `json:"signature"`
}

func (s *Service) json(h func(http.ResponseWriter, *http.Request, body)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if !sameSite(r) || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, `{"error":"send JSON from this site"}`, http.StatusForbidden)
			return
		}
		if !s.Allow(remote(r), 30) {
			w.Header().Set("Retry-After", "60")
			reply(w, ErrLocked, nil)
			return
		}
		var in body
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			http.Error(w, `{"error":"that request could not be read"}`, http.StatusBadRequest)
			return
		}
		h(w, r, in)
	}
}

// FromRequest returns the signed-in person from the cookie. For a change
// (anything but GET, HEAD) the session's CSRF token must also be sent as
// X-CSRF, and the request must come from this site.
func (s *Service) FromRequest(r *http.Request) (Session, bool) {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return Session{}, false
	}
	sess, ok := s.Session(c.Value)
	if !ok {
		return Session{}, false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if !sameSite(r) || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF")), []byte(sess.CSRF)) != 1 {
			return Session{}, false
		}
	}
	return sess, true
}

func (s *Service) setCookie(w http.ResponseWriter, tok string) {
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: tok, Path: "/", MaxAge: int(s.cfg.SessionTTL.Seconds()), HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteStrictMode})
}

// openSession sets the cookie for a session just opened. Kept, it lasts as long
// as the kept session can (the server still decides, on every request).
func (s *Service) openSession(w http.ResponseWriter, tok string, keep bool) {
	if keep && s.Keep(tok) == nil {
		http.SetCookie(w, &http.Cookie{Name: CookieName, Value: tok, Path: "/", MaxAge: int(s.cfg.RememberTTL.Seconds()), HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteStrictMode})
		return
	}
	s.setCookie(w, tok)
}

// sameSite refuses a request whose Origin names another site. A request
// without an Origin (not a browser form or fetch) passes; the cookie flag
// covers the browsers that matter.
func sameSite(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
}

func reply(w http.ResponseWriter, err error, v any) {
	noStore(w)
	switch {
	case err == nil:
		_ = json.NewEncoder(w).Encode(v)
		return
	case errors.Is(err, ErrLocked):
		w.WriteHeader(http.StatusTooManyRequests)
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrExpired):
		w.WriteHeader(http.StatusUnauthorized)
	case errors.Is(err, ErrShop):
		w.WriteHeader(http.StatusForbidden)
	default: // a rule the person can fix, such as a short password
		w.WriteHeader(http.StatusBadRequest)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "expired": errors.Is(err, ErrExpired)})
}
