// Package pgorders keeps the merchant gateway's orders in PostgreSQL (ADR-032), so
// an order, its phone code's limits and the webhook still owed survive a restart.
// It implements app.OrderStore. The table is created on first use; the PSP has no
// other tables and no migration history to keep.
package pgorders

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ayushks1ngh/npci/core/metrics"
	"github.com/ayushks1ngh/npci/psp/app"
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
type Store struct{ pool *pgxpool.Pool }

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
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("pgorders: creating the table: %w", err)
	}
	return &Store{pool}, nil
}

// New wraps an open pool whose table already exists (Migrate creates it).
func New(pool *pgxpool.Pool) *Store { return &Store{pool} }

// Metrics reports the connection pool to r.
func (s *Store) Metrics(r *metrics.Registry) {
	r.Gauge("psp_db_connections_used", "Database connections in use.", func() float64 { return float64(s.pool.Stat().AcquiredConns()) })
	r.Gauge("psp_db_connections_max", "Database connections allowed.", func() float64 { return float64(s.pool.Stat().MaxConns()) })
	r.Gauge("psp_db_waits", "Times a query had to wait for a connection, since the start.", func() float64 { return float64(s.pool.Stat().EmptyAcquireCount()) })
}

// Migrate creates the table if it is not there.
func (s *Store) Migrate(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, schema)
	return err
}

func (s *Store) Close() { s.pool.Close() }

var (
	_ app.OrderStore = (*Store)(nil)
	_ app.DocStore   = (*Store)(nil)
)

// Save upserts one order. The shop's order id is unique in each mode, test and live, so even a
// second PSP process that lost track could not make a second order for it.
func (s *Store) Save(ctx context.Context, r app.OrderRecord) error {
	doc, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO gw_order (id, merchant_id, order_ref, created_at, updated_at, doc, test) VALUES ($1,$2,$3,$4,now(),$5,$6)
		 ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc, updated_at = now()`,
		r.ID, r.MerchantID, r.OrderID, r.CreatedAt, doc, r.Test)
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
	_, err := s.pool.Exec(ctx, `DELETE FROM gw_order WHERE id = $1`, id)
	return err
}

// SaveDoc upserts a small record (an issued API key, a key retirement, a payment link).
func (s *Store) SaveDoc(ctx context.Context, kind, id string, doc []byte) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO gw_doc (kind, id, doc, updated_at) VALUES ($1,$2,$3,now())
		 ON CONFLICT (kind, id) DO UPDATE SET doc = EXCLUDED.doc, updated_at = now()`, kind, id, doc)
	return err
}

// LoadDocs returns every record of one kind, by id.
func (s *Store) LoadDocs(ctx context.Context, kind string) (map[string][]byte, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, doc FROM gw_doc WHERE kind = $1`, kind)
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
