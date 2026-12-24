package trace

import (
	"log/slog"
	"sync"
)

// LogExporter writes each finished span as one structured log line. It is the
// development exporter: no collector needed.
type LogExporter struct{ Log *slog.Logger }

func (l LogExporter) Export(s SpanData) {
	attrs := []any{
		"trace", s.Context.Trace.String(), "span", s.Context.Span.String(),
		"name", s.Name, "service", s.Service, "ms", float64(s.End.Sub(s.Start).Microseconds()) / 1000,
	}
	if s.Parent.valid() {
		attrs = append(attrs, "parent", s.Parent.String())
	}
	if s.Error != "" {
		attrs = append(attrs, "error", s.Error)
	}
	for k, v := range s.Attrs {
		attrs = append(attrs, k, v)
	}
	l.Log.Info("span", attrs...)
}

// Memory keeps finished spans, for tests.
type Memory struct {
	mu    sync.Mutex
	spans []SpanData
}

func (m *Memory) Export(s SpanData) {
	m.mu.Lock()
	m.spans = append(m.spans, s)
	m.mu.Unlock()
}

// Spans returns a copy of what was exported.
func (m *Memory) Spans() []SpanData {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]SpanData(nil), m.spans...)
}

// Multi exports to several exporters.
type Multi []Exporter

func (m Multi) Export(s SpanData) {
	for _, e := range m {
		e.Export(s)
	}
}
