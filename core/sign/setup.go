package sign

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Setup is a service's signing configuration. A nil *Setup means signing is
// off, and every method then passes traffic through unchanged, so call sites
// need no checks.
type Setup struct {
	Participant string
	Ring        *Ring
	Signer      *Signer
	Window      time.Duration
	RingPath    string
	Reload      time.Duration
}

// FromEnv reads SIGN_PARTICIPANT, SIGN_KEY_ID, SIGN_KEY_FILE, SIGN_KEYRING,
// and optionally SIGN_WINDOW (default 5m) and SIGN_RELOAD (default 30s). With
// none set it returns nil (signing off); with only some set it is an error, so
// a half-configured service cannot start unsigned by accident. It also checks
// that the signing key is the one the ring lists for this participant.
func FromEnv(getenv func(string) string) (*Setup, error) {
	keys := []string{"SIGN_PARTICIPANT", "SIGN_KEY_ID", "SIGN_KEY_FILE", "SIGN_KEYRING"}
	var set, missing []string
	for _, k := range keys {
		if getenv(k) != "" {
			set = append(set, k)
		} else {
			missing = append(missing, k)
		}
	}
	if len(set) == 0 {
		return nil, nil
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("sign: %v are set but %v are not; set all four or none", set, missing)
	}
	s := &Setup{Participant: getenv("SIGN_PARTICIPANT"), RingPath: getenv("SIGN_KEYRING")}
	var err error
	if s.Window, err = duration(getenv("SIGN_WINDOW"), DefaultWindow); err != nil {
		return nil, fmt.Errorf("SIGN_WINDOW: %w", err)
	}
	if s.Reload, err = duration(getenv("SIGN_RELOAD"), 30*time.Second); err != nil {
		return nil, fmt.Errorf("SIGN_RELOAD: %w", err)
	}
	if s.Ring, err = LoadRing(s.RingPath); err != nil {
		return nil, fmt.Errorf("SIGN_KEYRING: %w", err)
	}
	if s.Signer, err = LoadSigner(getenv("SIGN_KEY_ID"), getenv("SIGN_KEY_FILE")); err != nil {
		return nil, fmt.Errorf("SIGN_KEY_FILE: %w", err)
	}
	e, ok := s.Ring.Lookup(s.Signer.KeyID)
	switch {
	case !ok:
		return nil, fmt.Errorf("sign: key %q is not in the key ring", s.Signer.KeyID)
	case e.Participant != s.Participant:
		return nil, fmt.Errorf("sign: key %q belongs to %q in the ring, not %q", s.Signer.KeyID, e.Participant, s.Participant)
	case !e.Key.Equal(s.Signer.Key.Public().(ed25519.PublicKey)):
		return nil, errors.New("sign: the private key file does not match the public key in the ring")
	}
	return s, nil
}

func duration(v string, def time.Duration) (time.Duration, error) {
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q is not a positive duration", v)
	}
	return d, nil
}

// On reports whether signing is configured.
func (s *Setup) On() bool { return s != nil }

// ID is the participant id to put in message headers, or def when signing is off.
func (s *Setup) ID(def string) string {
	if s == nil {
		return def
	}
	return s.Participant
}

// Handler wraps a server's handler: signed `/openupi.` calls are verified and
// answered with signed replies.
func (s *Setup) Handler(next http.Handler, onReject func(*http.Request, Reason)) http.Handler {
	if s == nil {
		return next
	}
	return (&Server{Ring: s.Ring, Signer: s.Signer, Window: s.Window, OnReject: onReject}).Middleware(next)
}

// Transport wraps a client transport. peer, if set, is the one participant
// whose replies are accepted; role does the same for a role.
func (s *Setup) Transport(base http.RoundTripper, peer, role string) http.RoundTripper {
	if s == nil {
		return base
	}
	return &Transport{Base: base, Signer: s.Signer, Ring: s.Ring, ExpectPeer: peer, ExpectRole: role, Window: s.Window}
}

// Client is an http.Client over Transport; with signing off it is the default client.
func (s *Setup) Client(peer, role string) *http.Client {
	if s == nil {
		return http.DefaultClient
	}
	return &http.Client{Transport: s.Transport(http.DefaultTransport, peer, role)}
}

// Watch re-reads the key ring every Reload until ctx ends. A bad file keeps the
// ring in force and is reported once per distinct error.
func (s *Setup) Watch(ctx context.Context, report func(error)) {
	if s == nil || s.Reload <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(s.Reload)
		defer t.Stop()
		var last string
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.Ring.Reload(s.RingPath); err != nil {
					if err.Error() != last && report != nil {
						report(err)
					}
					last = err.Error()
				} else {
					last = ""
				}
			}
		}
	}()
}
