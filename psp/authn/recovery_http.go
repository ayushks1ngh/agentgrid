package authn

import (
	"errors"
	"net/http"
)

func (s *Service) recoveryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /auth/email/send", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		reply(w, s.SendVerification(sess.Email), map[string]bool{"sent": true})
	}))
	mux.HandleFunc("POST /auth/email/verify", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		email, _, _ := parseLink(in.Token)
		err := s.VerifyEmail(in.Token)
		s.record(r, email, "email_verified", "link", err)
		reply(w, err, map[string]bool{"verified": true})
	}))
	// The same answer whether or not the account exists, is confirmed, or was just mailed.
	mux.HandleFunc("POST /auth/password/forgot", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		err := s.ForgotPassword(in.Email)
		if errors.Is(err, ErrNoMail) {
			reply(w, err, nil)
			return
		}
		s.record(r, in.Email, "password_reset_requested", "email", nil)
		reply(w, nil, map[string]string{"message": "If that account exists and its email is confirmed, a link is on its way. It works for 30 minutes."})
	}))
	mux.HandleFunc("POST /auth/password/reset", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		email, _, _ := parseLink(in.Token)
		err := s.ResetPassword(in.Token, in.Password, in.Code)
		s.record(r, email, "password_reset", codeKind(in.Code), err)
		reply(w, err, map[string]bool{"reset": true})
	}))
}
