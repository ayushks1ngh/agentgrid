// Package pgstore holds the PostgreSQL implementations of the back office
// stores: settlement cycles, reconciliation exceptions and disputes. They
// replace the in-memory stores so that this state survives a restart.
package pgstore

import (
	"context"
	"embed"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// DB owns the pool and hands out the three stores.
type DB struct{ pool *pgxpool.Pool }

// New wraps a pool. Call Migrate once before use.
func New(pool *pgxpool.Pool) *DB { return &DB{pool: pool} }

// ConnectTimeout is how long Connect keeps trying before it gives up. On
// Kubernetes a service often starts before its database accepts connections;
// failing at once would crash-loop it until the database is ready.
var ConnectTimeout = 60 * time.Second

// Connect opens a pool and migrates the schema, retrying with a short backoff
// until ConnectTimeout has passed or ctx ends.
func Connect(ctx context.Context, url string) (*DB, error) {
	deadline := time.Now().Add(ConnectTimeout)
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 3*time.Second) {
		db, err := connectOnce(ctx, url)
		if err == nil {
			return db, nil
		}
		remaining := time.Until(deadline)
		if ctx.Err() != nil || remaining <= 0 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(min(delay, remaining)): // one last try lands on the deadline
		}
	}
}

func connectOnce(ctx context.Context, url string) (*DB, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	db := New(pool)
	if err := db.Migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return db, nil
}

func (db *DB) Close() { db.pool.Close() }

// Migrate applies unapplied migrations in file order. It keeps its own
// bookkeeping table so it can share a database with the switch.
func (db *DB) Migrate(ctx context.Context) error {
	conn, err := db.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	const lockID = 7_240_002
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, lockID)

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS backoffice_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	files, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM backoffice_migrations WHERE name = $1)`, name).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		text, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(text)); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("pgstore: migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO backoffice_migrations (name) VALUES ($1)`, name); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}
