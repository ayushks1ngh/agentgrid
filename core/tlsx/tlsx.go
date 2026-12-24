// Package tlsx is mutual TLS between participants (ADR-023): every service has
// a certificate from one internal CA, and a call to `/openupi.` needs a client
// certificate from that CA. Signatures (core/sign) sit on top and give each
// message its own authenticity; TLS gives the channel its confidentiality, which
// matters because a PIN block travels in these messages.
package tlsx

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// PathPrefix is the set of calls that need a client certificate. Other paths
// (health checks, a web page) stay reachable without one.
const PathPrefix = "/openupi."

// Setup is a service's TLS configuration. A nil *Setup means TLS is off and
// every method passes things through, so call sites need no checks.
type Setup struct {
	certFile, keyFile string
	pool              *x509.CertPool

	mu     sync.Mutex
	cert   *tls.Certificate
	mod    [2]time.Time
	lastCk time.Time
}

// FromEnv reads TLS_CERT_FILE, TLS_KEY_FILE and TLS_CA_FILE. With none set it
// returns nil (TLS off); with only some set it is an error, so a service cannot
// start in clear text by a typo.
func FromEnv(getenv func(string) string) (*Setup, error) {
	keys := []string{"TLS_CERT_FILE", "TLS_KEY_FILE", "TLS_CA_FILE"}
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
		return nil, fmt.Errorf("tls: %v are set but %v are not; set all three or none", set, missing)
	}
	return New(getenv("TLS_CERT_FILE"), getenv("TLS_KEY_FILE"), getenv("TLS_CA_FILE"))
}

// New loads the certificate and the CA and checks that they belong together.
func New(certFile, keyFile, caFile string) (*Setup, error) {
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("tls: CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("tls: the CA file holds no certificate")
	}
	s := &Setup{certFile: certFile, keyFile: keyFile, pool: pool}
	if _, err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// load reads the key pair again if either file changed, so a renewed
// certificate is used without a restart.
func (s *Setup) load() (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cert != nil && time.Since(s.lastCk) < time.Second {
		return s.cert, nil
	}
	s.lastCk = time.Now()
	var mod [2]time.Time
	for i, f := range []string{s.certFile, s.keyFile} {
		st, err := os.Stat(f)
		if err != nil {
			if s.cert != nil {
				return s.cert, nil // keep serving the loaded certificate
			}
			return nil, fmt.Errorf("tls: %w", err)
		}
		mod[i] = st.ModTime()
	}
	if s.cert != nil && mod == s.mod {
		return s.cert, nil
	}
	c, err := tls.LoadX509KeyPair(s.certFile, s.keyFile)
	if err != nil {
		if s.cert != nil {
			return s.cert, nil // a half-written renewal must not take the service down
		}
		return nil, fmt.Errorf("tls: %w", err)
	}
	s.cert, s.mod = &c, mod
	return s.cert, nil
}

// On reports whether TLS is configured.
func (s *Setup) On() bool { return s != nil }

// ServerConfig asks for a client certificate and verifies it if one is given;
// RequireClientCert then insists on one for `/openupi.` calls.
func (s *Setup) ServerConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return s.load() },
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      s.pool,
	}
}

// ClientConfig presents this service's certificate and trusts only the CA.
func (s *Setup) ClientConfig() *tls.Config {
	return &tls.Config{
		MinVersion:           tls.VersionTLS12,
		RootCAs:              s.pool,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return s.load() },
	}
}

// RequireClientCert refuses a `/openupi.` call that did not present a client
// certificate verified against the CA. With TLS off (nil) it passes calls through.
func (s *Setup) RequireClientCert(next http.Handler) http.Handler {
	if s == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, PathPrefix) && (r.TLS == nil || len(r.TLS.VerifiedChains) == 0) {
			http.Error(w, "a client certificate is required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Transport is a client transport for calls to peers over TLS; with TLS off it
// is http.DefaultTransport.
func (s *Setup) Transport() http.RoundTripper {
	if s == nil {
		return http.DefaultTransport
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = s.ClientConfig()
	return t
}

// Serve runs srv over TLS when configured, in clear text otherwise.
func (s *Setup) Serve(srv *http.Server) error {
	if s == nil {
		return srv.ListenAndServe()
	}
	srv.TLSConfig = s.ServerConfig()
	srv.Handler = s.RequireClientCert(srv.Handler)
	return srv.ListenAndServeTLS("", "")
}
