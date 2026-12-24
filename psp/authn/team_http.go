package authn

import (
	"encoding/base64"
	"net/http"

	"github.com/skip2/go-qrcode"
)

func (s *Service) teamRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/team", func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.FromRequest(r)
		if !ok {
			reply(w, ErrExpired, nil)
			return
		}
		team, err := s.Team(sess.ShopID)
		reply(w, err, map[string]any{"members": team, "you": sess.Email, "role": sess.Role})
	})
	mux.HandleFunc("POST /auth/team/invite", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		tok, err := s.Invite(sess, in.Email, in.Role)
		s.record(r, sess.Email, "team_invited", in.Role+":"+normEmail(in.Email), err)
		if err != nil {
			reply(w, err, nil)
			return
		}
		link := s.cfg.BaseURL + "/login#invite=" + tok
		mailed := false
		if s.MailEnabled() {
			mailed = s.send(normEmail(in.Email), "You are invited to a shop on "+s.cfg.Issuer,
				sess.Email+" invited you to their shop as "+in.Role+". To join, open:\n\n"+link+
					"\n\nYou will choose a password and set up an authenticator app. The invite works for 7 days, once.") == nil
		}
		// The inviter sees the link too, to pass on another way when there is no mail.
		reply(w, nil, map[string]any{"link": link, "token": tok, "mailed": mailed})
	}))
	mux.HandleFunc("POST /auth/team/role", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		err := s.SetRole(sess, in.Email, in.Role)
		s.record(r, sess.Email, "team_role_changed", in.Role+":"+normEmail(in.Email), err)
		reply(w, err, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /auth/team/remove", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		err := s.RemoveMember(sess, in.Email)
		s.record(r, sess.Email, "team_removed", normEmail(in.Email), err)
		reply(w, err, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /auth/invite/accept", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		email, _, _ := parseLink(in.Token)
		e, err := s.AcceptInvite(in.Token, in.Password)
		s.record(r, email, "invite_accepted", "password", err)
		if err == nil {
			if png, qerr := qrcode.Encode(e.OTPAuth, qrcode.Medium, 220); qerr == nil {
				e.QR = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
			}
		}
		reply(w, err, e)
	}))
}
