package pgstore

import (
	"context"
	"time"

	"github.com/ayushks1ngh/npci/core/metrics"
	"github.com/ayushks1ngh/npci/core/txnstate"
)

// outboxCountLimit bounds how many waiting events a scrape counts, so that
// looking at a long queue does not add to the load that made it long.
const outboxCountLimit = 10_000

// Metrics reports the connection pool, the outbox and unfinished payments to r.
// The database is only asked when somebody reads the metrics. The outbox and
// the unfinished payments belong to the cell, so every replica reports the same.
func (s *Store) Metrics(r *metrics.Registry) {
	r.Gauge("switch_db_connections_used", "Database connections in use.", func() float64 { return float64(s.pool.Stat().AcquiredConns()) })
	r.Gauge("switch_db_connections_max", "Database connections allowed.", func() float64 { return float64(s.pool.Stat().MaxConns()) })
	r.Gauge("switch_db_waits", "Times a query had to wait for a connection, since the start.", func() float64 { return float64(s.pool.Stat().EmptyAcquireCount()) })
	r.Gauge("switch_db_acquire_seconds", "Total time spent getting connections, since the start.", func() float64 { return s.pool.Stat().AcquireDuration().Seconds() })

	r.Gauges("switch_outbox_waiting", "Events not yet sent to the bus, counted up to 10000.", nil, func(ctx context.Context) ([]metrics.Sample, error) {
		var n int64
		err := s.pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM outbox WHERE relayed_at IS NULL LIMIT $1) w`, outboxCountLimit).Scan(&n)
		return []metrics.Sample{{Value: float64(n)}}, err
	})
	r.Gauges("switch_outbox_oldest_seconds", "Age of the oldest event not yet sent to the bus.", nil, func(ctx context.Context) ([]metrics.Sample, error) {
		var at *time.Time
		err := s.pool.QueryRow(ctx, `SELECT (SELECT at FROM outbox WHERE relayed_at IS NULL ORDER BY id LIMIT 1)`).Scan(&at)
		age := 0.0
		if at != nil {
			age = max(0, time.Since(*at).Seconds())
		}
		return []metrics.Sample{{Value: age}}, err
	})
	r.Gauges("switch_payments_unfinished", "Payments not in a final state, by state.", []string{"state"}, func(ctx context.Context) ([]metrics.Sample, error) {
		rows, err := s.pool.Query(ctx, `SELECT state, count(*) FROM txn WHERE state IN (1, 2, 3, 4, 5, 9, 10, 11) GROUP BY state`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []metrics.Sample
		for rows.Next() {
			var st int16
			var n int64
			if err := rows.Scan(&st, &n); err != nil {
				return nil, err
			}
			out = append(out, metrics.Sample{Value: float64(n), Labels: []string{txnstate.State(st).String()}})
		}
		return out, rows.Err()
	})
}
