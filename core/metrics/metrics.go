// Package metrics counts what a service does and shows it in the Prometheus
// text format, which every common monitoring system can read. It covers the
// three kinds this project needs (counters, gauges read at scrape time, and
// histograms) with no dependency. Labels must come from small fixed sets, such
// as a state or a bank id: never a transaction id, an address or a person.
//
// Every method works on a nil receiver and does nothing, so code can be
// instrumented without asking whether metrics are on.
package metrics

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Registry holds a service's metrics.
type Registry struct {
	mu     sync.Mutex
	names  map[string]bool
	series []writer
}

type writer interface {
	write(ctx context.Context, w *bufio.Writer)
}

// New returns a registry that already reports goroutines and memory.
func New() *Registry {
	r := &Registry{names: map[string]bool{}}
	r.Gauge("process_goroutines", "Goroutines running.", func() float64 { return float64(runtime.NumGoroutine()) })
	r.Gauge("process_heap_bytes", "Heap memory in use.", func() float64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return float64(m.HeapInuse)
	})
	return r
}

func (r *Registry) add(name string, w writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names[name] {
		panic("metrics: " + name + " registered twice")
	}
	r.names[name] = true
	r.series = append(r.series, w)
}

// Counter registers a counter that only goes up, split by the given labels.
func (r *Registry) Counter(name, help string, labels ...string) *Counter {
	if r == nil {
		return nil
	}
	c := &Counter{name: name, help: help, labels: labels, vals: map[string]*atomic.Int64{}}
	if len(labels) == 0 {
		c.at(nil) // show zero before the first event, so a rate can be taken from it
	}
	r.add(name, c)
	return c
}

// Counter is a count of events.
type Counter struct {
	name, help string
	labels     []string
	mu         sync.RWMutex
	vals       map[string]*atomic.Int64
}

func (c *Counter) at(values []string) *atomic.Int64 {
	k := labelText(c.labels, values)
	c.mu.RLock()
	v := c.vals[k]
	c.mu.RUnlock()
	if v != nil {
		return v
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if v = c.vals[k]; v == nil {
		v = &atomic.Int64{}
		c.vals[k] = v
	}
	return v
}

// Inc adds one to the series with these label values.
func (c *Counter) Inc(values ...string) { c.Add(1, values...) }

// Add adds n to the series with these label values.
func (c *Counter) Add(n int64, values ...string) {
	if c != nil {
		c.at(values).Add(n)
	}
}

// Value is the current count, for tests.
func (c *Counter) Value(values ...string) int64 {
	if c == nil {
		return 0
	}
	return c.at(values).Load()
}

func (c *Counter) write(_ context.Context, w *bufio.Writer) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	head(w, c.name, c.help, "counter")
	for _, k := range sortedKeys(c.vals) {
		fmt.Fprintf(w, "%s%s %d\n", c.name, braces(k), c.vals[k].Load())
	}
}

// Gauge registers a value read when the metrics are asked for.
func (r *Registry) Gauge(name, help string, read func() float64) {
	if r != nil {
		r.add(name, gauge{name, help, read})
	}
}

type gauge struct {
	name, help string
	read       func() float64
}

func (g gauge) write(_ context.Context, w *bufio.Writer) {
	head(w, g.name, g.help, "gauge")
	fmt.Fprintf(w, "%s %s\n", g.name, num(g.read()))
}

// Sample is one gauge value with its label values.
type Sample struct {
	Value  float64
	Labels []string
}

// Gauges registers a set of values read together when the metrics are asked
// for, such as rows counted by a database query. ctx ends when the request
// does; on an error the metric is left out of that answer instead of being
// shown as zero.
func (r *Registry) Gauges(name, help string, labels []string, read func(context.Context) ([]Sample, error)) {
	if r != nil {
		r.add(name, gauges{name, help, labels, read})
	}
}

type gauges struct {
	name, help string
	labels     []string
	read       func(context.Context) ([]Sample, error)
}

