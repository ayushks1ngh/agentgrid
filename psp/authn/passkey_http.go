package authn

import "net/http"

func (s *Service) passkeyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /auth/passkey/register/begin", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		opts, err := s.PasskeyRegisterBegin(sess.Email)
		reply(w, err, opts)
	}))
	mux.HandleFunc("POST /auth/passkey/register/finish", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		cd, err1 := b64(in.ClientDataJSON)
		att, err2 := b64(in.AttestationObject)
		if err1 != nil || err2 != nil {
			reply(w, errWebAuthn, nil)
			return
		}
		var err error
		factor := codeKind(in.Code)
		if in.Code == "" && sess.Fresh { // just signed in: that sign-in stands for the code
			err, factor = s.PasskeyRegisterFinishFresh(sess.Email, in.Name, cd, att), "recent_signin"
		} else {
			err = s.PasskeyRegisterFinish(sess.Email, in.Code, in.Name, cd, att)
		}
		s.record(r, sess.Email, "passkey_added", factor, err)
		reply(w, err, map[string]any{"passkeys": s.Passkeys(sess.Email)})
	}))
	mux.HandleFunc("POST /auth/passkey/remove", s.signedIn(func(w http.ResponseWriter, r *http.Request, sess Session, in body) {
		err := s.PasskeyRemove(sess.Email, in.ID, in.Code)
		s.record(r, sess.Email, "passkey_removed", codeKind(in.Code), err)
		reply(w, err, map[string]any{"passkeys": s.Passkeys(sess.Email)})
	}))
	// The code step of a sign-in, answered with a passkey: the token is the one Login or Google gave.
	mux.HandleFunc("POST /auth/passkey/begin", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		opts, err := s.PasskeyBegin(in.Token)
		reply(w, err, opts)
	}))
	mux.HandleFunc("POST /auth/passkey/finish", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		cd, err1 := b64(in.ClientDataJSON)
		ad, err2 := b64(in.AuthenticatorData)
		sig, err3 := b64(in.Signature)
		if err1 != nil || err2 != nil || err3 != nil {
			reply(w, ErrInvalid, nil)
			return
		}
		email, _ := s.useChallenge(in.Token, "mfa")
		sess, tok, err := s.PasskeyFinish(in.Token, in.ID, cd, ad, sig)
		s.record(r, email, "signin", "passkey", err)
		if err != nil {
			reply(w, err, nil)
			return
		}
		s.openSession(w, tok, in.Remember)
		reply(w, nil, map[string]string{"email": sess.Email, "shopId": sess.ShopID, "csrf": sess.CSRF})
	}))
	// One-tap sign-in (ADR-085): the passkey alone, unlocked on the device.
	mux.HandleFunc("POST /auth/passkey/signin/begin", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		tok, opts, err := s.PasskeySignInBegin()
		reply(w, err, map[string]any{"token": tok, "publicKey": opts})
	}))
	mux.HandleFunc("POST /auth/passkey/signin/finish", s.json(func(w http.ResponseWriter, r *http.Request, in body) {
		cd, err1 := b64(in.ClientDataJSON)
		ad, err2 := b64(in.AuthenticatorData)
		sig, err3 := b64(in.Signature)
		if err1 != nil || err2 != nil || err3 != nil {
			reply(w, ErrInvalid, nil)
			return
		}
		email, sess, tok, err := s.PasskeySignInFinish(in.Token, in.ID, cd, ad, sig)
		s.record(r, email, "signin", "passkey_only", err)
		if err != nil {
			reply(w, err, nil)
			return
		}
		s.openSession(w, tok, in.Remember)
		reply(w, nil, map[string]string{"email": sess.Email, "shopId": sess.ShopID, "csrf": sess.CSRF})
	}))
}
