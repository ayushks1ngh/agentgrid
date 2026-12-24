package trace

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func spansByName(m *Memory) map[string]SpanData {
	out := map[string]SpanData{}
	for _, s := range m.Spans() {
		out[s.Name] = s
	}
	return out
}

func TestChildSharesTraceAndPointsAtParent(t *testing.T) {
	m := &Memory{}
	tr := New("svc", m, 1)
	ctx, a := tr.Start(context.Background(), "a", Internal)
	_, b := tr.Start(ctx, "b", Internal)
	b.End()
	a.End()
	s := spansByName(m)
	if s["a"].Context.Trace != s["b"].Context.Trace {
		t.Fatal("child is in another trace")
	}
	if s["b"].Parent != s["a"].Context.Span {
		t.Fatal("child does not name its parent")
	}
	if s["a"].Parent.valid() {
		t.Fatal("root has a parent")
	}
}

func TestTraceparentRoundTripAndGarbage(t *testing.T) {
	_, sp := New("s", &Memory{}, 1).Start(context.Background(), "x", Internal)
	c := sp.Context()
	got, ok := Parse(Format(c))
	if !ok || got != c {
		t.Fatalf("round trip: %v %v", got, ok)
	}
	for _, bad := range []string{"", "x", "00-zz-yy-01", "01-" + c.Trace.String() + "-" + c.Span.String() + "-01",
		"00-00000000000000000000000000000000-" + c.Span.String() + "-01",
		"00-" + c.Trace.String() + "-0000000000000000-01"} {
		if _, ok := Parse(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestPropagationAcrossHTTP(t *testing.T) {
	m := &Memory{}
	server := New("server", m, 1)
	client := New("client", m, 1)
	var sawHeader string
	srv := httptest.NewServer(server.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawHeader = r.Header.Get(Header)
		_, inner := server.Start(r.Context(), "work", Internal)
		inner.End()
	})))
	defer srv.Close()
	hc := &http.Client{Transport: client.Transport(nil)}
	ctx, root := client.Start(context.Background(), "root", Internal)
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/openupi.v1.X/Y", strings.NewReader("{}"))
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	root.End()
	if sawHeader == "" {
		t.Fatal("no traceparent reached the server")
	}
	s := m.Spans()
	if len(s) != 4 {
		t.Fatalf("want 4 spans (root, client call, server, work), got %d", len(s))
	}
	trace := s[0].Context.Trace
	for _, x := range s {
		if x.Context.Trace != trace {
			t.Fatalf("span %q is in another trace", x.Name)
		}
	}
	by := map[Kind]SpanData{}
	for _, x := range s {
		by[x.Kind] = x
	}
	if by[Server].Parent != by[Client].Context.Span {
		t.Fatal("server span is not a child of the client span")
	}
	if by[Server].Attrs["http.status_code"] != "200" {
		t.Fatalf("status attr: %v", by[Server].Attrs)
	}
}

func TestSampling(t *testing.T) {
	m := &Memory{}
	off := New("s", m, 0)
	ctx, a := off.Start(context.Background(), "a", Internal)
	_, b := off.Start(ctx, "b", Internal)
	b.End()
	a.End()
	if len(m.Spans()) != 0 {
		t.Fatal("sample 0 recorded spans")
	}
	// A sampled remote parent is always honoured, whatever the local ratio.
	_, p := New("up", &Memory{}, 1).Start(context.Background(), "p", Internal)
	ctx = WithRemoteParent(context.Background(), p.Context())
	_, c := off.Start(ctx, "child", Internal)
	c.End()
	if len(m.Spans()) != 1 {
		t.Fatal("a sampled parent must keep the trace whole")
	}
	// An unsampled remote parent is honoured too.
	un := p.Context()
	un.Sampled = false
	_, c2 := New("s", m, 1).Start(WithRemoteParent(context.Background(), un), "dropped", Internal)
	c2.End()
	if len(m.Spans()) != 1 {
		t.Fatal("an unsampled parent was recorded")
	}
}

