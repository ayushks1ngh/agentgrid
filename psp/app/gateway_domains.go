package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Custom domains (ADR-066). A shop claims one domain, proves it holds it with a DNS
// TXT record, and from then on its checkout, link and invoice addresses use that
// domain. A request that arrives on a shop's domain reaches only that shop's public
// pages: never the console, sign-in, the API or another shop's order. Serving the
// domain over TLS is the operator's ingress (see GATEWAY.md); nothing here issues
// certificates.

const docDomain = "domain"

// TXTResolver looks up DNS TXT records. A port: net.DefaultResolver in production, a fake in tests.
type TXTResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// Domain is a shop's own address for its customer pages.
type Domain struct {
	MerchantID string    `json:"merchantId"`
	Name       string    `json:"domain"`
	Token      string    `json:"token"`
	Status     string    `json:"status"` // PENDING or VERIFIED
	CreatedAt  time.Time `json:"createdAt"`
	VerifiedAt time.Time `json:"verifiedAt,omitempty"`
}

type domainStore struct {
	mu     sync.Mutex // taken after gmu, never before it
	byShop map[string]Domain
}

func (s *domainStore) get(mid string) (Domain, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.byShop[mid]
	return d, ok
}

func (s *domainStore) put(d Domain) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byShop == nil {
		s.byShop = map[string]Domain{}
	}
	s.byShop[d.MerchantID] = d
}

func (s *domainStore) remove(mid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byShop, mid)
}

// shopFor is the shop whose verified domain host is.
func (s *domainStore) shopFor(host string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for mid, d := range s.byShop {
		if d.Status == "VERIFIED" && d.Name == host {
			return mid, true
		}
	}
	return "", false
}

var domainRE = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

func (d Domain) view() map[string]any {
	v := map[string]any{"domain": d.Name, "status": d.Status, "createdAt": d.CreatedAt,
		"txtName": "_openupi-verify." + d.Name, "txtValue": "openupi-verify=" + d.Token}
	if !d.VerifiedAt.IsZero() {
		v["verifiedAt"] = d.VerifiedAt
	}
	return v
}

// ClaimDomain starts (or restarts) a shop's claim on a domain. It is not used until verified.
func (a *App) ClaimDomain(m Merchant, name string) (Domain, error) {
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	own := ""
	if u, err := url.Parse(a.cfg.Gateway.PublicURL); err == nil {
		own = strings.ToLower(u.Hostname())
	}
	switch {
	case len(name) > 253 || !domainRE.MatchString(name):
		return Domain{}, fmt.Errorf("%w: give a domain like pay.yourshop.in, without https:// or a path", ErrInvalid)
	case own != "" && (name == own || strings.HasSuffix(name, "."+own) || strings.HasSuffix(own, "."+name)):
		return Domain{}, fmt.Errorf("%w: that is the gateway's own address", ErrInvalid)
	}
	if mid, taken := a.domains.shopFor(name); taken && mid != m.ID {
		return Domain{}, fmt.Errorf("%w: another shop has verified that domain", ErrConflict)
	}
	if cur, ok := a.domains.get(m.ID); ok && cur.Name == name {
		return cur, nil // the same claim: keep its token, so a record already published still works
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return Domain{}, err
	}
	d := Domain{MerchantID: m.ID, Name: name, Token: hex.EncodeToString(b), Status: "PENDING", CreatedAt: a.now()}
	if err := a.putDoc(docDomain, m.ID, d); err != nil {
		return Domain{}, err
	}
	a.domains.put(d)
	return d, nil
}

