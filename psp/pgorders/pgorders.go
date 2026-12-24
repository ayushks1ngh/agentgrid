// Package pgorders keeps the merchant gateway's orders in PostgreSQL (ADR-032), so
// an order, its phone code's limits and the webhook still owed survive a restart.
// It implements app.OrderStore. The table is created on first use; the PSP has no
// other tables and no migration history to keep.
package pgorders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/ayushks1ngh/npci/core/metrics"
	"github.com/ayushks1ngh/npci/psp/app"
	"github.com/ayushks1ngh/npci/psp/ha"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `
CREATE TABLE IF NOT EXISTS gw_order (
    id          text        PRIMARY KEY,
    merchant_id text        NOT NULL,
    order_ref   text        NOT NULL,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    doc         jsonb       NOT NULL,
    test        boolean     NOT NULL DEFAULT false
);
CREATE TABLE IF NOT EXISTS gw_doc (
    kind       text        NOT NULL,
    id         text        NOT NULL,
    doc        jsonb       NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (kind, id)
);
ALTER TABLE gw_doc ADD COLUMN IF NOT EXISTS expires_at timestamptz; -- null: kept for good
CREATE INDEX IF NOT EXISTS gw_doc_newest ON gw_doc (kind, updated_at DESC);
CREATE INDEX IF NOT EXISTS gw_doc_expiry ON gw_doc (expires_at) WHERE expires_at IS NOT NULL;
-- Which copy of the PSP leads (ADR-109). The epoch has a table of its own because every write of a
-- leader takes a share lock on it: the lease is renewed every few seconds and must not wait for them.
CREATE TABLE IF NOT EXISTS psp_epoch (id int PRIMARY KEY, epoch bigint NOT NULL);
CREATE TABLE IF NOT EXISTS psp_lease (id int PRIMARY KEY, holder text NOT NULL, address text NOT NULL, expires_at timestamptz NOT NULL);
INSERT INTO psp_epoch VALUES (1, 0) ON CONFLICT DO NOTHING;
INSERT INTO psp_lease VALUES (1, '', '', '-infinity') ON CONFLICT DO NOTHING;
-- A shop may use the same order id once in test mode and once live (ADR-048). The first
-- version of the table allowed it only once, so a database made by it is moved over here.
DO $$ BEGIN
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns
                   WHERE table_schema = current_schema() AND table_name = 'gw_order' AND column_name = 'test') THEN
        ALTER TABLE gw_order ADD COLUMN test boolean NOT NULL DEFAULT false;
        UPDATE gw_order SET test = true WHERE doc->>'test' = 'true';
    END IF;
END $$;
CREATE UNIQUE INDEX IF NOT EXISTS gw_order_shop_ref ON gw_order (merchant_id, test, order_ref);
ALTER TABLE gw_order DROP CONSTRAINT IF EXISTS gw_order_merchant_id_order_ref_key`

// Store is the PostgreSQL OrderStore.
type Store struct {
	pool  *pgxpool.Pool
	epoch atomic.Int64 // the leadership this process writes under; 0 when only one copy runs
	saves atomic.Int64
}

// Connect opens a pool and creates the table, retrying while the database is not
// yet accepting connections (a service often starts before its database).
func Connect(ctx context.Context, url string, wait time.Duration) (*Store, error) {
	deadline := time.Now().Add(wait)
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 3*time.Second) {
		s, err := connectOnce(ctx, url)
		if err == nil {
			return s, nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
	}
}

func connectOnce(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	s := &Store{pool: pool}
	if err := s.Migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("pgorders: creating the table: %w", err)
	}
	return s, nil
}

// New wraps an open pool whose table already exists (Migrate creates it).
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Metrics reports the connection pool to r.
func (s *Store) Metrics(r *metrics.Registry) {
	r.Gauge("psp_db_connections_used", "Database connections in use.", func() float64 { return float64(s.pool.Stat().AcquiredConns()) })
	r.Gauge("psp_db_connections_max", "Database connections allowed.", func() float64 { return float64(s.pool.Stat().MaxConns()) })
	r.Gauge("psp_db_waits", "Times a query had to wait for a connection, since the start.", func() float64 { return float64(s.pool.Stat().EmptyAcquireCount()) })
}

