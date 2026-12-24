package app

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"syscall"
	"time"
)

// Third-party apps' webhooks go to addresses a developer chose (ADR-071), so the gateway
// must not become a way into the operator's own network (ADR-078). Their deliveries refuse
// loopback, private, link-local and other non-public addresses, checked on the address
// actually dialled, so a DNS name that later points inside is refused too. The shop's own
// webhook address is the operator's configuration and is not limited here.

var errPrivateAddress = errors.New("the address is not on the public internet")

func publicIP(ip net.IP) bool {
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.Equal(net.IPv4bcast) || isCGNAT(ip))
}

// AppHookClient is the guarded client apps' webhooks use, for tests.
func AppHookClient() *http.Client { return appHookClient(http.DefaultClient, false) }

// PublicIP is publicIP for tests.
func PublicIP(ip net.IP) bool { return publicIP(ip) }

func isCGNAT(ip net.IP) bool { // 100.64.0.0/10, shared address space
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 64
}

// appHookClient is the client for apps' deliveries. allowPrivate is for tests.
func appHookClient(base *http.Client, allowPrivate bool) *http.Client {
	if allowPrivate {
		return base
	}
	d := &net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); ip == nil || !publicIP(ip) {
			return errPrivateAddress
		}
		return nil
	}}
	tr := &http.Transport{DialContext: d.DialContext, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second, Proxy: nil}
	return &http.Client{Timeout: 5 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
