package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The request log (ADR-063). Every API call made with a key is noted for the shop:
// when, which key, the route, the status, how long, and the gateway's own error
// code and message. Request and response bodies are never kept: a refund body
// carries the shop's PIN, and the log must be safe to show to every role.

// RequestEntry is one API call as the shop's request log shows it.
type RequestEntry struct {
	ID         string    `json:"id"` // also the Request-Id response header
	At         time.Time `json:"at"`
	KeyID      string    `json:"keyId"` // "configured" or an issued key's id; never the key
	Mode       string    `json:"mode"`  // live or test
	Method     string    `json:"method"`
	Route      string    `json:"route"` // the matched route, like "POST /gw/v1/orders/{id}/refunds"
	Path       string    `json:"path"`  // without the query
	Status     int       `json:"status"`
	DurationMs int64     `json:"durationMs"`
	Version    string    `json:"version,omitempty"`
	Code       string    `json:"code,omitempty"`  // the gateway's error code, on a 4xx or 5xx
	Error      string    `json:"error,omitempty"` // the gateway's error message, on a 4xx or 5xx
}

const requestLogSize = 500 // per shop; older entries drop off

type requestLog struct {
	mu  sync.Mutex
	got map[string][]RequestEntry // by merchant id, oldest first
}

func (l *requestLog) add(mid string, e RequestEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.got == nil {
		l.got = map[string][]RequestEntry{}
	}
	s := append(l.got[mid], e)
	if len(s) > requestLogSize {
		s = append([]RequestEntry(nil), s[len(s)-requestLogSize:]...)
	}
	l.got[mid] = s
}

// list returns the shop's entries in one mode, newest first.
func (l *requestLog) list(mid, mode, key, status string, limit int) []RequestEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []RequestEntry{}
	s := l.got[mid]
	for i := len(s) - 1; i >= 0 && len(out) < limit; i-- {
		e := s[i]
		if e.Mode != mode || (key != "" && e.KeyID != key) || !statusMatches(status, e.Status) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// statusMatches takes "", an exact code like "403", or a class like "4xx".
func statusMatches(want string, got int) bool {
	switch {
	case want == "":
		return true
	case len(want) == 3 && strings.HasSuffix(want, "xx"):
		return strconv.Itoa(got / 100)[0] == want[0]
	}
	return want == strconv.Itoa(got)
}

type reqRecKey struct{}

// reqRec collects what the auth step learns about a call, for the log.
type reqRec struct {
	m       Merchant
	route   string
	version string
}

func reqRecFrom(ctx context.Context) *reqRec { r, _ := ctx.Value(reqRecKey{}).(*reqRec); return r }

// noteKey is called by the auth step once the key is known, even when the call is then refused.
func noteKey(r *http.Request, m Merchant, version string) {
	if rec := reqRecFrom(r.Context()); rec != nil {
		rec.m, rec.route, rec.version = m, r.Pattern, version
	}
}

// recordWriter keeps the status and, for errors, the start of the body. It passes
// Flush through, so the webhook stream still streams.
type recordWriter struct {
	http.ResponseWriter
	status int
	head   bytes.Buffer
}

func (w *recordWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recordWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	if w.status >= 400 && w.head.Len() < 4096 {
		w.head.Write(b[:min(len(b), 4096-w.head.Len())])
	}
	return w.ResponseWriter.Write(b)
}

func (w *recordWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *recordWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// withRequestLog notes every keyed API call. Signed-in console calls (no key) and
// reads of the log itself are not noted; public routes never reach the key check, so
// they belong to no shop and are dropped.
func (a *App) withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/gw/v1/") || r.URL.Path == "/gw/v1/requests" ||
			!strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			next.ServeHTTP(w, r)
			return
		}
		b := make([]byte, 12)
		_, _ = rand.Read(b)
		id := "req_" + hex.EncodeToString(b)
		w.Header().Set("Request-Id", id)
		rec := &reqRec{}
		rw := &recordWriter{ResponseWriter: w}
		start := time.Now()
		next.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), reqRecKey{}, rec)))
		if rec.m.ID == "" {
			return // an unknown key belongs to no shop
		}
		mode := "live"
		if rec.m.Mode == "test" {
			mode = "test"
		}
		if rw.status == 0 {
			rw.status = 200
		}
		e := RequestEntry{ID: id, At: a.now(), KeyID: rec.m.KeyID, Mode: mode, Method: r.Method, Route: rec.route, Path: r.URL.Path,
			Status: rw.status, DurationMs: time.Since(start).Milliseconds(), Version: rec.version}
		if rw.status >= 400 {
			var j struct {
				Code  string `json:"code"`
				Error string `json:"error"`
			}
			if json.Unmarshal(rw.head.Bytes(), &j) == nil {
				e.Code, e.Error = j.Code, j.Error
			}
		}
		a.reqlog.add(rec.m.ID, e)
	})
}

func (a *App) requestRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/requests", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 || limit > requestLogSize {
			limit = 100
		}
		mode := "live"
		if m.Mode == "test" {
			mode = "test"
		}
		writeJSON(w, 200, map[string]any{"requests": a.reqlog.list(m.ID, mode, q.Get("key"), q.Get("status"), limit), "mode": mode, "kept": requestLogSize})
	})
}
