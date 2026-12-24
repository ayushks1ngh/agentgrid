package tlsx_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/core/tlsx"
)

func certs(t *testing.T, args ...string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(t.TempDir(), "certs")
	cmd := exec.Command("go", append([]string{"run", "./cmd/tlscerts", "-dir", dir}, args...)...)
	cmd.Dir = filepath.Dir(file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return dir
}

func setup(t *testing.T, dir, name string) *tlsx.Setup {
	t.Helper()
	s, err := tlsx.New(filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key"), filepath.Join(dir, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// server starts an HTTPS server with the setup's config and the per-path rule.
func server(t *testing.T, s *tlsx.Setup) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello "+r.URL.Path) })
	srv := httptest.NewUnstartedServer(s.RequireClientCert(mux))
	// Not StartTLS: it would put httptest's own certificate in front of ours.
	srv.Listener = tls.NewListener(srv.Listener, s.ServerConfig())
	srv.Start()
	srv.URL = "https://" + srv.Listener.Addr().String()
	t.Cleanup(srv.Close)
	return srv
}

func get(c *http.Client, url string) (int, string, error) {
	resp, err := c.Get(url)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

func TestMutualTLS(t *testing.T) {
	dir := certs(t, "switch=localhost", "psp-alpha=localhost")
	srv := server(t, setup(t, dir, "switch"))
	psp := &http.Client{Transport: setup(t, dir, "psp-alpha").Transport()}

	if code, body, err := get(psp, srv.URL+"/openupi.v1.SwitchService/Pay"); err != nil || code != 200 || body != "hello /openupi.v1.SwitchService/Pay" {
		t.Fatalf("%d %q %v", code, body, err)
	}
}

func TestPerPathClientCertificate(t *testing.T) {
	dir := certs(t, "switch=localhost")
	ca := setup(t, dir, "switch")
	srv := server(t, ca)

	// A browser-like client: trusts the CA, has no certificate of its own.
	pool := ca.ClientConfig().RootCAs
	anon := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	if code, _, err := get(anon, srv.URL+"/healthz"); err != nil || code != 200 {
		t.Fatalf("a page outside /openupi. must not need a certificate: %d %v", code, err)
	}
	if code, _, err := get(anon, srv.URL+"/openupi.v1.SwitchService/Pay"); err != nil || code != 401 {
		t.Fatalf("a call without a client certificate: %d %v", code, err)
	}
}

func TestStrangersAreRefused(t *testing.T) {
	dir := certs(t, "switch=localhost", "psp-alpha=localhost")
	other := certs(t, "intruder=localhost") // a different CA
	srv := server(t, setup(t, dir, "switch"))

	// A client whose certificate comes from another CA: refused at the handshake.
	intruder, err := tlsx.New(filepath.Join(other, "intruder.crt"), filepath.Join(other, "intruder.key"), filepath.Join(dir, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := get(&http.Client{Transport: intruder.Transport()}, srv.URL+"/openupi.v1.SwitchService/Pay"); err == nil {
		t.Fatal("a certificate from another CA was accepted")
	}
	// A server whose certificate comes from another CA: the client will not talk to it.
	fake := server(t, mustNew(t, filepath.Join(other, "intruder.crt"), filepath.Join(other, "intruder.key"), filepath.Join(other, "ca.crt")))
	if _, _, err := get(&http.Client{Transport: setup(t, dir, "psp-alpha").Transport()}, fake.URL+"/openupi.v1.SwitchService/Pay"); err == nil {
		t.Fatal("a server with a certificate from another CA was trusted")
	}
}

func mustNew(t *testing.T, c, k, ca string) *tlsx.Setup {
	t.Helper()
	s, err := tlsx.New(c, k, ca)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWrongNameAndExpiredCertificate(t *testing.T) {
	dir := certs(t, "switch=other-host", "psp-alpha=localhost")
	srv := server(t, setup(t, dir, "switch")) // certificate names other-host, not 127.0.0.1/localhost
	if _, _, err := get(&http.Client{Transport: setup(t, dir, "psp-alpha").Transport()}, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)+"/x"); err == nil {
		t.Fatal("a certificate for another host name was accepted")
	}

	_, file, _, _ := runtime.Caller(0)
	expired := filepath.Join(t.TempDir(), "e")
	cmd := exec.Command("go", "run", "./cmd/tlscerts", "-dir", expired, "-days", "-2", "switch=localhost")
	cmd.Dir = filepath.Dir(file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	srv2 := server(t, mustNew(t, filepath.Join(expired, "switch.crt"), filepath.Join(expired, "switch.key"), filepath.Join(expired, "ca.crt")))
	c := &http.Client{Transport: mustNew(t, filepath.Join(expired, "switch.crt"), filepath.Join(expired, "switch.key"), filepath.Join(expired, "ca.crt")).Transport()}
	if _, _, err := get(c, srv2.URL+"/x"); err == nil {
		t.Fatal("an expired certificate was accepted")
	}
}

func TestOldTLSIsRefused(t *testing.T) {
	dir := certs(t, "switch=localhost")
	s := setup(t, dir, "switch")
	srv := server(t, s)
	cfg := s.ClientConfig()
	cfg.MinVersion, cfg.MaxVersion = tls.VersionTLS10, tls.VersionTLS11 // the client really tries; the server must be the one to refuse
	if _, _, err := get(&http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}, srv.URL+"/x"); err == nil {
		t.Fatal("TLS 1.1 was accepted")
	}
}

// A tiny CA of the test's own, because the tool discards its CA key.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	cert, _ := x509.ParseCertificate(der)
	return &testCA{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue writes name.crt and name.key under dir for a certificate with the given serial.
func (c *testCA) issue(t *testing.T, dir, name string, serial int64, mtime time.Time) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	for f, b := range map[string][]byte{name + ".crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), name + ".key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})} {
		p := filepath.Join(dir, f)
		os.WriteFile(p, b, 0o600)
		os.Chtimes(p, mtime, mtime)
	}
}

func TestRenewedCertificateIsPickedUpWithoutARestart(t *testing.T) {
	ca := newTestCA(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ca.crt"), ca.pem, 0o644)
	ca.issue(t, dir, "switch", 111, time.Now().Add(-time.Minute))
	s := setup(t, dir, "switch")
	srv := server(t, s)
	serial := func() string {
		conn, err := tls.Dial("tcp", strings.TrimPrefix(srv.URL, "https://"), &tls.Config{RootCAs: s.ClientConfig().RootCAs, ServerName: "localhost"})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		return conn.ConnectionState().PeerCertificates[0].SerialNumber.String()
	}
	if got := serial(); got != "111" {
		t.Fatalf("serial %s", got)
	}
	// Renew in place: same CA, new key pair, written over the old files.
	time.Sleep(1100 * time.Millisecond) // the file check is rate limited to once a second
	ca.issue(t, dir, "switch", 222, time.Now())
	if got := serial(); got != "222" {
		t.Fatalf("the old certificate is still served after the files changed: %s", got)
	}
	// A half-written renewal must not take the service down: it keeps the loaded certificate.
	time.Sleep(1100 * time.Millisecond)
	os.WriteFile(filepath.Join(dir, "switch.key"), []byte("garbage"), 0o600)
	os.Chtimes(filepath.Join(dir, "switch.key"), time.Now().Add(time.Minute), time.Now().Add(time.Minute))
	if got := serial(); got != "222" {
		t.Fatalf("a bad renewal replaced a good certificate: %s", got)
	}
}

func TestFromEnv(t *testing.T) {
	dir := certs(t, "switch=localhost")
	good := map[string]string{"TLS_CERT_FILE": filepath.Join(dir, "switch.crt"), "TLS_KEY_FILE": filepath.Join(dir, "switch.key"), "TLS_CA_FILE": filepath.Join(dir, "ca.crt")}
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if s, err := tlsx.FromEnv(get(good)); err != nil || !s.On() {
		t.Fatalf("%v %v", s, err)
	}
	if s, err := tlsx.FromEnv(get(nil)); s != nil || err != nil {
		t.Fatal("none set must mean TLS off")
	}
	for name, m := range map[string]map[string]string{
		"only a certificate":  {"TLS_CERT_FILE": good["TLS_CERT_FILE"]},
		"no key":              {"TLS_CERT_FILE": good["TLS_CERT_FILE"], "TLS_CA_FILE": good["TLS_CA_FILE"]},
		"missing file":        {"TLS_CERT_FILE": "/nope", "TLS_KEY_FILE": good["TLS_KEY_FILE"], "TLS_CA_FILE": good["TLS_CA_FILE"]},
		"key of another cert": {"TLS_CERT_FILE": good["TLS_CERT_FILE"], "TLS_KEY_FILE": filepath.Join(certs(t, "x=localhost"), "x.key"), "TLS_CA_FILE": good["TLS_CA_FILE"]},
		"CA is not a CA file": {"TLS_CERT_FILE": good["TLS_CERT_FILE"], "TLS_KEY_FILE": good["TLS_KEY_FILE"], "TLS_CA_FILE": good["TLS_KEY_FILE"]},
	} {
		if _, err := tlsx.FromEnv(get(m)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// A nil setup is safe to use.
	var off *tlsx.Setup
	if off.On() || off.Transport() != http.DefaultTransport {
		t.Fatal("nil setup")
	}
	h := http.NewServeMux()
	if off.RequireClientCert(h) == nil {
		t.Fatal("nil setup must pass the handler through")
	}
}
