package trace

import (
	"context"
	"encoding/hex"
	"net/http"
	"strings"
)

// Header is the W3C Trace Context header.
const Header = "Traceparent"

// Format renders a span context as a traceparent value.
func Format(c SpanContext) string {
	flags := "00"
	if c.Sampled {
		flags = "01"
	}
	return "00-" + c.Trace.String() + "-" + c.Span.String() + "-" + flags
}

// Parse reads a traceparent value; ok is false for anything malformed, which a
// caller must treat as "no parent" and never as an error.
func Parse(v string) (c SpanContext, ok bool) {
	p := strings.Split(strings.TrimSpace(v), "-")
	if len(p) < 4 || p[0] != "00" || len(p[1]) != 32 || len(p[2]) != 16 || len(p[3]) != 2 {
		return c, false
	}
	if _, err := hex.Decode(c.Trace[:], []byte(p[1])); err != nil {
		return SpanContext{}, false
	}
	if _, err := hex.Decode(c.Span[:], []byte(p[2])); err != nil {
		return SpanContext{}, false
	}
	var f [1]byte
	if _, err := hex.Decode(f[:], []byte(p[3])); err != nil {
		return SpanContext{}, false
	}
	c.Sampled = f[0]&1 == 1
	if !c.Valid() {
		return SpanContext{}, false
	}
	return c, true
}

// Inject writes the span context into outgoing headers.
func Inject(h http.Header, c SpanContext) {
	if c.Valid() {
		h.Set(Header, Format(c))
	}
}

// Extract reads the span context from incoming headers.
func Extract(h http.Header) (SpanContext, bool) { return Parse(h.Get(Header)) }

// Traceparent is the traceparent value of the span in ctx, or "" when there is
// none (tracing off, or no span started), so it can be stored or sent as is.
func Traceparent(ctx context.Context) string {
	c := FromContext(ctx).Context()
	if !c.Valid() {
		return ""
	}
	return Format(c)
}
