package eventbus

import (
	"context"

	"github.com/ayushks1ngh/npci/core/trace"
)

// WithTrace returns m carrying the trace context of the span in ctx, if there
// is one, so the consumer can continue the trace.
func WithTrace(ctx context.Context, m Message) Message {
	return WithTraceparent(m, trace.Traceparent(ctx))
}

// WithTraceparent returns m carrying a stored traceparent (as saved with an
// outbox row). An empty or invalid value leaves m as it was.
func WithTraceparent(m Message, tp string) Message {
	if _, ok := trace.Parse(tp); !ok {
		return m
	}
	h := make(map[string]string, len(m.Headers)+1)
	for k, v := range m.Headers {
		h[k] = v
	}
	h[HeaderTraceparent] = tp
	m.Headers = h
	return m
}

// Traced wraps a handler so each message is processed inside a span named name
// that continues the trace the message carries. With a nil tracer, or a message
// without a trace, it behaves as the handler alone (a new trace starts only if
// the tracer samples one).
func Traced(tr *trace.Tracer, name string, h Handler) Handler {
	if !tr.On() {
		return h
	}
	return func(ctx context.Context, m Message) error {
		if sc, ok := trace.Parse(m.Headers[HeaderTraceparent]); ok {
			ctx = trace.WithRemoteParent(ctx, sc)
		}
		ctx, sp := tr.Start(ctx, name, trace.Internal)
		sp.SetAttr("messaging.topic", m.Topic)
		sp.SetAttr("messaging.key", m.Key)
		err := h(ctx, m)
		if err != nil {
			sp.SetError(err)
		}
		sp.End()
		return err
	}
}