// Migrate creates the table if it is not there.
func (s *Store) Migrate(ctx context.Context) error {
	// psp_lease is the newest part, and all of it is made in one transaction: where that table is,
	// there is nothing to do. The ALTERs below would otherwise wait for a running backup at every
	// start, and hold up the leader's writes while they wait.
	var done bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('psp_lease') IS NOT NULL`).Scan(&done); err != nil || done {
		return err
	}
	// Two copies may start at the same moment, and CREATE ... IF NOT EXISTS is not safe against itself.
	_, err := s.pool.Exec(ctx, `SELECT pg_advisory_xact_lock(7215309);`+schema)
	return err
}

func (s *Store) Close() { s.pool.Close() }

var (
	_ app.OrderStore = (*Store)(nil)
	_ app.StateStore = (*Store)(nil)
	_ ha.Lease       = (*Store)(nil)
)

// Save upserts one order. The shop's order id is unique in each mode, test and live, so even a
// second PSP process that lost track could not make a second order for it.
func (s *Store) Save(ctx context.Context, r app.OrderRecord) error {
	doc, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.write(ctx,
		`INSERT INTO gw_order (id, merchant_id, order_ref, created_at, updated_at, doc, test)
		 SELECT $2,$3,$4,$5::timestamptz,now(),$6::jsonb,$7::boolean FROM ok
		 ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc, updated_at = now()`,
		r.ID, r.MerchantID, r.OrderID, r.CreatedAt, doc, r.Test)
}

// ErrNotLeader is returned for a write by a copy that another has taken over from. Nothing was written.
var ErrNotLeader = errors.New("pgorders: another copy of the PSP leads now")

// write runs one INSERT or DELETE that selects FROM ok. Without high availability ok is always one
// row. With it, ok is empty as soon as another copy has taken over, so nothing is written. The check
// and the write are one statement, and the share lock makes a takeover wait for writes already under
// way: there is no moment in which an old leader's write can land after the new one has read.
func (s *Store) write(ctx context.Context, sql string, args ...any) error {
	epoch := s.epoch.Load()
	ok := `WITH ok AS (SELECT 1 WHERE $1::bigint = 0) `
	if epoch != 0 {
		ok = `WITH ok AS (SELECT 1 FROM psp_epoch WHERE id = 1 AND epoch = $1::bigint FOR SHARE) `
	}
	tag, err := s.pool.Exec(ctx, ok+sql, append([]any{epoch}, args...)...)
	if err == nil && epoch != 0 && tag.RowsAffected() == 0 {
		return ErrNotLeader
	}
	return err
}

// Load returns every stored order, oldest first.
func (s *Store) Load(ctx context.Context) ([]app.OrderRecord, error) {
	rows, err := s.pool.Query(ctx, `SELECT doc FROM gw_order ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []app.OrderRecord
	for rows.Next() {
		var doc []byte
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var r app.OrderRecord
		if err := json.Unmarshal(doc, &r); err != nil {
			return nil, fmt.Errorf("pgorders: a stored order cannot be read: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) Delete(ctx context.Context, id string) error {
	err := s.write(ctx, `DELETE FROM gw_order USING ok WHERE id = $2`, id)
	if errors.Is(err, ErrNotLeader) { // or there was no such order, which is what was asked for
		return s.leads(ctx)
	}
	return err
}

func (s *Store) leads(ctx context.Context) error {
	var n int64
	if err := s.pool.QueryRow(ctx, `SELECT epoch FROM psp_epoch WHERE id = 1`).Scan(&n); err != nil {
		return err
	}
	if n != s.epoch.Load() {
		return ErrNotLeader
	}
	return nil
}

// SaveDoc upserts a small record (an issued API key, a key retirement, a payment link).
func (s *Store) SaveDoc(ctx context.Context, kind, id string, doc []byte) error {
	return s.SaveDocUntil(ctx, kind, id, doc, time.Time{})
}

// purgeEvery is how many saves pass between removals of expired records.
const purgeEvery = 500

// SaveDocUntil is SaveDoc for a record that may be deleted after until.
func (s *Store) SaveDocUntil(ctx context.Context, kind, id string, doc []byte, until time.Time) error {
	var exp *time.Time
	if !until.IsZero() {
		exp = &until
	}
	if err := s.write(ctx,
		`INSERT INTO gw_doc (kind, id, doc, updated_at, expires_at) SELECT $2,$3,$4::jsonb,clock_timestamp(),$5::timestamptz FROM ok
		 ON CONFLICT (kind, id) DO UPDATE SET doc = EXCLUDED.doc, updated_at = EXCLUDED.updated_at, expires_at = EXCLUDED.expires_at`,
		kind, id, doc, exp); err != nil {
		return err
	}
	if exp != nil && s.saves.Add(1)%purgeEvery == 0 {
		// Housekeeping on the way: a failure changes nothing, and expired records are never read.
		_, _ = s.pool.Exec(ctx, `DELETE FROM gw_doc WHERE ctid IN (SELECT ctid FROM gw_doc WHERE expires_at < now() LIMIT 5000)`)
	}
	return nil
}

const live = ` AND (expires_at IS NULL OR expires_at > now())`

// LoadDocs returns every record of one kind, by id.
func (s *Store) LoadDocs(ctx context.Context, kind string) (map[string][]byte, error) {
	return s.docs(ctx, `SELECT id, doc FROM gw_doc WHERE kind = $1`+live, kind)
}

// NewestDocs returns the n records of a kind saved last.
func (s *Store) NewestDocs(ctx context.Context, kind string, n int) (map[string][]byte, error) {
	return s.docs(ctx, `SELECT id, doc FROM gw_doc WHERE kind = $1`+live+` ORDER BY updated_at DESC LIMIT $2`, kind, n)
}

func (s *Store) docs(ctx context.Context, sql string, args ...any) (map[string][]byte, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var id string
		var doc []byte
		if err := rows.Scan(&id, &doc); err != nil {
			return nil, err
		}
		out[id] = doc
	}
	return out, rows.Err()
}

// GetDoc returns one record, or nil.
func (s *Store) GetDoc(ctx context.Context, kind, id string) ([]byte, error) {
	var doc []byte
	err := s.pool.QueryRow(ctx, `SELECT doc FROM gw_doc WHERE kind = $1 AND id = $2`+live, kind, id).Scan(&doc)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return doc, err
}

// Ping reports whether the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// ---- the lease (ha.Lease) ----

// Acquire takes the lease if it is free or has run out. When it does, everything this store writes
// from then on is refused once another copy takes over. The database's clock is the only one used.
func (s *Store) Acquire(ctx context.Context, holder, address string, ttl time.Duration) (won bool, leader string, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	var free bool
	if err := tx.QueryRow(ctx, `SELECT address, expires_at < clock_timestamp() FROM psp_lease WHERE id = 1`).Scan(&leader, &free); err != nil {
		return false, "", err
	}
	if !free { // the usual case, read without a lock
		return false, leader, nil
	}
	if err := tx.QueryRow(ctx, `SELECT address, expires_at < clock_timestamp() FROM psp_lease WHERE id = 1 FOR UPDATE`).Scan(&leader, &free); err != nil {
		return false, "", err
	}
	if !free {
		return false, leader, nil
	}
	var epoch int64
	if err := tx.QueryRow(ctx, `UPDATE psp_epoch SET epoch = epoch + 1 WHERE id = 1 RETURNING epoch`).Scan(&epoch); err != nil {
		return false, "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE psp_lease SET holder = $1, address = $2, expires_at = clock_timestamp() + $3 WHERE id = 1`, holder, address, ttl); err != nil {
		return false, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, "", err
	}
	s.epoch.Store(epoch)
	return true, address, nil
}

// Renew extends the lease. False means another copy has it.
func (s *Store) Renew(ctx context.Context, holder string, ttl time.Duration) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE psp_lease SET expires_at = clock_timestamp() + $2 WHERE id = 1 AND holder = $1`, holder, ttl)
	return err == nil && tag.RowsAffected() == 1, err
}

// Release gives the lease up, so another copy need not wait for it to run out.
func (s *Store) Release(ctx context.Context, holder string) error {
	_, err := s.pool.Exec(ctx, `UPDATE psp_lease SET holder = '', address = '', expires_at = '-infinity' WHERE id = 1 AND holder = $1`, holder)
	return err
}
