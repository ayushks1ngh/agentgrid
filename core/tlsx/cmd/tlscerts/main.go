// Command tlscerts makes a development CA and one certificate per service for
// mutual TLS (ADR-023). Development only: the certificates last a year. The CA
// key is thrown away once the certificates are issued, so nothing more can be
// issued from this directory. Production certificates come from the platform's PKI.
//
//	tlscerts -dir certs switch=switch,localhost bank-a=bank-a psp-alpha=psp-alpha,localhost
//
// Each name=host,host... gets <name>.crt and <name>.key (valid as server and
// client, with those names and 127.0.0.1 as subject alternative names). ca.crt is
// the file every service trusts.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	dir := flag.String("dir", "certs", "output directory")
	days := flag.Int("days", 365, "validity of service certificates")
	devReadable := flag.Bool("dev-readable", false, "DEVELOPMENT ONLY: make private keys world-readable so a non-root container can read a mounted key")
	flag.Parse()
	if err := run(*dir, *days, *devReadable, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "tlscerts:", err)
		os.Exit(1)
	}
}

func run(dir string, days int, readable bool, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("name services as name=host,host (for example switch=switch,localhost)")
	}
	dm, km := os.FileMode(0o700), os.FileMode(0o600)
	if readable {
		dm, km = 0o755, 0o644
	}
	if err := os.MkdirAll(dir, dm); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "ca.crt")); err == nil {
		return fmt.Errorf("%s/ca.crt exists; remove the directory to start over", dir)
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "OpenUPI development CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(0, 0, days+30),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	ca, _ := x509.ParseCertificate(caDER)
	if err := writePEM(filepath.Join(dir, "ca.crt"), "CERTIFICATE", caDER, 0o644); err != nil {
		return err
	}
	for _, a := range args {
		name, hosts, _ := strings.Cut(a, "=")
		if name == "" {
			return fmt.Errorf("%q: want name=host,host", a)
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		t := &x509.Certificate{
			SerialNumber: serial(), Subject: pkix.Name{CommonName: name},
			NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(0, 0, days),
			KeyUsage:    x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		}
		t.DNSNames = append(t.DNSNames, name)
		for _, h := range strings.Split(hosts, ",") {
			if h = strings.TrimSpace(h); h != "" && h != name {
				t.DNSNames = append(t.DNSNames, h)
			}
		}
		der, err := x509.CreateCertificate(rand.Reader, t, ca, &key.PublicKey, caKey)
		if err != nil {
			return err
		}
		kb, _ := x509.MarshalECPrivateKey(key)
		if err := writePEM(filepath.Join(dir, name+".crt"), "CERTIFICATE", der, 0o644); err != nil {
			return err
		}
		if err := writePEM(filepath.Join(dir, name+".key"), "EC PRIVATE KEY", kb, km); err != nil {
			return err
		}
	}
	fmt.Println("wrote", dir)
	return nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}

func writePEM(path, typ string, der []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}
