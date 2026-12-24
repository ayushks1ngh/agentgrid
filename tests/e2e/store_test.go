package e2e

import (
	"context"
	"os"
	"testing"

	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/pgstore"
	"github.com/ayushks1ngh/npci/switch/storetest"
	"github.com/jackc/pgx/v5/pgxpool"
)

// testStore returns the store the chaos suite runs on: PostgreSQL when
// OPENUPI_TEST_PG is set (make test-pg-e2e), otherwise memory.
func testStore(t *testing.T) storetest.Store {
	t.Helper()
	url := os.Getenv("OPENUPI_TEST_PG")
	if url == "" {
		return memstore.New()
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := pgstore.New(pool)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE outbox, txn RESTART IDENTITY CASCADE`); err != nil {
		t.Fatal(err)
	}
	return s
}
