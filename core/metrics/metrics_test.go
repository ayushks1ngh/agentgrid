package metrics

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func text(t *testing.T, r *Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	return rec.Body.String()
}

func TestTheTextFormat(t *testing.T) {
	r := New()
	c := r.Counter("pay_total", "Payments.", "state")
	c.Inc("SUCCESS")
	c.Add(2, `a"b`)
	r.Counter("quiet_total", "Never happened.")
	r.Gauges("queue", "Waiting.", []string{"kind"}, func(context.Context) ([]Sample, error) {
		return []Sample{{Value: 3, Labels: []string{"out"}}}, nil
	})
	h := r.Histogram("wait_seconds", "Waits.", []float64{0.1, 1}, "leg")
	h.Observe(100*time.Millisecond, "debit") // a value equal to a limit belongs in that bucket
	h.Observe(500*time.Millisecond, "debit")
	h.Observe(time.Minute, "debit")
	got := text(t, r)
	for _, want := range []string{
		"# TYPE pay_total counter\n", `pay_total{state="SUCCESS"} 1`, `pay_total{state="a\"b"} 2`, "\nquiet_total 0\n",
		`queue{kind="out"} 3`, `wait_seconds_bucket{leg="debit",le="0.1"} 1`, `wait_seconds_bucket{leg="debit",le="1"} 2`,
		`wait_seconds_bucket{leg="debit",le="+Inf"} 3`, `wait_seconds_count{leg="debit"} 3`, "process_goroutines ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
}

// A failed read must not look like an empty queue.
func TestAReadThatFailsIsLeftOutNotShownAsZero(t *testing.T) {
	r := New()
	r.Gauges("queue", "Waiting.", nil, func(context.Context) ([]Sample, error) { return nil, errors.New("down") })
	if got := text(t, r); strings.Contains(got, "queue") {
		t.Fatal(got)
	}
}

func TestNothingIsRecordedWithoutARegistry(t *testing.T) {
	var r *Registry
	r.Counter("a", "").Inc()
	r.Histogram("b", "", Seconds, "x").Observe(time.Second, "y")
	r.Gauge("c", "", nil)
	r.Gauges("d", "", nil, nil)
}
