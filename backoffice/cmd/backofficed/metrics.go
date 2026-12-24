package main

import (
	"context"
	"strings"

	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/metrics"
)

// instrument reports what waits for the back office or for a person. Each number is read when
// it is asked for. No label names a person, a shop or a transaction.
func instrument(r *metrics.Registry, proj *reconciliation.Projection, hub *notify.Hub, exc reconciliation.ExceptionStore,
	disputes dispute.Store, incidents incident.Store, proposals proposal.Store, cycles settlement.Store) {
	if r == nil {
		return
	}
	r.Gauges("backoffice_transactions", "Transactions seen, by their state now.", []string{"state"}, func(context.Context) ([]metrics.Sample, error) {
		var out []metrics.Sample
		for s, n := range proj.States() {
			out = append(out, metrics.Sample{Labels: []string{strings.TrimPrefix(s.String(), "TXN_STATE_")}, Value: float64(n)})
		}
		return out, nil
	})
	r.Gauge("backoffice_notifications_waiting", "Results a PSP could not be told yet.", func() float64 { return float64(hub.Pending()) })
	r.Gauge("backoffice_notifications_given_up", "Results no PSP took, since this process started.", func() float64 { return float64(len(hub.DeadLetters())) })
	// open reports how many of something are open; a store that cannot be read leaves it out.
	open := func(name, help string, count func(context.Context) (int, error)) {
		r.Gauges(name, help, nil, func(ctx context.Context) ([]metrics.Sample, error) {
			n, err := count(ctx)
			return []metrics.Sample{{Value: float64(n)}}, err
		})
	}
	open("backoffice_exceptions_open", "Differences between the switch and the banks or shops that nobody has resolved.", func(ctx context.Context) (int, error) {
		l, err := exc.List(ctx, reconciliation.StatusOpen)
		return len(l), err
	})
	open("backoffice_incidents_open", "Open incidents.", func(ctx context.Context) (int, error) {
		l, err := incidents.List(ctx, incident.StatusOpen)
		return len(l), err
	})
	open("backoffice_proposals_pending", "Agents' proposals waiting for a decision.", func(ctx context.Context) (int, error) {
		l, err := proposals.List(ctx, proposal.StatusPending)
		return len(l), err
	})
	open("backoffice_settlement_cycles_open", "Settlement cycles with payments in them, not closed yet.", func(ctx context.Context) (int, error) {
		l, err := cycles.Open(ctx)
		return len(l), err
	})
	r.Gauges("backoffice_disputes", "Disputes, by status.", []string{"status"}, func(ctx context.Context) ([]metrics.Sample, error) {
		l, err := disputes.List(ctx, "")
		if err != nil {
			return nil, err
		}
		by := map[string]int{}
		for _, d := range l {
			by[string(d.Status)]++
		}
		var out []metrics.Sample
		for s, n := range by {
			out = append(out, metrics.Sample{Labels: []string{s}, Value: float64(n)})
		}
		return out, nil
	})
}
