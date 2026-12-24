package connectsign

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"connectrpc.com/connect"
	"github.com/ayushks1ngh/npci/core/sign"
	"github.com/ayushks1ngh/npci/core/tlsx"
	"github.com/ayushks1ngh/npci/core/trace"
)

// Service is what a binary needs from signing: the setup (nil when off), the
// handler options for its Connect services, and a wrapper for its server.
type Service struct {
	*sign.Setup
	TLS *tlsx.Setup
	// Tracer is nil when tracing is off (TRACE_EXPORTER unset); a nil tracer is a no-op.
	Tracer     *trace.Tracer
	closeTrace func()
	log        *slog.Logger
}

// Close flushes the trace exporters. Call it on the way out; it is safe on nil.
func (s *Service) Close() {
	if s != nil && s.closeTrace != nil {
		s.closeTrace()
	}
}

// FromEnv reads the SIGN_* settings (see sign.FromEnv). id is the participant
// id the service already uses in its message headers; with signing on they must
// match, so a misconfigured service stops at start instead of failing every
// call. Signing off is logged as a warning, never silently.
func FromEnv(ctx context.Context, log *slog.Logger, id string) (*Service, error) {
	name := id
	if name == "" {
		name = "openupi-cli"
	}
	tr, closeTrace, err := trace.FromEnv(os.Getenv, name, log)
	if err != nil {
		return nil, err
	}
	t, err := tlsx.FromEnv(os.Getenv)
	if err != nil {
		closeTrace()
		return nil, err
	}
	if t == nil {
		log.Warn("mutual TLS is OFF: calls between participants travel in clear text (set TLS_CERT_FILE, TLS_KEY_FILE and TLS_CA_FILE)")
	} else {
		log.Info("mutual TLS on")
	}
	s, err := sign.FromEnv(os.Getenv)
	if err != nil {
		closeTrace()
		return nil, err
	}
	if s == nil {
		log.Warn("message signing is OFF: calls between participants are not authenticated (set SIGN_PARTICIPANT, SIGN_KEY_ID, SIGN_KEY_FILE and SIGN_KEYRING)")
		return &Service{TLS: t, Tracer: tr, closeTrace: closeTrace, log: log}, nil
	}
	if id != "" && s.Participant != id {
		closeTrace()
		return nil, fmt.Errorf("sign: SIGN_PARTICIPANT is %q but this service's id is %q; they must be the same", s.Participant, id)
	}
	s.Watch(ctx, func(err error) {
		log.Error("key ring reload failed; the old ring stays in force", "error", err.Error())
	})
	log.Info("message signing on", "participant", s.Participant, "key", s.Signer.KeyID, "keys in ring", s.Ring.Keys(), "window", s.Window.String())
	return &Service{Setup: s, TLS: t, Tracer: tr, closeTrace: closeTrace, log: log}, nil
}

// HandlerOptions binds the header's participant to the signing key.
func (s *Service) HandlerOptions() []connect.HandlerOption {
	var in []connect.Interceptor
	if s != nil && s.Tracer.On() {
		in = append(in, TraceHeader())
	}
	if s != nil && s.Setup != nil {
		in = append(in, BindParticipant())
	}
	if len(in) == 0 {
		return nil
	}
	return []connect.HandlerOption{connect.WithInterceptors(in...)}
}

// Wrap puts verification and reply signing in front of a server's handler.
// Tracing, when on, is outermost so refused calls are traced too.
func (s *Service) Wrap(next http.Handler) http.Handler {
	if s == nil {
		return next
	}
	if s.Setup != nil {
		next = s.Setup.Handler(next, func(r *http.Request, why sign.Reason) {
			s.log.Warn("refused a call", "reason", string(why), "path", r.URL.Path, "remote", r.RemoteAddr)
		})
	}
	return s.Tracer.Handler(next)
}

// ID is the participant id for headers: the signing identity, or def when off.
func (s *Service) ID(def string) string {
	if s == nil || s.Setup == nil {
		return def
	}
	return s.Participant
}

// Client returns an http.Client for calls to peer (an exact participant) or
// role: over mutual TLS when configured, signing and verifying when configured.
// With both off it is the default client.
func (s *Service) Client(peer, role string) *http.Client {
	if s == nil || (s.Setup == nil && s.TLS == nil && !s.Tracer.On()) {
		return http.DefaultClient
	}
	return &http.Client{Transport: s.RoundTripper(nil, peer, role)}
}

// RoundTripper wraps base (nil for the default) with TLS and signing as configured.
func (s *Service) RoundTripper(base *http.Transport, peer, role string) http.RoundTripper {
	var rt http.RoundTripper = http.DefaultTransport
	if base != nil {
		rt = base
	}
	if s != nil && s.TLS != nil {
		if base == nil {
			rt = s.TLS.Transport()
		} else {
			base.TLSClientConfig = s.TLS.ClientConfig()
		}
	}
	if s == nil {
		return rt
	}
	return s.Tracer.Transport(s.Setup.Transport(rt, peer, role))
}

// Serve runs srv: over mutual TLS when configured (a `/openupi.` call then needs
// a client certificate), in clear text otherwise.
func (s *Service) Serve(srv *http.Server) error {
	if s == nil {
		return srv.ListenAndServe()
	}
	return s.TLS.Serve(srv)
}
