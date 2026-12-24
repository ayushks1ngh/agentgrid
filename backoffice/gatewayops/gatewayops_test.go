package gatewayops

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func psp(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestSummariesAskEachPSPWithTheTokenAndReportEachOnItsOwn(t *testing.T) {
	var gotAuth, gotPath string
	good := psp(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.Write([]byte(`{"orderTotals":{"PAID":2}}`))
	})
	refused := psp(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "the token ops-secret is wrong", 401) })
	off := psp(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	broken := psp(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html>not json")) })
	boom := psp(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "stack trace with ops-secret", 500) })
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close()

	s := &Source{Token: "ops-secret", PSPs: map[string]string{"c-good": good + "/", "d-refused": refused, "e-off": off, "f-broken": broken, "g-boom": boom, "h-down": downURL}}
	got := s.Summaries(context.Background())
	if len(got) != 6 {
		t.Fatalf("%d results", len(got))
	}
	if gotAuth != "Bearer ops-secret" || gotPath != "/gw/ops/summary" {
		t.Fatalf("the request: %q %q", gotAuth, gotPath)
	}
	if got[0].PSP != "c-good" || string(got[0].Summary) != `{"orderTotals":{"PAID":2}}` || got[0].Error != "" {
		t.Fatalf("the good one: %+v", got[0])
	}
	want := map[string]string{"d-refused": "refused the operator token", "e-off": "not turned on", "f-broken": "unreadable", "g-boom": "HTTP 500", "h-down": "could not be reached"}
	for _, r := range got[1:] {
		if !strings.Contains(r.Error, want[r.PSP]) || r.Summary != nil {
			t.Errorf("%s: %+v", r.PSP, r)
		}
		// An error is a reason, never text from the PSP, the token or an address.
		if strings.Contains(r.Error, "ops-secret") || strings.Contains(r.Error, "127.0.0.1") || strings.Contains(r.Error, "stack trace") {
			t.Errorf("%s: the error leaks: %q", r.PSP, r.Error)
		}
	}
}

func TestASlowPSPDoesNotHoldTheConsoleForever(t *testing.T) {
	slow := psp(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(2 * time.Second) })
	s := &Source{Token: "t", PSPs: map[string]string{"slow": slow}, Timeout: 50 * time.Millisecond}
	start := time.Now()
	got := s.Summaries(context.Background())
	if time.Since(start) > time.Second || got[0].Error != "could not be reached" {
		t.Fatalf("%v %+v", time.Since(start), got)
	}
}

func TestAHugeAnswerIsRefused(t *testing.T) {
	big := psp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"x":"` + strings.Repeat("a", 2<<20) + `"}`))
	})
	s := &Source{Token: "t", PSPs: map[string]string{"big": big}}
	if got := s.Summaries(context.Background()); !strings.Contains(got[0].Error, "unreadable") {
		t.Fatalf("%+v", got[0])
	}
}
