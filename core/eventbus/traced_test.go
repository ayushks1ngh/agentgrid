package eventbus_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/trace"
)

func newTracer() (*trace.Tracer, *trace.Memory) {
	mem := &trace.Memory{}
	return trace.New("backoffice", mem, 1), mem
}

func TestTracedContinuesTheTraceTheMessageCarries(t *testing.T) {
	prod, prodMem := newTracer()
	ctx, root := prod.Start(context.Background(), "POST /pay", trace.Server)
	m := eventbus.WithTrace(ctx, eventbus.Message{Topic: "t", Key: "k"})
	root.End()
	if m.Headers[eventbus.HeaderTraceparent] == "" {
		t.Fatal("no traceparent set from a span in the context")
	}

	cons, consMem := newTracer()
	called := false
	h := eventbus.Traced(cons, "consume", func(ctx context.Context, m eventbus.Message) error {
		called = true
		if trace.Traceparent(ctx) == "" {
			t.Error("handler has no span in its context")
		}
		return nil
	})
	if err := h(context.Background(), m); err != nil || !called {
		t.Fatalf("called=%v err=%v", called, err)
	}
	got, want := consMem.Spans(), prodMem.Spans()
	if len(got) != 1 || len(want) != 1 {
		t.Fatalf("spans %d %d", len(got), len(want))
	}
	if got[0].Context.Trace != want[0].Context.Trace || got[0].Parent != want[0].Context.Span {
		t.Fatalf("consumer span is not a child of the producer's: %+v vs %+v", got[0], want[0])
	}
	if got[0].Attrs["messaging.topic"] != "t" {
		t.Fatalf("attrs %v", got[0].Attrs)
	}
}

func TestTracedMarksAFailedHandlerAndStillReturnsItsError(t *testing.T) {
	tr, mem := newTracer()
	boom := errors.New("boom")
	err := eventbus.Traced(tr, "c", func(context.Context, eventbus.Message) error { return boom })(context.Background(), eventbus.Message{})
	if !errors.Is(err, boom) {
		t.Fatalf("err %v", err)
	}
	if s := mem.Spans(); len(s) != 1 || s[0].Error == "" {
		t.Fatalf("spans %+v", s)
	}
}

func TestTracedIgnoresAMalformedHeaderAndIsInertWithoutATracer(t *testing.T) {
	tr, mem := newTracer()
	bad := eventbus.Message{Headers: map[string]string{eventbus.HeaderTraceparent: "garbage"}}
	if err := eventbus.Traced(tr, "c", func(context.Context, eventbus.Message) error { return nil })(context.Background(), bad); err != nil {
		t.Fatal(err)
	}
	if s := mem.Spans(); len(s) != 1 || s[0].Parent != (trace.SpanID{}) {
		t.Fatalf("a bad header should start a root span: %+v", s)
	}
	n := 0
	if err := eventbus.Traced(nil, "c", func(context.Context, eventbus.Message) error { n++; return nil })(context.Background(), bad); err != nil || n != 1 {
		t.Fatalf("nil tracer: n=%d err=%v", n, err)
	}
}

func TestWithTraceparentLeavesMessageAloneForNothingUsable(t *testing.T) {
	m := eventbus.Message{Topic: "t", Headers: map[string]string{"x": "y"}}
	for _, tp := range []string{"", "garbage"} {
		if got := eventbus.WithTraceparent(m, tp); len(got.Headers) != 1 {
			t.Fatalf("%q changed headers: %v", tp, got.Headers)
		}
	}
	got := eventbus.WithTraceparent(m, "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	if got.Headers["x"] != "y" || got.Headers[eventbus.HeaderTraceparent] == "" || len(m.Headers) != 1 {
		t.Fatalf("headers %v (original %v)", got.Headers, m.Headers)
	}
}
