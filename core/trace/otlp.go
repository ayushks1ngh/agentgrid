package trace

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// OTLP exports spans to any OpenTelemetry collector (or Jaeger, Tempo, a cloud
// vendor's endpoint) over OTLP/HTTP with the JSON encoding, using only the
// standard library, so no core binary depends on a vendor SDK. Spans go into a
// bounded queue; when it is full, or the collector is down, spans are dropped
// and counted. Nothing here can slow or fail a payment.
type OTLP struct {
	Endpoint string // e.g. http://otel-collector:4318/v1/traces
	Service  string
	Headers  map[string]string
	Client   *http.Client
	OnError  func(error) // optional; called at most once per failed batch

	queue   chan SpanData
	done    chan struct{}
	stopped chan struct{}
	dropped atomic.Int64
}

// NewOTLP starts the background sender. Close flushes and stops it.
func NewOTLP(endpoint, service string, queue int, every time.Duration) *OTLP {
	if queue <= 0 {
		queue = 2048
	}
	if every <= 0 {
		every = 2 * time.Second
	}
	o := &OTLP{
		Endpoint: endpoint, Service: service, Client: &http.Client{Timeout: 5 * time.Second},
		queue: make(chan SpanData, queue), done: make(chan struct{}), stopped: make(chan struct{}),
	}
	go o.run(every)
	return o
}

// Dropped is how many spans were thrown away (queue full or send failed).
func (o *OTLP) Dropped() int64 { return o.dropped.Load() }

func (o *OTLP) Export(s SpanData) {
	select {
	case o.queue <- s:
	default:
		o.dropped.Add(1)
	}
}

// Close sends what is queued (bounded by ctx) and stops the sender.
func (o *OTLP) Close(ctx context.Context) {
	select {
	case <-o.done:
	default:
		close(o.done)
	}
	select {
	case <-o.stopped:
	case <-ctx.Done():
	}
}

func (o *OTLP) run(every time.Duration) {
	defer close(o.stopped)
	tk := time.NewTicker(every)
	defer tk.Stop()
	var batch []SpanData
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := o.send(batch); err != nil {
			o.dropped.Add(int64(len(batch)))
			if o.OnError != nil {
				o.OnError(err)
			}
		}
		batch = batch[:0]
	}
	for {
		select {
		case s := <-o.queue:
			batch = append(batch, s)
			if len(batch) >= 256 {
				flush()
			}
		case <-tk.C:
			flush()
		case <-o.done:
			for {
				select {
				case s := <-o.queue:
					batch = append(batch, s)
				default:
					flush()
					return
				}
			}
		}
	}
}

type otlpKV struct {
	Key   string         `json:"key"`
	Value map[string]any `json:"value"`
}

func str(k, v string) otlpKV { return otlpKV{k, map[string]any{"stringValue": v}} }

func (o *OTLP) send(spans []SpanData) error {
	out := make([]map[string]any, 0, len(spans))
	for _, s := range spans {
		attrs := make([]otlpKV, 0, len(s.Attrs))
		for k, v := range s.Attrs {
			attrs = append(attrs, str(k, v))
		}
		kind := 1 // internal
		switch s.Kind {
		case Server:
			kind = 2
		case Client:
			kind = 3
		}
		m := map[string]any{
			"traceId": s.Context.Trace.String(), "spanId": s.Context.Span.String(),
			"name": s.Name, "kind": kind,
			"startTimeUnixNano": strconv.FormatInt(s.Start.UnixNano(), 10),
			"endTimeUnixNano":   strconv.FormatInt(s.End.UnixNano(), 10),
			"attributes":        attrs,
		}
		if s.Parent.valid() {
			m["parentSpanId"] = s.Parent.String()
		}
		if s.Error != "" {
			m["status"] = map[string]any{"code": 2, "message": s.Error}
		}
		out = append(out, m)
	}
	body, err := json.Marshal(map[string]any{"resourceSpans": []any{map[string]any{
		"resource":   map[string]any{"attributes": []otlpKV{str("service.name", o.Service)}},
		"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "openupi"}, "spans": out}},
	}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, o.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range o.Headers {
		req.Header.Set(k, v)
	}
	resp, err := o.Client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return statusError(resp.StatusCode)
	}
	return nil
}
