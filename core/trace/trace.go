// Package trace is a small distributed-tracing port: spans, W3C `traceparent`
// propagation, and an Exporter. It uses only the standard library so every
// plane can depend on it, and it never sits in the way of a payment: a full
// queue or a dead collector drops spans, it does not slow or fail a call.
package trace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

type TraceID [16]byte
type SpanID [8]byte

func (t TraceID) String() string { return hex.EncodeToString(t[:]) }
func (s SpanID) String() string  { return hex.EncodeToString(s[:]) }
func (t TraceID) valid() bool    { return t != TraceID{} }
func (s SpanID) valid() bool     { return s != SpanID{} }

// SpanContext is what crosses a process boundary.
type SpanContext struct {
	Trace   TraceID
	Span    SpanID
	Sampled bool
}

func (c SpanContext) Valid() bool { return c.Trace.valid() && c.Span.valid() }

type Kind int

const (
	Internal Kind = iota
	Server
	Client
)

// SpanData is a finished span, handed to an Exporter.
type SpanData struct {
	Service string
	Name    string
	Kind    Kind
	Context SpanContext
	Parent  SpanID // zero for a root span
	Start   time.Time
	End     time.Time
	Attrs   map[string]string
	Error   string // empty when the span succeeded
}

// Exporter receives finished, sampled spans. Export must not block.
type Exporter interface {
	Export(SpanData)
}

// Span is one timed step. All methods are safe on a nil Span.
type Span interface {
	Context() SpanContext
	SetAttr(key, value string)
	// SetError marks the span failed. It does not end it.
	SetError(err error)
	End()
}

// Tracer starts spans. A nil *Tracer is a valid no-op tracer.
type Tracer struct {
	service string
	exp     Exporter
	sample  float64
}

// New returns a tracer for a service. sample is the fraction of new traces
// recorded (1 = all); a span whose parent was sampled is always recorded, so
// one trace is never half-kept.
func New(service string, exp Exporter, sample float64) *Tracer {
	if exp == nil {
		return nil
	}
	return &Tracer{service: service, exp: exp, sample: sample}
}

// On reports whether the tracer records anything.
func (t *Tracer) On() bool { return t != nil }

type ctxKey struct{}
type remoteKey struct{}

type span struct {
	tr     *Tracer
	data   SpanData
	mu     sync.Mutex
	ended  bool
	record bool
}

// Start begins a span as a child of whatever span (or remote parent) is in ctx.
// With a nil tracer it returns ctx and a no-op span.
func (t *Tracer) Start(ctx context.Context, name string, kind Kind) (context.Context, Span) {
	if t == nil {
		return ctx, nopSpan{}
	}
	var parent SpanContext
	if p, ok := ctx.Value(ctxKey{}).(*span); ok {
		parent = p.data.Context
	} else if r, ok := ctx.Value(remoteKey{}).(SpanContext); ok {
		parent = r
	}
	sc := SpanContext{Span: newSpanID()}
	var parentID SpanID
	if parent.Valid() {
		sc.Trace, sc.Sampled, parentID = parent.Trace, parent.Sampled, parent.Span
	} else {
		sc.Trace = newTraceID()
		sc.Sampled = t.sample >= 1 || (t.sample > 0 && randFloat() < t.sample)
	}
	s := &span{tr: t, record: sc.Sampled, data: SpanData{
		Service: t.service, Name: name, Kind: kind, Context: sc, Parent: parentID, Start: time.Now(),
	}}
	return context.WithValue(ctx, ctxKey{}, s), s
}

func (s *span) Context() SpanContext { return s.data.Context }

func (s *span) SetAttr(k, v string) {
	if !s.record {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	if s.data.Attrs == nil {
		s.data.Attrs = map[string]string{}
	}
	s.data.Attrs[k] = v
}

func (s *span) SetError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		s.data.Error = err.Error()
	}
}

func (s *span) End() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.data.End = time.Now()
	d := s.data
	s.mu.Unlock()
	if s.record {
		s.tr.exp.Export(d)
	}
}

type nopSpan struct{}

func (nopSpan) Context() SpanContext   { return SpanContext{} }
func (nopSpan) SetAttr(string, string) {}
func (nopSpan) SetError(error)         {}
func (nopSpan) End()                   {}

// FromContext returns the current span, or a no-op span.
func FromContext(ctx context.Context) Span {
	if s, ok := ctx.Value(ctxKey{}).(*span); ok {
		return s
	}
	return nopSpan{}
}

// SetAttr sets an attribute on the current span, if any. Never put secrets,
// PINs or free text typed by a customer in an attribute.
func SetAttr(ctx context.Context, key, value string) { FromContext(ctx).SetAttr(key, value) }

// WithRemoteParent makes ctx continue a trace that started in another process.
func WithRemoteParent(ctx context.Context, sc SpanContext) context.Context {
	if !sc.Valid() {
		return ctx
	}
	return context.WithValue(ctx, remoteKey{}, sc)
}

func newTraceID() (t TraceID) { mustRand(t[:]); return }
func newSpanID() (s SpanID)   { mustRand(s[:]); return }

func mustRand(b []byte) {
	for {
		if _, err := rand.Read(b); err != nil {
			panic("trace: no randomness: " + err.Error())
		}
		for _, x := range b {
			if x != 0 {
				return
			}
		}
	}
}

func randFloat() float64 {
	var b [8]byte
	mustRand(b[:])
	var n uint64
	for _, x := range b {
		n = n<<8 | uint64(x)
	}
	return float64(n>>11) / (1 << 53)
}
