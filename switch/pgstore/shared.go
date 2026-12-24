package pgstore

import (
	"context"
	"hash/fnv"
	"time"

	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/jackc/pgx/v5"
)

// RiskCounter is the velocity counter in Postgres, shared by every replica.
// It implements risk.Counter.
type RiskCounter struct{ s *Store }

var _ risk.Counter = (*RiskCounter)(nil)

// RiskCounter returns the shared velocity counter.
func (s *Store) RiskCounter() *RiskCounter { return &RiskCounter{s} }

// Record counts one attempt. A per-payer advisory lock makes read-then-insert
// atomic for that payer across replicas, so two simultaneous attempts cannot
// both miss each other and slip past a limit. The payer's own expired rows are
// removed on the way.
func (c *RiskCounter) Record(ctx context.Context, payer string, at time.Time, keep time.Duration) ([]time.Time, error) {
	tx, err := c.s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	h := fnv.New64a()
	h.Write([]byte(payer))
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(h.Sum64())); err != nil {
		return nil, err
	}
	cutoff := at.Add(-keep)
	if _, err := tx.Exec(ctx, `DELETE FROM risk_attempt WHERE payer = $1 AND at <= $2`, payer, cutoff); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT at FROM risk_attempt WHERE payer = $1 ORDER BY at`, payer)
	if err != nil {
		return nil, err
	}
	prior, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (time.Time, error) {
		var t time.Time
		err := r.Scan(&t)
		return t.UTC(), err
	})
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO risk_attempt (payer, at) VALUES ($1, $2)`, payer, at); err != nil {
		return nil, err
	}
	return prior, tx.Commit(ctx)
}

// Prune removes attempts older than before, for payers who never came back.
func (c *RiskCounter) Prune(ctx context.Context, before time.Time) (int64, error) {
	tag, err := c.s.pool.Exec(ctx, `DELETE FROM risk_attempt WHERE at < $1`, before)
	return tag.RowsAffected(), err
}

// relayLockKey is the advisory lock the outbox relays of one cell share.
const relayLockKey = 7_240_010

// RelayLock is an orchestrator.Relay.Lock: it takes a session advisory lock on
// a dedicated connection, so of several replicas only one relays at a time. If
// that replica dies, Postgres releases the lock when its connection drops.
func (s *Store) RelayLock(ctx context.Context) (release func(), ok bool, err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, relayLockKey).Scan(&got); err != nil || !got {
		conn.Release()
		return nil, false, err
	}
	return func() {
		conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, relayLockKey)
		conn.Release()
	}, true, nil
}
