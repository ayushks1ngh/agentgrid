package pgstore_test

import (
	"context"
	"crypto/rand"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/metrics"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/pgstore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type queryCount struct{ n atomic.Int64 }

func (q *queryCount) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	q.n.Add(1)
	return ctx
}
func (*queryCount) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The switch and its database may be far apart, so what a payment costs is how
// often it asks. A successful payment is one insert and five changes of state.
func TestASuccessfulPaymentAsksTheDatabaseSixTimes(t *testing.T) {
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	asked := &queryCount{}
	cfg.ConnConfig.Tracer = asked
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := pgstore.New(pool)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE outbox, txn RESTART IDENTITY CASCADE`); err != nil {
		t.Fatal(err)
	}
	id, _ := txnid.New(1, time.Now(), rand.Reader)
	tx := &orchestrator.Txn{ID: id, PayMsgID: "m", State: txnstate.Initiated, Amount: &openupiv1.Amount{MinorUnits: 1, Currency: "INR"}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	asked.n.Store(0)
	if _, _, err := s.Create(ctx, tx); err != nil {
		t.Fatal(err)
	}
	from := tx.State
	for _, ev := range []txnstate.Event{txnstate.EvValidate, txnstate.EvDebitHeld, txnstate.EvCreditSent, txnstate.EvCreditConfirmed, txnstate.EvCaptureDone} {
		to, err := txnstate.Next(from, ev)
		if err != nil {
			t.Fatal(err)
		}
		tx.State = to
		if err := s.Save(ctx, tx, orchestrator.Event{TxnID: id, From: from, To: to, On: ev, At: time.Now(), Amount: tx.Amount}); err != nil {
			t.Fatal(err)
		}
		from = to
	}
	if from != txnstate.Success || asked.n.Load() != 6 {
		t.Fatalf("%d statements to reach %s, want 6", asked.n.Load(), from)
	}

	reg := metrics.New()
	s.Metrics(reg)
	var out strings.Builder
	reg.Write(ctx, &out)
	for _, want := range []string{"\nswitch_outbox_waiting 5\n", "\nswitch_outbox_oldest_seconds ", "\n# TYPE switch_payments_unfinished gauge\n", "\nswitch_db_connections_max "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, out.String())
		}
	}
}
