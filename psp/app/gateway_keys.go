package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// DocStore keeps the small records around orders that must also survive a restart: issued
// API keys, the retirement time of a shop's original key, and payment links. An OrderStore
// that is also a DocStore is used for them; without one they live in memory only (development).
type DocStore interface {
	SaveDoc(ctx context.Context, kind, id string, doc []byte) error
	LoadDocs(ctx context.Context, kind string) (map[string][]byte, error)
}

const (
	docKey    = "key"
	docRetire = "retire"
	docLink   = "link"
)

func (a *App) docs() DocStore {
	d, _ := a.cfg.Gateway.Store.(DocStore)
	return d
}

func (a *App) putDoc(kind, id string, v any) error {
	d := a.docs()
	if d == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return d.SaveDoc(context.Background(), kind, id, b)
}

// KeyRecord is an API key a shop was issued. Only the key's hash is kept; the key itself is
// shown once, when it is made.
type KeyRecord struct {
	ID         string    `json:"id"` // a short public handle, never the key
	MerchantID string    `json:"merchantId"`
	Hash       string    `json:"hash"` // hex SHA-256 of the key
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt,omitempty"` // zero: no end
	Mode       string    `json:"mode,omitempty"`      // "test" for a test key (ADR-048); empty for live
	Name       string    `json:"name,omitempty"`      // a restricted key's label (ADR-055)
	Scopes     []string  `json:"scopes,omitempty"`    // a restricted key's scopes; empty: the full API
}

