package authn

import (
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"

	"github.com/skip2/go-qrcode"
)

// oidcCookie carries the sign-in's state from the start to the callback. It is
// SameSite=Lax because Google sends the browser back with a top-level GET from
// another site, which a Strict cookie would not survive.
const oidcCookie = "openupi_oidc"

func (s *Service) googleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/google/start", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if !s.Allow(remote(r), 30) {
			http.Redirect(w, r, "/login#"+frag("error", "", "", "locked"), http.StatusSeeOther)
			return
		}
		u, state, err := s.GoogleStart("")
		if err != nil {
			http.Redirect(w, r, "/login#"+frag("error", "", "", "off"), http.StatusSeeOther)
			return
		}
		s.setOIDC(w, state, 600)
		http.Redirect(w, r, u, http.StatusSeeOther)
	})
	// Connecting Google is a change to the account, so it is a POST with the session's CSRF token.
	mux.HandleFunc("POST /auth/google/link", func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.FromRequest(r)
		if !ok {
			reply(w, ErrExpired, nil)
			return
		}
		u, state, err := s.GoogleStart(sess.Email)
		if err != nil {
			reply(w, err, nil)
			return
		}
		s.setOIDC(w, state, 600)
		reply(w, nil, map[string]string{"url": u})
	})
	mux.HandleFunc("GET /auth/google/callback", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		w.Header().Set("Referrer-Policy", "no-referrer") // the URL holds the code
		q := r.URL.Query()
		cookie := ""
		if c, err := r.Cookie(oidcCookie); err == nil {
			cookie = c.Value
		}
		s.setOIDC(w, "", -1)
		_, signedIn := s.FromRequest(r)
		home := "/login#"
		if signedIn {
			home = "/console#"
		}
		if q.Get("error") != "" {
			http.Redirect(w, r, home+frag("error", "", "", "cancelled"), http.StatusSeeOther)
			return
		}
		if !s.Allow(remote(r), 30) {
			http.Redirect(w, r, home+frag("error", "", "", "locked"), http.StatusSeeOther)
			return
		}
		res, err := s.GoogleCallback(r.Context(), q.Get("state"), cookie, q.Get("code"))
		kind := "first_step"
		if res.Next == "link" || signedIn {
			kind = "google_link_started"
		}
		s.record(r, res.Email, kind, "google", err)
		if err != nil {
			http.Redirect(w, r, home+frag("error", "", "", errKey(err)), http.StatusSeeOther)
			return
		}
		dest := "/login#"
		if res.Next == "link" {
			dest = "/console#"
		}
		// The token is good only for the next step, for five minutes, and is in the
		// fragment, which browsers never send to a server; the page removes it at once.
		http.Redirect(w, r, dest+frag(res.Next, res.Token, res.Email, ""), http.StatusSeeOther)
	})
	mux.HandleFunc("POST /auth/google/signup", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		c, _ := s.challengeFor(in.Token, "gsignup")
		e, err := s.GoogleSignup(in.Token, in.ShopID, in.APIKey)
		s.record(r, c.email, "signup", "google", err)
		if err == nil {
			if png, qerr := qrcode.Encode(e.OTPAuth, qrcode.Medium, 220); qerr == nil {
				e.QR = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
			}
		}
		reply(w, err, e)
	}))
	mux.HandleFunc("POST /auth/google/confirm-link", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		err := s.GoogleLink(in.Token, sess.Email, in.Code)
		s.record(r, sess.Email, "google_linked", codeKind(in.Code), err)
		reply(w, err, map[string]bool{"google": true})
	}))
	mux.HandleFunc("POST /auth/google/unlink", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		err := s.GoogleUnlink(sess.Email, in.Code)
		s.record(r, sess.Email, "google_unlinked", codeKind(in.Code), err)
		reply(w, err, map[string]bool{"google": false})
	}))
}

// signedIn is json for a person with a session: the session's CSRF token is required.
func (s *Service) signedIn(h func(http.ResponseWriter, *http.Request, Session, body)) http.HandlerFunc {
	return s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		sess, ok := s.FromRequest(r)
		if !ok {
			reply(w, ErrExpired, nil)
			return
		}
		h(w, r, sess, in)
	})
}

func (s *Service) setOIDC(w http.ResponseWriter, v string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: v, Path: "/auth/google/", MaxAge: maxAge, HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteLaxMode})
}

// frag is the page's instruction after the redirect. Messages are short keys
// the page turns into words, never text from the URL.
func frag(next, tok, email, errKey string) string {
	v := url.Values{"g": {next}}
	if tok != "" {
		v.Set("t", tok)
	}
	if email != "" {
		v.Set("e", email)
	}
	if errKey != "" {
		v.Set("m", errKey)
	}
	return v.Encode()
}

func errKey(err error) string {
	for k, e := range map[string]error{"email_in_use": ErrEmailInUse, "unverified": ErrUnverified, "linked": ErrLinked, "locked": ErrLocked, "expired": ErrExpired, "off": ErrNoGoogle} {
		if errors.Is(err, e) {
			return k
		}
	}
	return "failed"
}

func remote(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
