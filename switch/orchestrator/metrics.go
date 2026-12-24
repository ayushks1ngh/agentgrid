package orchestrator

import (
	"context"

	"github.com/ayushks1ngh/npci/core/metrics"
)

// instruments are nil until SetMetrics, and every method on them allows that.
type instruments struct {
	payments *metrics.Counter
	refused  *metrics.Counter
	paySecs  *metrics.Histogram
	legSecs  *metrics.Histogram
	legLost  *metrics.Counter
}

// SetMetrics reports what the switch does to r. Call it before serving; r may be nil.
func (o *Orchestrator) SetMetrics(r *metrics.Registry) {
	if r == nil {
		return
	}
	o.m = instruments{
		payments: r.Counter("switch_payments_total", "Payments answered, by the state and code they were answered with.", "state", "code"),
		refused:  r.Counter("switch_payments_refused_total", "Payments refused before they started: busy, bank_busy or bank_down.", "reason"),
		paySecs:  r.Histogram("switch_payment_seconds", "Time to answer a new payment.", metrics.Seconds),
		legSecs:  r.Histogram("switch_bank_call_seconds", "Time a bank took to answer.", metrics.Seconds, "bank", "call"),
		legLost:  r.Counter("switch_bank_calls_lost_total", "Bank calls that got no answer.", "bank", "call"),
	}
	r.Gauge("switch_payments_in_flight", "Payments in progress in this process.", func() float64 { return float64(o.gate.total.Load()) })
	r.Gauges("switch_bank_down", "Banks new payments are being declined for, because they stopped answering.", []string{"bank"},
		func(context.Context) ([]metrics.Sample, error) {
			var out []metrics.Sample
			for _, id := range o.gate.banksDown() {
				out = append(out, metrics.Sample{Value: 1, Labels: []string{id}})
			}
			return out, nil
		})
}
