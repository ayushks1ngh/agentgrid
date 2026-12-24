package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"unicode"
)

// Self-serve shops (ADR-096). A person who signs up without a shop id and API key gets a new
// shop of their own, made here. It is a sandbox shop: everything it does is in test mode, paid
// only through the simulated switch, and it cannot have a live key until it is activated.
// The operator's file still lists the shops it configures; these are kept beside them, as
// documents in the gateway's store, so they survive a restart.

const (
	docShop      = "shop"
	maxShopName  = 80
	maxSelfShops = 100000 // a ceiling on how many the process holds, not a business rule
)

// ErrSandboxShop: a sandbox shop asked for something only an activated shop may have.
var ErrSandboxShop = fmt.Errorf("%w: SANDBOX_SHOP: live keys open after the shop is activated; use test keys in the sandbox", ErrInvalid)

type shopRegistry struct {
	mu sync.RWMutex
	m  map[string]Merchant
}

// merchantList is every shop: the operator's file first, then the self-serve ones.
func (a *App) merchantList() []Merchant {
	a.shops.mu.RLock()
	defer a.shops.mu.RUnlock()
	out := make([]Merchant, 0, len(a.cfg.Gateway.Merchants)+len(a.shops.m))
	out = append(out, a.cfg.Gateway.Merchants...)
	for _, m := range a.shops.m {
		out = append(out, m)
	}
	return out
}

// sandboxed keeps a sandbox shop in test mode, whatever the caller asked for.
func sandboxed(m Merchant) Merchant {
	if m.Sandbox {
		m.Mode = "test"
	}
	return m
}

// CreateSandboxShop makes a new shop for a person signing up (ADR-096) and returns its id. The
// id comes from the email's name plus random letters, so it is readable and not guessable; the
// display name is a placeholder until the welcome questions name it.
func (a *App) CreateSandboxShop(email string) (string, error) {
	base := shopSlug(strings.SplitN(email, "@", 2)[0])
	taken := map[string]bool{}
	for _, m := range a.merchantList() {
		taken[m.ID] = true
	}
	var id string
	for i := 0; i < 8; i++ {
		b := make([]byte, 3)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		if c := base + "-" + hex.EncodeToString(b); !taken[c] {
			id = c
			break
		}
	}
	if id == "" {
		return "", errors.New("could not choose a shop id; try again")
	}
	m := Merchant{ID: id, Name: "My shop", VPA: id + "@sandbox", Sandbox: true, Owner: strings.ToLower(strings.TrimSpace(email))}
	a.shops.mu.Lock()
	defer a.shops.mu.Unlock()
	if len(a.shops.m) >= maxSelfShops {
		return "", errors.New("new shops are paused for now; try again later")
	}
	if err := a.putDoc(docShop, id, m); err != nil {
		return "", fmt.Errorf("the new shop was not saved: %w", err)
	}
	if a.shops.m == nil {
		a.shops.m = map[string]Merchant{}
	}
	a.shops.m[id] = m
	return id, nil
}

// NameShop renames a self-serve shop. The operator's shops keep the name from the file.
func (a *App) NameShop(id, name string) error {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, name))
	if name == "" || len([]rune(name)) > maxShopName {
		return fmt.Errorf("%w: a shop name is 1 to %d characters", ErrInvalid, maxShopName)
	}
	a.shops.mu.Lock()
	defer a.shops.mu.Unlock()
	m, ok := a.shops.m[id]
	if !ok {
		return fmt.Errorf("%w: only a shop made at sign-up can be renamed here", ErrInvalid)
	}
	m.Name = name
	if err := a.putDoc(docShop, id, m); err != nil {
		return err
	}
	a.shops.m[id] = m
	return nil
}

func (a *App) loadShopDocs(ctx context.Context, d DocStore) error {
	raw, err := d.LoadDocs(ctx, docShop)
	if err != nil {
		return err
	}
	a.shops.mu.Lock()
	defer a.shops.mu.Unlock()
	if a.shops.m == nil {
		a.shops.m = map[string]Merchant{}
	}
	for _, b := range raw {
		var m Merchant
		if err := json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("a stored shop cannot be read: %w", err)
		}
		a.shops.m[m.ID] = m
	}
	return nil
}

// shopSlug turns an email's name into the start of a shop id: lower case letters, digits and
// single dashes, at most 20 characters, "shop" when nothing is left.
func shopSlug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case b.Len() > 0 && !dash:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 20 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 20 {
		out = strings.Trim(out[:20], "-")
	}
	if out == "" {
		return "shop"
	}
	return out
}

// shopRoutes: what the console needs to know about the signed-in shop.
func (a *App) shopInfoRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/shop", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		writeJSON(w, 200, map[string]any{"id": m.ID, "name": m.Name, "vpa": m.VPA, "sandbox": m.Sandbox})
	})
}
