package app

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/core/static"
)

// The public status page and changelog (ADR-063). Status is worked out from what
// this PSP can see, plus notices the operator posts; it never shows a shop, an
// order or a count, only a state per part and the operator's words.

// Status states, from best to worst.
var statusRank = map[string]int{"operational": 0, "degraded": 1, "outage": 2}

// stuckAfter is how long a live payment may wait for its answer before the
// status page says payments are slow. A wait is not a failure (DEEMED), so this
// is "degraded", never "outage".
const stuckAfter = 5 * time.Minute

// StatusPart is one part of the service on the status page.
type StatusPart struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

// StatusNotice is what the operator says about a part.
type StatusNotice struct {
	Part    string    `json:"part"`
	State   string    `json:"state"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

type statusNotices struct {
	mu sync.Mutex
	by map[string]StatusNotice
}

var statusParts = []StatusPart{
	{ID: "api", Name: "API and checkout"},
	{ID: "payments", Name: "Payments"},
	{ID: "webhooks", Name: "Webhooks"},
	{ID: "test", Name: "Test mode"},
}

// Status reports each part and the overall state.
func (a *App) Status() map[string]any {
	now := a.now()
	parts := make([]StatusPart, len(statusParts))
	copy(parts, statusParts)
	for i := range parts {
		parts[i].State = "operational"
	}
	if a.stuckPayments(now) {
		parts[1].State, parts[1].Message = "degraded", "Some payments are taking longer than usual to confirm. They are not failed: each will be confirmed or reversed, and no money is lost."
	}
	if !a.storeUp() {
		parts[0].State, parts[0].Message = "outage", "New orders and payments cannot be saved right now, so they are refused. Nothing already paid is affected."
	}
	a.notices.mu.Lock()
	var notices []StatusNotice
	for i := range parts {
		if n, ok := a.notices.by[parts[i].ID]; ok {
			notices = append(notices, n)
			if statusRank[n.State] >= statusRank[parts[i].State] {
				parts[i].State, parts[i].Message = n.State, n.Message
			}
		}
	}
	a.notices.mu.Unlock()
	overall := "operational"
	for _, p := range parts {
		if statusRank[p.State] > statusRank[overall] {
			overall = p.State
		}
	}
	return map[string]any{"state": overall, "parts": parts, "notices": notices, "checkedAt": now}
}

// stuckPayments says whether any live payment has waited for its answer longer than stuckAfter.
func (a *App) stuckPayments(now time.Time) bool {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	for _, o := range a.open {
		if o.Test || o.Status != "PROCESSING" || len(o.Attempts) == 0 {
			continue
		}
		if now.Sub(o.Attempts[len(o.Attempts)-1].At) > stuckAfter {
			return true
		}
	}
	return false
}

func (a *App) statusRoutes(mux *http.ServeMux, sub *static.Files) {
	mux.HandleFunc("GET /gw/v1/public/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, a.Status())
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) { sub.Serve(w, r, "status.html") })
	mux.HandleFunc("GET /changelog", func(w http.ResponseWriter, r *http.Request) { sub.Serve(w, r, "changelog.html") })
	tok := a.cfg.Gateway.OpsToken
	if tok == "" {
		return
	}
	// The operator sets or clears a notice: {"part":"webhooks","state":"degraded","message":"..."};
	// state "operational" clears it.
	mux.HandleFunc("POST /gw/ops/status", func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "missing or wrong operator token"})
			return
		}
		var n StatusNotice
		if !readBody(w, r, &n) {
			return
		}
		known := false
		for _, p := range statusParts {
			known = known || p.ID == n.Part
		}
		n.Message = strings.TrimSpace(n.Message)
		if _, ok := statusRank[n.State]; !ok || !known || len(n.Message) > 500 || (n.State != "operational" && n.Message == "") {
			writeJSON(w, 400, map[string]string{"error": "part must be api, payments, webhooks or test; state operational, degraded or outage; a message (up to 500 characters) unless clearing"})
			return
		}
		a.notices.mu.Lock()
		if a.notices.by == nil {
			a.notices.by = map[string]StatusNotice{}
		}
		if n.State == "operational" {
			delete(a.notices.by, n.Part)
		} else {
			n.At = a.now()
			a.notices.by[n.Part] = n
		}
		a.notices.mu.Unlock()
		if err := a.persist(docNotice, n.Part, time.Time{}, func() any { return n }); err != nil {
			writeJSON(w, 503, map[string]string{"error": "the notice shows now, but could not be saved for after a restart; post it again"})
			return
		}
		writeJSON(w, 200, a.Status())
	})
}