func (g gauges) write(ctx context.Context, w *bufio.Writer) {
	vals, err := g.read(ctx)
	if err != nil {
		return
	}
	head(w, g.name, g.help, "gauge")
	for _, s := range vals {
		fmt.Fprintf(w, "%s%s %s\n", g.name, braces(labelText(g.labels, s.Labels)), num(s.Value))
	}
}

// Seconds are histogram limits that suit network calls and database waits.
var Seconds = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Histogram registers a distribution of durations, split by the given labels.
func (r *Registry) Histogram(name, help string, limits []float64, labels ...string) *Histogram {
	if r == nil {
		return nil
	}
	h := &Histogram{name: name, help: help, labels: labels, limits: limits, vals: map[string]*hist{}}
	r.add(name, h)
	return h
}

// Histogram counts durations into buckets.
type Histogram struct {
	name, help string
	labels     []string
	limits     []float64
	mu         sync.Mutex
	vals       map[string]*hist
}

type hist struct {
	buckets []int64
	count   int64
	sum     float64
}

// Observe records one duration.
func (h *Histogram) Observe(d time.Duration, values ...string) {
	if h == nil {
		return
	}
	k, s := labelText(h.labels, values), d.Seconds()
	i := sort.SearchFloat64s(h.limits, s) // the first limit that is not below s
	h.mu.Lock()
	defer h.mu.Unlock()
	v := h.vals[k]
	if v == nil {
		v = &hist{buckets: make([]int64, len(h.limits))}
		h.vals[k] = v
	}
	if i < len(v.buckets) {
		v.buckets[i]++
	}
	v.count++
	v.sum += s
}

func (h *Histogram) write(_ context.Context, w *bufio.Writer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	head(w, h.name, h.help, "histogram")
	for _, k := range sortedKeys(h.vals) {
		v, sep, total := h.vals[k], "", int64(0)
		if k != "" {
			sep = ","
		}
		for i, l := range h.limits {
			total += v.buckets[i]
			fmt.Fprintf(w, "%s_bucket{%s%sle=\"%s\"} %d\n", h.name, k, sep, num(l), total)
		}
		fmt.Fprintf(w, "%s_bucket{%s%sle=\"+Inf\"} %d\n", h.name, k, sep, v.count)
		fmt.Fprintf(w, "%s_sum%s %s\n%s_count%s %d\n", h.name, braces(k), num(v.sum), h.name, braces(k), v.count)
	}
}

// Write writes every metric in the text format.
func (r *Registry) Write(ctx context.Context, out io.Writer) error {
	r.mu.Lock()
	all := append([]writer(nil), r.series...)
	r.mu.Unlock()
	w := bufio.NewWriter(out)
	for _, s := range all {
		s.write(ctx, w)
	}
	return w.Flush()
}

// Handler answers GET /metrics.
func (r *Registry) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
		defer cancel()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		r.Write(ctx, w)
	})
	return mux
}

// FromEnv returns a registry served on METRICS_ADDR, or nil when that is not
// set. The metrics have a port of their own, so that whatever exposes the
// service's main port to the world never exposes them.
func FromEnv(getenv func(string) string, log *slog.Logger) *Registry {
	addr := getenv("METRICS_ADDR")
	if addr == "" {
		return nil
	}
	r := New()
	srv := &http.Server{Addr: addr, Handler: r.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		// Monitoring must never take the service down with it.
		log.Error("metrics stopped", "addr", addr, "err", srv.ListenAndServe().Error())
	}()
	log.Info("metrics listening", "addr", addr)
	return r
}

func head(w *bufio.Writer, name, help, kind string) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

var escape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func labelText(names, values []string) string {
	if len(names) != len(values) {
		panic(fmt.Sprintf("metrics: %d label values for %d labels", len(values), len(names)))
	}
	var b strings.Builder
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(n + `="` + escape.Replace(values[i]) + `"`)
	}
	return b.String()
}

func braces(labels string) string {
	if labels == "" {
		return ""
	}
	return "{" + labels + "}"
}

func num(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
