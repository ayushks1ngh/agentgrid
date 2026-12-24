package app

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// The API's contract (ADR-055): a catalogue of the webhook events, dated API
// versions, and restricted keys that may use only some of the API.

// APIVersions are the dated versions this server speaks, oldest first. A change that
// only adds (a field, an event, a route) keeps the version; one that changes or removes
// something makes a new dated version, and the older ones keep working as they were.
var APIVersions = []string{"2026-10-31"}

// LatestAPIVersion is what a request without OpenUPI-Version gets.
func LatestAPIVersion() string { return APIVersions[len(APIVersions)-1] }

// apiVersion checks the request's OpenUPI-Version header and says which version answers.
func apiVersion(r *http.Request) (string, bool) {
	v := strings.TrimSpace(r.Header.Get("OpenUPI-Version"))
	if v == "" {
		return LatestAPIVersion(), true
	}
	for _, s := range APIVersions {
		if s == v {
			return v, true
		}
	}
	return "", false
}

// EventInfo describes one webhook event.
type EventInfo struct {
	Name   string `json:"name"`
	When   string `json:"when"`
	Fields string `json:"fields"`
}

// Events is the catalogue: every event the gateway sends.
var Events = []EventInfo{
	{"order.paid", "the order's payment succeeded (also sent if a payment succeeds on an order that had expired or been cancelled)", "id, orderId, amount, amountPaise, status, paymentId, metadata, livemode, timestamp"},
	{"order.failed", "the latest payment was declined; the customer may try again", "id, orderId, amount, status, message, livemode"},
	{"order.expired", "the order's time ran out with no payment", "id, orderId, amount, status, livemode"},
	{"order.cancelled", "the shop cancelled the order before any payment", "id, orderId, amount, status, livemode"},
	{"order.reversed", "a payment was reversed by the network after it succeeded", "id, orderId, amount, status, livemode"},
	{"refund.processed", "a refund reached the customer", "id, orderId, refundId, amount, amountPaise, status, livemode"},
	{"refund.failed", "a refund was declined; it can be tried again with a new refundId", "id, orderId, refundId, amount, status, livemode"},
	{"rule.matched", "one or more of the shop's rules with notify on matched the order (ADR-070)", "id, orderId, amount, currency, status, rules, tags, hold, livemode"},
	{"ping", "the shop pressed Send test webhook", "event, deliveryId, timestamp"},
}

// Scopes a restricted key may hold. A restricted key never manages keys, settings,
// people or refund approvals: those stay with the full key and the console.
var Scopes = map[string]string{
	"orders:read":         "read orders, links, statements",
	"orders:write":        "create and cancel orders, make payment links",
	"refunds:write":       "refund orders (still needs the shop's PIN)",
	"bills:write":         "add bills to pay (a person still pays them, with the shop's PIN)",
	"webhooks:write":      "resend and test webhooks",
	"customers:write":     "add and change customers and products",
	"invoices:write":      "draft, issue, void and remind invoices",
	"subscriptions:write": "plans and subscriptions",
	"splits:write":        "sellers and payouts (still needs the shop's PIN)",
	"disputes:write":      "add evidence to disputes",
}

// scopeFor is the scope a route needs; "" means no restricted key may use it.
func scopeFor(pattern string) string {
	method, path, _ := strings.Cut(pattern, " ")
	if method == "GET" {
		switch {
		case strings.HasPrefix(path, "/gw/v1/keys"), strings.HasPrefix(path, "/gw/v1/settings"), strings.HasPrefix(path, "/gw/v1/refund-requests"), path == "/gw/v1/requests", path == "/gw/v1/brand", strings.HasPrefix(path, "/gw/v1/domain"), path == "/gw/v1/rules", path == "/gw/v1/apps", path == "/gw/v1/activation", path == "/gw/v1/balance", path == "/gw/v1/followups", path == "/gw/v1/rules/suggestions", path == "/gw/v1/agent/audit", path == "/gw/v1/agent/audit.csv":
			return ""
		}
		return "orders:read"
	}
	switch {
	case strings.HasPrefix(path, "/gw/v1/rules"), strings.HasSuffix(path, "/release"), strings.HasPrefix(path, "/gw/v1/apps"), path == "/gw/v1/assistant", strings.HasPrefix(path, "/gw/v1/followups"):
		return "" // rules and holds are people's decisions, never a restricted key's (ADR-070)
	case path == "/gw/v1/vendors", path == "/gw/v1/balance":
		return "" // where money goes, and the shop's balance, are people's business (ADR-102)
	case path == "/gw/v1/activation":
		return "" // going live is the owner's request, never a key's (ADR-101)
	case strings.HasPrefix(path, "/gw/v1/bills/"):
		return "" // paying or declining a bill is a person's decision, never a key's (ADR-092)
	case path == "/gw/v1/bills":
		return "bills:write"
	case strings.Contains(path, "/refunds"):
		return "refunds:write"
	case strings.Contains(path, "/webhooks/stream"):
		return "orders:read"
	case strings.Contains(path, "/webhooks"):
		return "webhooks:write"
	case strings.HasPrefix(path, "/gw/v1/orders"), strings.HasPrefix(path, "/gw/v1/links"), path == "/gw/v1/sessions", strings.HasPrefix(path, "/gw/v1/acp/"):
		return "orders:write"
	case strings.HasPrefix(path, "/gw/v1/customers"), strings.HasPrefix(path, "/gw/v1/products"), strings.HasPrefix(path, "/gw/v1/offers"):
		return "customers:write"
	case strings.HasPrefix(path, "/gw/v1/invoices"):
		return "invoices:write"
	case strings.HasPrefix(path, "/gw/v1/plans"), strings.HasPrefix(path, "/gw/v1/subscriptions"):
		return "subscriptions:write"
	case strings.HasPrefix(path, "/gw/v1/sellers"), strings.HasPrefix(path, "/gw/v1/splits"):
		return "splits:write"
	case strings.HasPrefix(path, "/gw/v1/disputes"):
		return "disputes:write"
	}
	return "" // keys, settings, billing, approvals: never with a restricted key
}