// KeyView is a key as the shop's console lists it.
type KeyView struct {
	ID        string    `json:"id"`
	Source    string    `json:"source"` // "configured" (the first key, from the operator's file) or "issued"
	CreatedAt time.Time `json:"createdAt,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
	Active    bool      `json:"active"`
	Mode      string    `json:"mode"` // live or test
	Name      string    `json:"name,omitempty"`
	Scopes    []string  `json:"scopes,omitempty"` // empty: the full API
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// loadDocs reads keys, key retirements and links at start. Caller holds gmu.
func (a *App) loadDocsLocked(ctx context.Context) error {
	d := a.docs()
	if d == nil {
		return nil
	}
	keys, err := d.LoadDocs(ctx, docKey)
	if err != nil {
		return err
	}
	for _, raw := range keys {
		var k KeyRecord
		if err := json.Unmarshal(raw, &k); err != nil {
			return fmt.Errorf("a stored key cannot be read: %w", err)
		}
		a.gkeys[k.Hash] = &k
	}
	ret, err := d.LoadDocs(ctx, docRetire)
	if err != nil {
		return err
	}
	for id, raw := range ret {
		var t time.Time
		if err := json.Unmarshal(raw, &t); err != nil {
			return fmt.Errorf("a stored key retirement cannot be read: %w", err)
		}
		a.retire[id] = t
	}
	links, err := d.LoadDocs(ctx, docLink)
	if err != nil {
		return err
	}
	for _, raw := range links {
		var l Link
		if err := json.Unmarshal(raw, &l); err != nil {
			return fmt.Errorf("a stored link cannot be read: %w", err)
		}
		a.links[l.ID] = &l
		a.linkRef[l.MerchantID+"/"+l.Ref] = l.ID
	}
	if err := a.loadActivationDocs(ctx, d); err != nil {
		return err
	}
	if err := a.loadShopDocs(ctx, d); err != nil {
		return err
	}
	return a.loadApprovalDocsLocked(ctx, d)
}

// merchantByKey finds the shop a key belongs to: the key in the operator's file (until it is
// retired by a rotation) or a key the shop issued itself (until it expires).
func (a *App) merchantByKey(key string) (Merchant, bool) {
	got := hashKey(key)
	now := a.now()
	var found Merchant
	ok := false
	a.gmu.Lock()
	defer a.gmu.Unlock()
	for _, m := range a.merchantList() { // every entry is compared, so timing does not say which matched
		if subtle.ConstantTimeCompare([]byte(got), []byte(strings.ToLower(m.KeySHA256))) == 1 {
			if until, retired := a.retire[m.ID]; !retired || now.Before(until) {
				found, ok = a.withBrand(m), true
				found.KeyID = "configured"
			}
		}
	}
	for h, k := range a.gkeys {
		if subtle.ConstantTimeCompare([]byte(got), []byte(h)) == 1 && (k.ExpiresAt.IsZero() || now.Before(k.ExpiresAt)) {
			if m, exists := a.merchantLocked(k.MerchantID); exists {
				m.Mode, m.Scopes, m.KeyID = k.Mode, k.Scopes, k.ID
				found, ok = sandboxed(m), true
			}
		}
	}
	return found, ok
}

func (a *App) merchantLocked(id string) (Merchant, bool) {
	for _, m := range a.merchantList() {
		if m.ID == id {
			return sandboxed(a.withBrand(m)), true
		}
	}
	return Merchant{}, false
}

// IssueTestKey makes a test key for the shop (ADR-048): orders made with it are test
// orders, paid only through the simulated switch. Live keys are not touched. The key is
// returned once; only its hash is kept.
func (a *App) IssueTestKey(m Merchant) (string, KeyRecord, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", KeyRecord{}, err
	}
	key := "gk_test_" + base64.RawURLEncoding.EncodeToString(b)
	rec := KeyRecord{ID: "key_" + hashKey(key)[:10], MerchantID: m.ID, Hash: hashKey(key), CreatedAt: a.now(), Mode: "test"}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if err := a.putDoc(docKey, rec.ID, rec); err != nil {
		return "", KeyRecord{}, err
	}
	a.gkeys[rec.Hash] = &rec
	return key, rec, nil
}

// ErrBadGrace: the grace given for the old keys is out of range.
var ErrBadGrace = errors.New("graceHours must be between 0 and 168")

// RotateKey issues a new key and ends the shop's older ones after graceHours (0 ends them at
// once, including the one making this call), so a shop can switch its server over without a
// moment when nothing works. The new key is returned once and only its hash is kept. If the
// change cannot be saved nothing changes: a rotation that is lost at the next restart would
// bring a retired key back.
func (a *App) RotateKey(m Merchant, graceHours int) (key string, rec KeyRecord, err error) {
	if m.Sandbox {
		return "", KeyRecord{}, ErrSandboxShop
	}
	if graceHours < 0 || graceHours > 168 {
		return "", KeyRecord{}, ErrBadGrace
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", KeyRecord{}, err
	}
	key = "gk_" + base64.RawURLEncoding.EncodeToString(b)
	now := a.now()
	until := now.Add(time.Duration(graceHours) * time.Hour)
	rec = KeyRecord{ID: "key_" + hashKey(key)[:10], MerchantID: m.ID, Hash: hashKey(key), CreatedAt: now}

	a.gmu.Lock()
	defer a.gmu.Unlock()
	type change struct {
		h    string
		prev time.Time
	}
	var changed []change
	for h, k := range a.gkeys {
		if k.MerchantID == m.ID && k.Mode == "" && len(k.Scopes) == 0 && (k.ExpiresAt.IsZero() || k.ExpiresAt.After(until)) { // test keys are not live keys
			changed = append(changed, change{h, k.ExpiresAt})
		}
	}
	prevRetire, hadRetire := a.retire[m.ID]
	revert := func() {
		for _, c := range changed {
			a.gkeys[c.h].ExpiresAt = c.prev
		}
		if hadRetire {
			a.retire[m.ID] = prevRetire
		} else {
			delete(a.retire, m.ID)
		}
	}
	for _, c := range changed {
		a.gkeys[c.h].ExpiresAt = until
	}
	if !hadRetire || prevRetire.After(until) {
		a.retire[m.ID] = until
	}
	// The new key is saved last of all the memory changes but its own save first: if it cannot be
	// saved, nothing was changed; if retiring an old key cannot be saved, that is reverted too.
	if err := a.putDoc(docKey, rec.ID, rec); err != nil {
		revert()
		return "", KeyRecord{}, fmt.Errorf("could not save the new key: %w", err)
	}
	for _, c := range changed {
		if err := a.putDoc(docKey, a.gkeys[c.h].ID, a.gkeys[c.h]); err != nil {
			revert()
			return "", KeyRecord{}, fmt.Errorf("could not retire the old key: %w", err)
		}
	}
	if err := a.putDoc(docRetire, m.ID, a.retire[m.ID]); err != nil {
		revert()
		return "", KeyRecord{}, fmt.Errorf("could not retire the old key: %w", err)
	}
	a.gkeys[rec.Hash] = &rec
	return key, rec, nil
}

// Keys lists a shop's keys without any secret.
func (a *App) Keys(m Merchant) []KeyView {
	now := a.now()
	a.gmu.Lock()
	defer a.gmu.Unlock()
	var out []KeyView
	if m.KeySHA256 != "" {
		until, retired := a.retire[m.ID]
		v := KeyView{ID: "configured", Source: "configured", Active: !retired || now.Before(until), Mode: "live"}
		if retired {
			v.ExpiresAt = until
		}
		out = append(out, v)
	}
	for _, k := range a.gkeys {
		if k.MerchantID == m.ID {
			mode := "live"
			if k.Mode == "test" {
				mode = "test"
			}
			out = append(out, KeyView{ID: k.ID, Source: "issued", CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt, Active: k.ExpiresAt.IsZero() || now.Before(k.ExpiresAt), Mode: mode, Name: k.Name, Scopes: k.Scopes})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (a *App) keyRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/keys", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		writeJSON(w, 200, map[string]any{"keys": a.Keys(m)})
	})
	mux.HandleFunc("POST /gw/v1/keys/test", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		key, rec, err := a.IssueTestKey(m)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"key": key, "id": rec.ID, "mode": "test", "note": "This is the only time the key is shown. Orders made with it are test orders: no real switch, no real money. Pay them with success@sandbox, decline@sandbox, nofunds@sandbox, slow@sandbox or deemed@sandbox."})
	})
	mux.HandleFunc("POST /gw/v1/keys/rotate", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		in := struct {
			GraceHours *int `json:"graceHours"`
		}{}
		if r.ContentLength != 0 && !readBody(w, r, &in) {
			return
		}
		grace := 24
		if in.GraceHours != nil {
			grace = *in.GraceHours
		}
		key, rec, err := a.RotateKey(m, grace)
		switch {
		case errors.Is(err, ErrBadGrace):
			writeJSON(w, 400, map[string]string{"error": err.Error()})
		case err != nil:
			writeJSON(w, 500, map[string]string{"error": err.Error()})
		default:
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, 200, map[string]any{"key": key, "id": rec.ID, "note": "This is the only time the key is shown. The older keys stop working in " + fmt.Sprint(grace) + " hours."})
		}
	})
}
