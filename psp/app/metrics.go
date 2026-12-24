package app

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ayushks1ngh/npci/core/metrics"
)

// instruments are nil until SetMetrics, and every method on them allows that.
type instruments struct {
	requests *metrics.Counter
	seconds  *metrics.Histogram

	webhooks      atomic.Int64 // waiting to be delivered, as of the last tick
	oldestWebhook atomic.Int64 // age in seconds of the oldest of them
}

// SetMetrics reports what the PSP does to r. Call it before serving; r may be nil.
func (a *App) SetMetrics(r *metrics.Registry) {
	if r == nil {
		return
	}
	a.m.requests = r.Counter("psp_requests_total", "Requests answered, by part of the service and status class.", "area", "status")
	a.m.seconds = r.Histogram("psp_request_seconds", "Time to answer a request.", metrics.Seconds, "area")
	// The PSP cannot run as several copies until this lock is gone (ADR-104), so how
	// long requests wait for it is the number that says how near its limit it is.
	a.gmu.waited = r.Histogram("psp_order_lock_wait_seconds", "Time spent waiting for the lock on all orders, when it was taken.", metrics.Seconds)
	r.Gauge("psp_orders_in_memory", "Orders held in memory.", func() float64 {
		a.gmu.Lock()
		defer a.gmu.Unlock()
		return float64(len(a.orders))
	})
	r.Gauge("psp_webhooks_waiting", "Webhooks not yet delivered or given up on.", func() float64 { return float64(a.m.webhooks.Load()) })
	r.Gauge("psp_webhook_oldest_seconds", "Age of the oldest webhook not yet delivered.", func() float64 { return float64(a.m.oldestWebhook.Load()) })
}

// waitMutex is a sync.Mutex that reports how long callers waited for it.
type waitMutex struct {
	sync.Mutex
	waited *metrics.Histogram
}

func (m *waitMutex) Lock() {
	if m.waited == nil {
		m.Mutex.Lock()
		return
	}
	if m.TryLock() {
		return
	}
	start := time.Now()
	m.Mutex.Lock()
	m.waited.Observe(time.Since(start))
}

// noteWebhooks counts what is waiting. Caller holds gmu.
func (a *App) noteWebhooks(open []*Order, now time.Time) {
	var n int64
	oldest := now
	for _, o := range open {
		for _, d := range o.hooks {
			if d.pending() {
				n++
				if d.made.Before(oldest) {
					oldest = d.made
				}
			}
		}
	}
	a.m.webhooks.Store(n)
	a.m.oldestWebhook.Store(int64(now.Sub(oldest).Seconds()))
}

// measured counts and times requests. Paths carry ids, so they are grouped.
func (a *App) measured(next http.Handler) http.Handler {
	if a.m.requests == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		area, start := requestArea(r.URL.Path), time.Now()
		sw := &codeWriter{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(sw, r)
		a.m.requests.Inc(area, strconv.Itoa(sw.code/100)+"xx")
		a.m.seconds.Observe(time.Since(start), area)
	})
}

func requestArea(path string) string {
	switch {
	case strings.HasPrefix(path, "/gw/"):
		return "gateway"
	case strings.HasPrefix(path, "/api/"):
		return "payer"
	case strings.HasPrefix(path, "/auth/"):
		return "sign_in"
	case strings.HasPrefix(path, "/openupi."):
		return "switch_callback"
	}
	return "pages"
}

type codeWriter struct {
	http.ResponseWriter
	code  int
	wrote bool
}

func (w *codeWriter) WriteHeader(c int) {
	if !w.wrote && c >= 200 {
		w.code, w.wrote = c, true
	}
	w.ResponseWriter.WriteHeader(c)
}

func (w *codeWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

// Flush and Unwrap keep streaming answers working through this wrapper.
func (w *codeWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *codeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