// VerifyDomain looks for the TXT record and, when it is there, starts using the domain.
func (a *App) VerifyDomain(ctx context.Context, m Merchant) (Domain, error) {
	d, ok := a.domains.get(m.ID)
	if !ok {
		return Domain{}, fmt.Errorf("%w: claim a domain first", ErrInvalid)
	}
	if d.Status == "VERIFIED" {
		return d, nil
	}
	if mid, taken := a.domains.shopFor(d.Name); taken && mid != m.ID {
		return Domain{}, fmt.Errorf("%w: another shop has verified that domain", ErrConflict)
	}
	res := a.cfg.Gateway.DNS
	if res == nil {
		return Domain{}, fmt.Errorf("%w: this server cannot look up DNS", ErrInvalid)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	recs, _ := res.LookupTXT(ctx, "_openupi-verify."+d.Name) // a failed lookup has no records, so it is "not yet"
	want := "openupi-verify=" + d.Token
	found := false
	for _, r := range recs {
		found = found || strings.TrimSpace(r) == want
	}
	if !found {
		return d, fmt.Errorf("%w: no TXT record _openupi-verify.%s with %s yet; DNS can take a few minutes", ErrNotVerified, d.Name, want)
	}
	d.Status, d.VerifiedAt = "VERIFIED", a.now()
	if err := a.putDoc(docDomain, m.ID, d); err != nil {
		return Domain{}, err
	}
	a.domains.put(d)
	return d, nil
}

// ErrNotVerified is a domain whose record was not found.
var ErrNotVerified = errors.New("not verified")

// publicBase is where the shop's customer pages live: its verified domain, or the gateway's address.
func (a *App) publicBase(mid string) string {
	if d, ok := a.domains.get(mid); ok && d.Status == "VERIFIED" {
		return "https://" + d.Name
	}
	return strings.TrimRight(a.cfg.Gateway.PublicURL, "/")
}

// What a shop's domain may serve: its customer pages and what they load.
var domainStatic = map[string]bool{"/i18n.js": true, "/checkoutlib.js": true, "/device.js": true, "/page.js": true, "/checkout.js": true, "/invoice.js": true, "/tokens.css": true, "/fonts/figtree.woff2": true, "/fonts/geist.woff2": true, "/fonts/geist-mono.woff2": true, "/favicon.svg": true, "/sdk/pay.js": true, "/gw/v1/public/status": true}

// onDomain says whether a request on shop mid's domain may be served: only the shop's own public pages.
func (a *App) onDomain(mid string, r *http.Request) bool {
	p := r.URL.Path
	if domainStatic[p] {
		return true
	}
	kind, id := "", ""
	for prefix, k := range map[string]string{"/checkout/": "order", "/gw/v1/public/orders/": "order", "/pay/": "link", "/invoice/": "invoice", "/gw/v1/public/invoices/": "invoice"} {
		if rest, ok := strings.CutPrefix(p, prefix); ok {
			kind, id, _ = k, rest, false
			id, _, _ = strings.Cut(id, "/")
		}
	}
	if id == "" {
		return false
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	switch kind {
	case "order":
		o, ok := a.orders[id]
		return ok && o.MerchantID == mid
	case "link":
		l, ok := a.links[id]
		return ok && l.MerchantID == mid
	case "invoice":
		inv, ok := a.invoices[id]
		return ok && inv.MerchantID == mid
	}
	return false
}

// withDomains keeps a shop's domain to that shop's public pages.
func (a *App) withDomains(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if h, _, ok := strings.Cut(host, ":"); ok {
			host = h
		}
		if mid, ok := a.domains.shopFor(host); ok && !a.onDomain(mid, r) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) loadDomainDocs(ctx context.Context, d DocStore) error {
	docs, err := d.LoadDocs(ctx, docDomain)
	if err != nil {
		return err
	}
	for _, raw := range docs {
		var dm Domain
		if err := json.Unmarshal(raw, &dm); err != nil {
			return fmt.Errorf("a stored domain cannot be read: %w", err)
		}
		if dm.Status != "REMOVED" {
			a.domains.put(dm)
		}
	}
	return nil
}

func (a *App) domainRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/domain", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		d, ok := a.domains.get(m.ID)
		if !ok {
			writeJSON(w, 200, map[string]any{"domain": nil, "base": a.publicBase(m.ID)})
			return
		}
		writeJSON(w, 200, map[string]any{"domain": d.view(), "base": a.publicBase(m.ID)})
	})
	mux.HandleFunc("POST /gw/v1/domain", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			Domain string `json:"domain"`
		}
		if !readBody(w, r, &in) {
			return
		}
		d, err := a.ClaimDomain(m, in.Domain)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"domain": d.view(), "base": a.publicBase(m.ID)})
	})
	mux.HandleFunc("POST /gw/v1/domain/verify", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		d, err := a.VerifyDomain(r.Context(), m)
		switch {
		case err == nil:
			writeJSON(w, 200, map[string]any{"domain": d.view(), "base": a.publicBase(m.ID)})
		case errors.Is(err, ErrNotVerified):
			writeJSON(w, 409, map[string]any{"error": err.Error(), "code": "DOMAIN_NOT_VERIFIED", "domain": d.view()})
		default:
			gwErr(w, err)
		}
	})
	mux.HandleFunc("POST /gw/v1/domain/remove", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		// The store keeps documents; a removal is saved as a tombstone that loading skips.
		if err := a.putDoc(docDomain, m.ID, Domain{MerchantID: m.ID, Status: "REMOVED"}); err != nil {
			gwErr(w, err)
			return
		}
		a.domains.remove(m.ID)
		writeJSON(w, 200, map[string]any{"domain": nil, "base": a.publicBase(m.ID)})
	})
}
