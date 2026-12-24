package pgstore_test

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/collect"
	collectstoretest "github.com/ayushks1ngh/npci/switch/collect/storetest"
	"github.com/ayushks1ngh/npci/switch/mandate"
	mandatestoretest "github.com/ayushks1ngh/npci/switch/mandate/storetest"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/pgstore"
	"github.com/ayushks1ngh/npci/switch/storetest"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Needs a database: OPENUPI_TEST_PG=postgres://user:pass@host:5432/db go test ./pgstore
// `make test-pg` starts one in Docker.
func dsn(t *testing.T) string {
	t.Helper()
	d := os.Getenv("OPENUPI_TEST_PG")
	if d == "" {
		t.Skip("OPENUPI_TEST_PG is not set")
	}
	return d
}

func TestContract(t *testing.T) {
	url := dsn(t)
	ctx := context.Background()
	storetest.Run(t, func(t *testing.T) storetest.Store {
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
	})
}

func TestMigrateIsRepeatable(t *testing.T) {
	url := dsn(t)
	ctx := context.Background()
	s, err := pgstore.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

func TestCollectStoreMeetsTheContract(t *testing.T) {
	url := dsn(t)
	ctx := context.Background()
	collectstoretest.Run(t, func(t *testing.T) collect.Store {
		pool, err := pgxpool.New(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		s := pgstore.New(pool)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `TRUNCATE collect`); err != nil {
			t.Fatal(err)
		}
		return s.Collects()
	})
}

func TestMandateStoreMeetsTheContract(t *testing.T) {
	url := dsn(t)
	ctx := context.Background()
	mandatestoretest.Run(t, func(t *testing.T) mandate.Store {
		pool, err := pgxpool.New(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		s := pgstore.New(pool)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `TRUNCATE mandate`); err != nil {
			t.Fatal(err)
		}
		return s.Mandates()
	})
}

// A database that is not there yet is waited for, within a bound; a database
// that never comes is an error, not a hang.
func TestConnectGivesUpAfterItsTimeout(t *testing.T) {
	old := pgstore.ConnectTimeout
	pgstore.ConnectTimeout = 1500 * time.Millisecond
	defer func() { pgstore.ConnectTimeout = old }()
	start := time.Now()
	_, err := pgstore.Connect(context.Background(), "postgres://postgres:x@127.0.0.1:1/none?connect_timeout=1")
	took := time.Since(start)
	if err == nil {
		t.Fatal("connected to nothing")
	}
	if took < 1400*time.Millisecond || took > 6*time.Second {
		t.Fatalf("took %s; want a retry period near the 1.5s timeout", took)
	}
}

func TestConnectStopsWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := pgstore.Connect(ctx, "postgres://postgres:x@127.0.0.1:1/none?connect_timeout=1")
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

// ReplaySamples reads the history the switch keeps and changes nothing.
func TestReplaySamplesListsAttemptsInAWindowOldestFirst(t *testing.T) {
	url := dsn(t)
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
	if _, err := pool.Exec(ctx, `TRUNCATE txn CASCADE`); err != nil {
		t.Skip("cannot reset the txn table here: " + err.Error())
	}
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	for i, c := range []struct {
		payer string
		amt   int64
		at    time.Duration
	}{{"a@alpha", 100, 0}, {"b@alpha", 200, time.Minute}, {"c@alpha", 300, 2 * time.Minute}, {"d@alpha", 400, 90 * time.Minute}} {
		id, err := txnid.New(txnid.Cell(1), base.Add(c.at), bytes.NewReader(bytes.Repeat([]byte{byte(i + 1)}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Create(ctx, &orchestrator.Txn{ID: id, PayMsgID: "m", State: txnstate.Success, PayerVPA: c.payer, PayeeVPA: "z@beta",
			Amount: &openupiv1.Amount{MinorUnits: c.amt, Currency: "INR"}, CreatedAt: base.Add(c.at), UpdatedAt: base.Add(c.at)}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ReplaySamples(ctx, base.Add(-time.Minute), base.Add(10*time.Minute), 10)
	if err != nil || len(got) != 3 {
		t.Fatalf("%d %v", len(got), err)
	}
	if got[0].PayerVPA != "a@alpha" || got[2].PayerVPA != "c@alpha" || got[1].Amount != 200 || got[0].State != "SUCCESS" || got[0].TxnID == "" {
		t.Fatalf("%+v", got)
	}
	if two, _ := s.ReplaySamples(ctx, base.Add(-time.Minute), base.Add(10*time.Minute), 2); len(two) != 2 {
		t.Fatalf("limit: %d", len(two))
	}
	if none, _ := s.ReplaySamples(ctx, base.Add(3*time.Hour), base.Add(4*time.Hour), 10); len(none) != 0 {
		t.Fatalf("outside the window: %d", len(none))
	}
}