func scopeAllows(scopes []string, pattern string) bool {
	need := scopeFor(pattern)
	if need == "" {
		return false
	}
	for _, s := range scopes {
		if s == need {
			return true
		}
	}
	return false
}

// IssueRestrictedKey makes a key limited to scopes, in the caller's mode.
func (a *App) IssueRestrictedKey(m Merchant, name string, scopes []string) (string, KeyRecord, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 60 {
		return "", KeyRecord{}, fmt.Errorf("%w: give the key a name (up to 60 characters) so you know what uses it", ErrInvalid)
	}
	if len(scopes) == 0 {
		return "", KeyRecord{}, fmt.Errorf("%w: choose at least one scope", ErrInvalid)
	}
	seen := map[string]bool{}
	for _, s := range scopes {
		if _, ok := Scopes[s]; !ok {
			return "", KeyRecord{}, fmt.Errorf("%w: unknown scope %q", ErrInvalid, s)
		}
		seen[s] = true
	}
	clean := make([]string, 0, len(seen))
	for s := range seen {
		clean = append(clean, s)
	}
	sort.Strings(clean)
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", KeyRecord{}, err
	}
	prefix := "rk_"
	if m.Mode == "test" {
		prefix = "rk_test_"
	}
	key := prefix + base64.RawURLEncoding.EncodeToString(b)
	rec := KeyRecord{ID: "key_" + hashKey(key)[:10], MerchantID: m.ID, Hash: hashKey(key), CreatedAt: a.now(), Mode: m.Mode, Name: name, Scopes: clean}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if err := a.putDoc(docKey, rec.ID, rec); err != nil {
		return "", KeyRecord{}, err
	}
	a.gkeys[rec.Hash] = &rec
	return key, rec, nil
}

// RevokeKey ends an issued key at once (a restricted or test key; the live key rotates instead).
func (a *App) RevokeKey(m Merchant, id string) error {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	for _, k := range a.gkeys {
		if k.ID == id && k.MerchantID == m.ID {
			if len(k.Scopes) == 0 && k.Mode == "" {
				return fmt.Errorf("%w: rotate the full key instead", ErrInvalid)
			}
			old := k.ExpiresAt
			k.ExpiresAt = a.now()
			if err := a.putDoc(docKey, k.ID, k); err != nil {
				k.ExpiresAt = old
				return err
			}
			return nil
		}
	}
	return ErrNotFound
}

func (a *App) apiRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/events", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"events": Events, "versions": APIVersions, "latest": LatestAPIVersion(), "scopes": Scopes,
			"signature": "OpenUPI-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256 of \"t.body\" with the webhook secret>"})
	})
	mux.HandleFunc("POST /gw/v1/keys/restricted", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			Name   string   `json:"name"`
			Scopes []string `json:"scopes"`
		}
		if !readBody(w, r, &in) {
			return
		}
		key, rec, err := a.IssueRestrictedKey(m, in.Name, in.Scopes)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"key": key, "id": rec.ID, "name": rec.Name, "scopes": rec.Scopes, "note": "This is the only time the key is shown. It can do only what its scopes allow."})
	})
	mux.HandleFunc("POST /gw/v1/keys/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		if err := a.RevokeKey(m, r.PathValue("id")); err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"revoked": true})
	})
}

// ScopeFor is scopeFor for tests and docs.
func ScopeFor(pattern string) string { return scopeFor(pattern) }