func TestNilTracerIsHarmless(t *testing.T) {
	var tr *Tracer
	ctx, sp := tr.Start(context.Background(), "x", Internal)
	sp.SetAttr("a", "b")
	sp.SetError(errors.New("e"))
	sp.End()
	SetAttr(ctx, "a", "b")
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if tr.Handler(h) == nil || tr.Transport(nil) != nil {
		t.Fatal("nil tracer should pass through")
	}
}

func TestServerErrorMarksSpanButMalformedParentIsIgnored(t *testing.T) {
	m := &Memory{}
	tr := New("s", m, 1)
	h := tr.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set(Header, "garbage")
	h.ServeHTTP(httptest.NewRecorder(), req)
	s := m.Spans()
	if len(s) != 1 || s[0].Error == "" || s[0].Parent.valid() {
		t.Fatalf("%+v", s)
	}
}

func TestClientErrorIsRecorded(t *testing.T) {
	m := &Memory{}
	tr := New("s", m, 1)
	hc := &http.Client{Transport: tr.Transport(roundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("boom")
	})), Timeout: time.Second}
	if _, err := hc.Get("http://x/y"); err == nil {
		t.Fatal("want error")
	}
	if s := m.Spans(); len(s) != 1 || s[0].Error == "" {
		t.Fatalf("%+v", s)
	}
}

func TestOTLPSendsAndNeverBlocks(t *testing.T) {
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Store(string(b))
	}))
	defer srv.Close()
	o := NewOTLP(srv.URL, "switchd", 8, 20*time.Millisecond)
	tr := New("switchd", o, 1)
	ctx, a := tr.Start(context.Background(), "parent", Server)
	_, b := tr.Start(ctx, "child", Client)
	b.SetAttr("k", "v")
	b.SetError(errors.New("bad"))
	b.End()
	a.End()
	cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	o.Close(cctx)
	body, _ := got.Load().(string)
	var doc struct {
		ResourceSpans []struct {
			Resource   struct{ Attributes []otlpKV }
			ScopeSpans []struct{ Spans []map[string]any }
		}
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("%v in %q", err, body)
	}
	spans := doc.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 2 || doc.ResourceSpans[0].Resource.Attributes[0].Value["stringValue"] != "switchd" {
		t.Fatalf("%s", body)
	}
	for _, s := range spans {
		if s["name"] == "child" {
			if s["parentSpanId"] == nil || s["status"] == nil {
				t.Fatalf("child lost parent or status: %v", s)
			}
		}
	}

	// Queue full and collector gone: Export returns at once and counts drops.
	dead := NewOTLP("http://127.0.0.1:1/v1/traces", "s", 2, time.Hour)
	start := time.Now()
	for i := 0; i < 1000; i++ {
		dead.Export(SpanData{})
	}
	if time.Since(start) > time.Second || dead.Dropped() < 900 {
		t.Fatalf("export blocked or did not count drops: %v, %d", time.Since(start), dead.Dropped())
	}
}

func TestOTLPFailureIsCountedAndReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	var reported atomic.Int32
	o := NewOTLP(srv.URL, "s", 8, 10*time.Millisecond)
	o.OnError = func(error) { reported.Add(1) }
	o.Export(SpanData{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	o.Close(ctx)
	if o.Dropped() != 1 || reported.Load() != 1 {
		t.Fatalf("dropped %d reported %d", o.Dropped(), reported.Load())
	}
}

func TestFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if tr, _, err := FromEnv(env(nil), "s", log); err != nil || tr != nil {
		t.Fatal("unset must be off")
	}
	for _, bad := range []map[string]string{
		{"TRACE_EXPORTER": "zipkin"},
		{"TRACE_EXPORTER": "otlp"},
		{"TRACE_EXPORTER": "otlp", "TRACE_OTLP_ENDPOINT": "collector:4318"},
		{"TRACE_EXPORTER": "log", "TRACE_SAMPLE": "2"},
	} {
		if _, _, err := FromEnv(env(bad), "s", log); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	tr, closeFn, err := FromEnv(env(map[string]string{"TRACE_EXPORTER": "log,otlp", "TRACE_OTLP_ENDPOINT": "http://127.0.0.1:1/v1/traces"}), "s", log)
	if err != nil || !tr.On() {
		t.Fatal(err)
	}
	closeFn()
}
