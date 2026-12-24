package trace

import (
	"net/http"
	"strconv"
)

// Handler traces every request to next: a server span that continues the
// caller's trace when it sent a valid traceparent. Put it outermost, outside
// signature verification, so refused calls are traced too. With a nil tracer it
// returns next unchanged.
func (t *Tracer) Handler(next http.Handler) http.Handler {
	if t == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r) // probes would drown the real traces
			return
		}
		ctx := r.Context()
		if sc, ok := Extract(r.Header); ok {
			ctx = WithRemoteParent(ctx, sc)
		}
		ctx, sp := t.Start(ctx, r.Method+" "+r.URL.Path, Server)
		defer sp.End()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(ctx))
		code := sw.code
		if code == 0 {
			code = http.StatusOK
		}
		sp.SetAttr("http.status_code", strconv.Itoa(code))
		if code >= 500 {
			sp.SetError(statusError(code))
		}
	})
}

type statusError int

func (s statusError) Error() string { return "http status " + strconv.Itoa(int(s)) }

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) {
	if s.code == 0 {
		s.code = c
	}
	s.ResponseWriter.WriteHeader(c)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Transport traces every outgoing request as a client span and injects the
// traceparent header. Put it outermost, outside signing, so the span covers
// reply verification. With a nil tracer it returns base unchanged.
func (t *Tracer) Transport(base http.RoundTripper) http.RoundTripper {
	if t == nil {
		return base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		ctx, sp := t.Start(req.Context(), req.Method+" "+req.URL.Path, Client)
		defer sp.End()
		sp.SetAttr("peer", req.URL.Host)
		out := req.Clone(ctx)
		Inject(out.Header, sp.Context())
		resp, err := base.RoundTrip(out)
		if err != nil {
			sp.SetError(err)
			return nil, err
		}
		sp.SetAttr("http.status_code", strconv.Itoa(resp.StatusCode))
		if resp.StatusCode >= 500 {
			sp.SetError(statusError(resp.StatusCode))
		}
		return resp, nil
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
