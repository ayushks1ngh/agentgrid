package app

import (
	"context"

	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/ayushks1ngh/npci/psp/authn"
	"html"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Extensions (ADR-071). A developer registers an app; a shop's owner or admin installs it
// with OAuth 2.0 (authorization code with PKCE) and sees exactly which scopes it gets. The
// app receives a restricted key for that shop (ADR-055) and, if it asked, the shop's
// webhooks at its own address, signed with its own secret. Revoking ends both at once.
// Apps appear on the public listing only after the operator approves them.

const (
	docApp        = "app"
	docInstall    = "install"
	maxAppsOwned  = 10
	codeLife      = 10 * time.Minute
	maxRedirects  = 5
	appKeyPrefix  = "app: "
	maxAppNameLen = 40
)

// AppReg is a registered app.
type AppReg struct {
	ID            string    `json:"id"` // also the OAuth client_id
	OwnerShop     string    `json:"ownerShop"`
	Name          string    `json:"name"`
	Description   string    `json:"description,omitempty"`
	Homepage      string    `json:"homepage,omitempty"`
	RedirectURIs  []string  `json:"redirectUris"`
	Scopes        []string  `json:"scopes"`
	WebhookURL    string    `json:"webhookUrl,omitempty"`
	WebhookSecret string    `json:"webhookSecret,omitempty"` // stored to sign; shown to the developer once
	SecretHash    string    `json:"secretHash"`              // the client secret is never kept
	Listed        bool      `json:"listed"`                  // the operator approved it for /apps
	CreatedAt     time.Time `json:"createdAt"`
}

// Install is an app's access to one shop.
type Install struct {
	ID     string    `json:"id"` // app id + ":" + shop id
	AppID  string    `json:"appId"`
	ShopID string    `json:"shopId"`
	KeyID  string    `json:"keyId"`
	Scopes []string  `json:"scopes"`
	By     string    `json:"by"` // who approved it
	At     time.Time `json:"at"`
	Gone   bool      `json:"gone,omitempty"`
}

type authCode struct {
	app, shop, by, redirect, challenge string
	scopes                             []string
	expires                            time.Time
}

type appStore struct {
	mu       sync.Mutex // taken after gmu, never before it
	apps     map[string]*AppReg
	installs map[string]*Install
	codes    map[string]authCode
}

func (s *appStore) app(id string) (AppReg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.apps[id]
	if !ok {
		return AppReg{}, false
	}
	return *a, true
}

// installedFor is the live installations at a shop.
func (s *appStore) installedFor(shop string) []Install {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Install
	for _, in := range s.installs {
		if in.ShopID == shop && !in.Gone {
			out = append(out, *in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func secureURL(s string, allowLocal bool) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	h := u.Hostname()
	return allowLocal && u.Scheme == "http" && (h == "localhost" || h == "127.0.0.1")
}

// RegisterApp records a developer's app and returns its client secret, once.
func (a *App) RegisterApp(m Merchant, in AppReg) (AppReg, string, error) {
	in.Name, in.Description, in.Homepage, in.WebhookURL = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description), strings.TrimSpace(in.Homepage), strings.TrimSpace(in.WebhookURL)
	bad := func(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }
	switch {
	case in.Name == "" || !plainLine(in.Name, maxAppNameLen):
		return AppReg{}, "", bad("name is 1 to 40 characters on one line")
	case !plainLine(in.Description, 280):
		return AppReg{}, "", bad("description is at most 280 characters on one line")
	case in.Homepage != "" && !secureURL(in.Homepage, false):
		return AppReg{}, "", bad("homepage is an https address")
	case len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > maxRedirects:
		return AppReg{}, "", bad("give 1 to 5 redirectUris")
	case len(in.Scopes) == 0:
		return AppReg{}, "", bad("ask for at least one scope")
	case in.WebhookURL != "" && !secureURL(in.WebhookURL, false):
		return AppReg{}, "", bad("webhookUrl is an https address")
	}
	for _, r := range in.RedirectURIs {
		if !secureURL(r, true) || strings.Contains(r, "*") {
			return AppReg{}, "", bad("each redirectUri is an exact https address (http only for localhost)")
		}
	}
	for _, sc := range in.Scopes {
		if _, ok := Scopes[sc]; !ok {
			return AppReg{}, "", bad("unknown scope " + sc)
		}
	}
	a.apps.mu.Lock()
	defer a.apps.mu.Unlock()
	n := 0
	for _, x := range a.apps.apps {
		if x.OwnerShop == m.ID {
			n++
		}
	}
	if n >= maxAppsOwned {
		return AppReg{}, "", bad("a shop registers at most 10 apps")
	}
	secret, whsec := "appsec_"+randHex(24), "whsec_"+randHex(24)
	sum := sha256.Sum256([]byte(secret))
	r := AppReg{ID: randID("app_"), OwnerShop: m.ID, Name: in.Name, Description: in.Description, Homepage: in.Homepage,
		RedirectURIs: append([]string(nil), in.RedirectURIs...), Scopes: append([]string(nil), in.Scopes...), SecretHash: hex.EncodeToString(sum[:]), CreatedAt: a.now()}
	if in.WebhookURL != "" {
		r.WebhookURL, r.WebhookSecret = in.WebhookURL, whsec
	}
	if err := a.putDoc(docApp, r.ID, r); err != nil {
		return AppReg{}, "", err
	}
	if a.apps.apps == nil {
		a.apps.apps = map[string]*AppReg{}
	}
	cp := r
	a.apps.apps[r.ID] = &cp
	return r, secret, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// authorizeRequest is what an app asks for, checked against its registration.
type authorizeRequest struct {
	app                                   AppReg
	redirect, state, challenge, scopeText string
	scopes                                []string
}

func (a *App) parseAuthorize(q url.Values) (authorizeRequest, error) {
	ar := authorizeRequest{redirect: q.Get("redirect_uri"), state: q.Get("state"), challenge: q.Get("code_challenge")}
	app, ok := a.apps.app(q.Get("client_id"))
	if !ok {
		return ar, fmt.Errorf("%w: unknown client_id", ErrInvalid)
	}
	ar.app = app
	okRedirect := false
	for _, r := range app.RedirectURIs {
		okRedirect = okRedirect || r == ar.redirect
	}
	switch {
	case !okRedirect: // never redirect to an address the app did not register
		return ar, fmt.Errorf("%w: redirect_uri is not one this app registered", ErrInvalid)
	case q.Get("response_type") != "code":
		return ar, fmt.Errorf("%w: response_type must be code", ErrInvalid)
	case q.Get("code_challenge_method") != "S256" || len(ar.challenge) < 43 || len(ar.challenge) > 128:
		return ar, fmt.Errorf("%w: PKCE with code_challenge_method S256 is required", ErrInvalid)
	case len(ar.state) > 200:
		return ar, fmt.Errorf("%w: state is too long", ErrInvalid)
	}
	want := strings.Fields(q.Get("scope"))
	if len(want) == 0 {
		want = app.Scopes
	}
	for _, s := range want {
		allowed := false
		for _, r := range app.Scopes {
			allowed = allowed || r == s
		}
		if !allowed {
			return ar, fmt.Errorf("%w: scope %s was not registered by this app", ErrInvalid, s)
		}
	}
	ar.scopes = want
	ar.scopeText = strings.Join(want, " ")
	return ar, nil
}

func redirectWith(base string, vals url.Values) string {
	u, _ := url.Parse(base)
	q := u.Query()
	for k, v := range vals {
		q[k] = v
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Exchange turns a code into a restricted key for the shop and records the installation.
func (a *App) Exchange(code, clientID, secret, redirect, verifier string) (string, Install, error) {
	invalid := fmt.Errorf("%w: invalid_grant", ErrInvalid)
	a.apps.mu.Lock()
	c, ok := a.apps.codes[code]
	delete(a.apps.codes, code) // one use, whatever happens next
	app, appOK := a.apps.apps[clientID]
	a.apps.mu.Unlock()
	if !appOK {
		return "", Install{}, fmt.Errorf("%w: invalid_client", ErrInvalid)
	}
	sum := sha256.Sum256([]byte(secret))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(app.SecretHash)) != 1 {
		return "", Install{}, fmt.Errorf("%w: invalid_client", ErrInvalid)
	}
	ch := sha256.Sum256([]byte(verifier))
	if !ok || c.app != clientID || c.redirect != redirect || !a.now().Before(c.expires) ||
		subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(ch[:])), []byte(c.challenge)) != 1 {
		return "", Install{}, invalid
	}
	m, ok := a.merchant(c.shop)
	if !ok {
		return "", Install{}, invalid
	}
	// A second install replaces the first: its key ends now.
	id := app.ID + ":" + m.ID
	a.apps.mu.Lock()
	old, had := a.apps.installs[id]
	a.apps.mu.Unlock()
	if had && !old.Gone {
		_ = a.RevokeKey(m, old.KeyID)
	}
	key, rec, err := a.IssueRestrictedKey(m, appKeyPrefix+app.Name, c.scopes)
	if err != nil {
		return "", Install{}, err
	}
	in := Install{ID: id, AppID: app.ID, ShopID: m.ID, KeyID: rec.ID, Scopes: c.scopes, By: c.by, At: a.now()}
	if err := a.putDoc(docInstall, in.ID, in); err != nil {
		_ = a.RevokeKey(m, rec.ID)
		return "", Install{}, err
	}
	a.apps.mu.Lock()
	if a.apps.installs == nil {
		a.apps.installs = map[string]*Install{}
	}
	a.apps.installs[in.ID] = &in
	a.apps.mu.Unlock()
	return key, in, nil
}

// Uninstall ends an app's access to a shop: its key and its webhooks.
func (a *App) Uninstall(m Merchant, appID string) error {
	id := appID + ":" + m.ID
	a.apps.mu.Lock()
	in, ok := a.apps.installs[id]
	if !ok || in.Gone {
		a.apps.mu.Unlock()
		return ErrNotFound
	}
	gone := *in
	gone.Gone = true
	a.apps.mu.Unlock()
	if err := a.RevokeKey(m, in.KeyID); err != nil && err != ErrNotFound {
		return err
	}
	if err := a.putDoc(docInstall, id, gone); err != nil {
		return err
	}
	a.apps.mu.Lock()
	in.Gone = true
	a.apps.mu.Unlock()
	return nil
}

func (a *App) loadAppDocs(ctx context.Context, d DocStore) error {
	apps, err := d.LoadDocs(ctx, docApp)
	if err != nil {
		return err
	}
	ins, err := d.LoadDocs(ctx, docInstall)
	if err != nil {
		return err
	}
	a.apps.mu.Lock()
	defer a.apps.mu.Unlock()
	a.apps.apps, a.apps.installs = map[string]*AppReg{}, map[string]*Install{}
	for _, raw := range apps {
		var r AppReg
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("a stored app cannot be read: %w", err)
		}
		a.apps.apps[r.ID] = &r
	}
	for _, raw := range ins {
		var in Install
		if err := json.Unmarshal(raw, &in); err != nil {
			return fmt.Errorf("a stored installation cannot be read: %w", err)
		}
		a.apps.installs[in.ID] = &in
	}
	return nil
}

// sameSiteForm says a form post came from this site: its Origin is this host, or, when a
// browser withholds it ("null"), Sec-Fetch-Site says same-origin. No Origin at all is not a
// browser form, and the CSRF token still has to match.
func sameSiteForm(r *http.Request) bool {
	o := r.Header.Get("Origin")
	switch {
	case o == "":
		return true
	case o == "null":
		return r.Header.Get("Sec-Fetch-Site") == "same-origin"
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

// appHookTargets is the installed apps at a shop that take webhooks.
func (a *App) appHookTargets(shop string) []string {
	var out []string
	for _, in := range a.apps.installedFor(shop) {
		if app, ok := a.apps.app(in.AppID); ok && app.WebhookURL != "" {
			out = append(out, app.ID)
		}
	}
	return out
}

func (a *App) installed(appID, shop string) bool {
	a.apps.mu.Lock()
	defer a.apps.mu.Unlock()
	in, ok := a.apps.installs[appID+":"+shop]
	return ok && !in.Gone
}

func publicApp(r AppReg, owner string) map[string]any {
	return map[string]any{"id": r.ID, "name": r.Name, "description": r.Description, "homepage": r.Homepage, "scopes": r.Scopes, "by": owner, "webhooks": r.WebhookURL != ""}
}

const consentPage = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="color-scheme" content="light dark"><title>Allow %[1]s? · Agentgrid</title>
<style>body{margin:0;font:15px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;background:#f3f4fa;color:#14172b;display:grid;place-items:center;min-height:100vh;padding:16px;box-sizing:border-box}
@media (prefers-color-scheme:dark){body{background:#0c0e19;color:#eceefb}.card{background:#151929!important;border-color:#272d48!important}.muted{color:#9aa1c4!important}}
.card{background:#fff;border:1px solid #e2e5f1;border-radius:16px;padding:24px;max-width:440px;width:100%%;box-sizing:border-box}h1{font-size:20px;margin:0 0 6px}.muted{color:#5b6280;font-size:13px}
ul{padding-left:20px}li{margin:6px 0}.row{display:flex;gap:10px;margin-top:18px}button{flex:1;min-height:46px;border-radius:12px;font:inherit;font-weight:600;cursor:pointer;border:1px solid #e2e5f1;background:transparent;color:inherit}
button.ok{background:linear-gradient(135deg,#4f46e5,#7c3aed);color:#fff;border:0}</style></head><body><main class="card">
<h1>Allow %[1]s to use your shop?</h1><p class="muted">%[2]s<br>Made by %[3]s. Signed in as %[4]s for shop %[5]s.</p>
<p>It will be able to:</p><ul>%[6]s</ul>%[7]s
<p class="muted">It never gets your password, PIN or keys, and cannot manage keys, settings or people. Remove it any time under API keys → Apps.</p>
<form method="post" action="/oauth/authorize"><input type="hidden" name="q" value="%[8]s"><input type="hidden" name="csrf" value="%[9]s">
<div class="row"><button type="submit" name="decision" value="deny">Cancel</button><button class="ok" type="submit" name="decision" value="allow">Allow</button></div></form></main></body></html>`

func (a *App) appRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	// Developers: register and list their apps.
	mux.HandleFunc("POST /gw/v1/apps", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in AppReg
		if !readBody(w, r, &in) {
			return
		}
		app, secret, err := a.RegisterApp(m, in)
		if err != nil {
			gwErr(w, err)
			return
		}
		out := map[string]any{"app": publicApp(app, m.Name), "clientId": app.ID, "clientSecret": secret, "redirectUris": app.RedirectURIs,
			"note": "This is the only time the client secret and webhook secret are shown."}
		if app.WebhookSecret != "" {
			out["webhookSecret"] = app.WebhookSecret
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("GET /gw/v1/apps", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		mine, installed := []map[string]any{}, []map[string]any{}
		a.apps.mu.Lock()
		for _, x := range a.apps.apps {
			if x.OwnerShop == m.ID {
				v := publicApp(*x, m.Name)
				v["listed"], v["redirectUris"] = x.Listed, x.RedirectURIs
				mine = append(mine, v)
			}
		}
		a.apps.mu.Unlock()
		for _, in := range a.apps.installedFor(m.ID) {
			if app, ok := a.apps.app(in.AppID); ok {
				installed = append(installed, map[string]any{"appId": in.AppID, "name": app.Name, "scopes": in.Scopes, "by": in.By, "at": in.At, "webhooks": app.WebhookURL != ""})
			}
		}
		writeJSON(w, 200, map[string]any{"mine": mine, "installed": installed})
	})
	mux.HandleFunc("POST /gw/v1/apps/{id}/uninstall", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		if err := a.Uninstall(m, r.PathValue("id")); err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"removed": true})
	})

	// The public listing: approved apps only.
	listed := func() []map[string]any {
		a.apps.mu.Lock()
		var apps []AppReg
		for _, x := range a.apps.apps {
			if x.Listed {
				apps = append(apps, *x)
			}
		}
		a.apps.mu.Unlock()
		sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
		out := []map[string]any{}
		for _, x := range apps {
			owner := x.OwnerShop
			if m, ok := a.merchant(x.OwnerShop); ok {
				owner = m.Name
			}
			out = append(out, publicApp(x, owner))
		}
		return out
	}
	mux.HandleFunc("GET /gw/v1/public/apps", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"apps": listed()})
	})

	// OAuth: a person who is signed in (both factors) and is an owner or admin approves.
	au := a.cfg.Gateway.Auth
	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		pageHeaders(w)
		ar, err := a.parseAuthorize(r.URL.Query())
		if err == nil { // the form posts here, then the browser is sent to the app's registered address
			// With no-referrer, Chrome sends "Origin: null" on the form's POST; same-origin keeps the real one.
			w.Header().Set("Referrer-Policy", "same-origin")
			if u, perr := url.Parse(ar.redirect); perr == nil {
				w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self' "+u.Scheme+"://"+u.Host)
			}
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest) // shown here, never sent to an unregistered address
			return
		}
		if au == nil {
			http.Error(w, "sign-in is not set up on this server", http.StatusServiceUnavailable)
			return
		}
		sess, ok := au.FromRequest(r)
		if !ok {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		if sess.Role != "owner" && sess.Role != "admin" && sess.Role != "" {
			http.Error(w, "only an owner or admin can add an app to the shop", http.StatusForbidden)
			return
		}
		m, ok := a.merchant(sess.ShopID)
		if !ok {
			http.Error(w, "unknown shop", http.StatusForbidden)
			return
		}
		owner := ar.app.OwnerShop
		if om, ok := a.merchant(owner); ok {
			owner = om.Name
		}
		var items strings.Builder
		for _, s := range ar.scopes {
			fmt.Fprintf(&items, "<li><b>%s</b>: %s</li>", html.EscapeString(s), html.EscapeString(Scopes[s]))
		}
		hooks := ""
		if ar.app.WebhookURL != "" {
			hooks = "<p>It will also receive your shop's webhook events (orders, refunds) at its own address.</p>"
		}
		desc := ar.app.Description
		if desc == "" {
			desc = "No description."
		}
		fmt.Fprintf(w, consentPage, html.EscapeString(ar.app.Name), html.EscapeString(desc), html.EscapeString(owner), html.EscapeString(sess.Email),
			html.EscapeString(m.Name), items.String(), hooks, html.EscapeString(r.URL.RawQuery), html.EscapeString(sess.CSRF))
	})
	mux.HandleFunc("POST /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		pageHeaders(w)
		if au == nil {
			http.Error(w, "sign-in is not set up on this server", http.StatusServiceUnavailable)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		// A form cannot send X-CSRF, so the token comes in the form, and the Origin must be this site.
		var sess authn.Session
		ok := false
		if c, err := r.Cookie(authn.CookieName); err == nil {
			sess, ok = au.Session(c.Value)
		}
		if !sameSiteForm(r) {
			ok = false
		}
		if !ok || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(sess.CSRF)) != 1 || sess.CSRF == "" {
			http.Error(w, "your session ended or the form is stale; start again from the app", http.StatusForbidden)
			return
		}
		if sess.Role != "owner" && sess.Role != "admin" && sess.Role != "" {
			http.Error(w, "only an owner or admin can add an app to the shop", http.StatusForbidden)
			return
		}
		q, err := url.ParseQuery(r.PostForm.Get("q"))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ar, err := a.parseAuthorize(q)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		back := url.Values{}
		if ar.state != "" {
			back.Set("state", ar.state)
		}
		if r.PostForm.Get("decision") != "allow" {
			back.Set("error", "access_denied")
			http.Redirect(w, r, redirectWith(ar.redirect, back), http.StatusSeeOther)
			return
		}
		code := "code_" + randHex(24)
		a.apps.mu.Lock()
		if a.apps.codes == nil {
			a.apps.codes = map[string]authCode{}
		}
		for k, c := range a.apps.codes { // drop expired codes as new ones are made
			if !a.now().Before(c.expires) {
				delete(a.apps.codes, k)
			}
		}
		a.apps.codes[code] = authCode{app: ar.app.ID, shop: sess.ShopID, by: sess.Email, redirect: ar.redirect, challenge: ar.challenge, scopes: ar.scopes, expires: a.now().Add(codeLife)}
		a.apps.mu.Unlock()
		back.Set("code", code)
		http.Redirect(w, r, redirectWith(ar.redirect, back), http.StatusSeeOther)
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if err := r.ParseForm(); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid_request"})
			return
		}
		f := r.PostForm
		id, secret, basic := r.BasicAuth()
		if !basic {
			id, secret = f.Get("client_id"), f.Get("client_secret")
		}
		if f.Get("grant_type") != "authorization_code" {
			writeJSON(w, 400, map[string]string{"error": "unsupported_grant_type"})
			return
		}
		key, in, err := a.Exchange(f.Get("code"), id, secret, f.Get("redirect_uri"), f.Get("code_verifier"))
		if err != nil {
			code := "invalid_grant"
			status := 400
			if strings.Contains(err.Error(), "invalid_client") {
				code, status = "invalid_client", 401
			}
			writeJSON(w, status, map[string]string{"error": code})
			return
		}
		writeJSON(w, 200, map[string]any{"access_token": key, "token_type": "Bearer", "scope": strings.Join(in.Scopes, " "), "shop_id": in.ShopID})
	})
	mux.HandleFunc("GET /apps", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		for _, x := range listed() {
			var scopes []string
			for _, s := range x["scopes"].([]string) {
				scopes = append(scopes, html.EscapeString(s))
			}
			home := ""
			if h, _ := x["homepage"].(string); h != "" {
				home = fmt.Sprintf(` · <a href="%s" rel="noopener nofollow">website</a>`, html.EscapeString(h))
			}
			fmt.Fprintf(&b, `<article class="card"><h2>%s</h2><p>%s</p><p class="muted">By %s%s</p><p class="muted">Asks for: %s</p></article>`,
				html.EscapeString(x["name"].(string)), html.EscapeString(x["description"].(string)), html.EscapeString(x["by"].(string)), home, strings.Join(scopes, ", "))
		}
		if b.Len() == 0 {
			b.WriteString(`<p class="muted">No apps are listed yet.</p>`)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, appsPage, b.String())
	})

	// The operator approves an app for the listing.
	if tok := a.cfg.Gateway.OpsToken; tok != "" {
		mux.HandleFunc("POST /gw/ops/apps/{id}/list", func(w http.ResponseWriter, r *http.Request) {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
				writeJSON(w, 401, map[string]string{"error": "missing or wrong operator token"})
				return
			}
			var in struct {
				Listed bool `json:"listed"`
			}
			if !readBody(w, r, &in) {
				return
			}
			a.apps.mu.Lock()
			x, ok := a.apps.apps[r.PathValue("id")]
			var cp AppReg
			if ok {
				cp = *x
				cp.Listed = in.Listed
			}
			a.apps.mu.Unlock()
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "no such app"})
				return
			}
			if err := a.putDoc(docApp, cp.ID, cp); err != nil {
				gwErr(w, err)
				return
			}
			a.apps.mu.Lock()
			x.Listed = in.Listed
			a.apps.mu.Unlock()
			writeJSON(w, 200, map[string]any{"id": cp.ID, "listed": in.Listed})
		})
	}
}

const appsPage = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="color-scheme" content="light dark"><title>Apps · Agentgrid</title>
<style>body{margin:0;font:15px/1.55 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;background:#f3f4fa;color:#14172b;padding:24px 16px 48px}
@media (prefers-color-scheme:dark){body{background:#0c0e19;color:#eceefb}.card{background:#151929!important;border-color:#272d48!important}.muted{color:#9aa1c4!important}}
.wrap{max-width:760px;margin:0 auto}.card{background:#fff;border:1px solid #e2e5f1;border-radius:16px;padding:16px 20px;margin-top:14px}h1{margin:0 0 6px;font-size:26px}h2{margin:0 0 4px;font-size:17px}.muted{color:#5b6280;font-size:13px}a{color:#6366f1}</style>
</head><body><div class="wrap"><p><a href="/">Agentgrid</a></p><h1>Apps</h1><p class="muted">Apps the operator has reviewed. An app gets only the scopes you approve when you add it, and you can remove it any time. Building one? See <a href="/docs">the API reference</a>.</p>%s</div></body></html>`
