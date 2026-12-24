package trace

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// FromEnv builds a tracer from the environment. TRACE_EXPORTER is `off`
// (default, and a nil tracer), `log`, `otlp`, or a comma list of those.
// TRACE_OTLP_ENDPOINT is required for `otlp` (an http(s) URL ending in
// /v1/traces); TRACE_SAMPLE is the fraction of new traces recorded, default 1.
// The returned close function flushes the exporters and is always non-nil.
func FromEnv(getenv func(string) string, service string, log *slog.Logger) (*Tracer, func(), error) {
	noop := func() {}
	spec := strings.TrimSpace(getenv("TRACE_EXPORTER"))
	if spec == "" || spec == "off" {
		return nil, noop, nil
	}
	sample := 1.0
	if v := getenv("TRACE_SAMPLE"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 0 || f > 1 {
			return nil, noop, fmt.Errorf("trace: TRACE_SAMPLE %q must be a number from 0 to 1", v)
		}
		sample = f
	}
	var exps Multi
	var closers []func()
	for _, name := range strings.Split(spec, ",") {
		switch strings.TrimSpace(name) {
		case "log":
			exps = append(exps, LogExporter{Log: log})
		case "otlp":
			ep := getenv("TRACE_OTLP_ENDPOINT")
			if !strings.HasPrefix(ep, "http://") && !strings.HasPrefix(ep, "https://") {
				return nil, noop, fmt.Errorf("trace: TRACE_EXPORTER=otlp needs TRACE_OTLP_ENDPOINT as an http(s) URL, got %q", ep)
			}
			o := NewOTLP(ep, service, 0, 0)
			first := true
			o.OnError = func(err error) {
				if first { // one line, not one per batch
					first = false
					log.Warn("trace export failing; spans are being dropped", "error", err.Error())
				}
			}
			exps = append(exps, o)
			closers = append(closers, func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				o.Close(ctx)
			})
		default:
			return nil, noop, fmt.Errorf("trace: unknown TRACE_EXPORTER %q (use off, log or otlp)", name)
		}
	}
	log.Info("tracing on", "exporter", spec, "sample", sample)
	return New(service, exps, sample), func() {
		for _, c := range closers {
			c()
		}
	}, nil
}
