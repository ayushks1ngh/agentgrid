package e2e

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/ledger"
	"github.com/ayushks1ngh/npci/core/audit"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/ayushks1ngh/npci/switch/connectx"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/pgstore"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
)

// A cell run as two switch replicas on ONE database: payments, the audit chain
// and the outbox are shared. Needs Postgres: `make test-pg`.

type eventCounter struct {
	mu   sync.Mutex
	seen map[string]int
}

func (c *eventCounter) Publish(_ context.Context, m eventbus.Message) error {
	var ev openupiv1.TxnEvent
	if err := proto.Unmarshal(m.Value, &ev); err != nil {
		return err
	}
	c.mu.Lock()
	c.seen[fmt.Sprintf("%s/%d", ev.TxnId, ev.Seq)]++
	c.mu.Unlock()
	return nil
}

type replica struct {
	store  *pgstore.Store
	audit  *pgstore.AuditStore
	srv    *httptest.Server
	client openupiv1connect.SwitchServiceClient
	stop   context.CancelFunc
	paid   atomic.Int32
}

func (r *replica) shutDown() {
	r.stop()
	r.srv.Close()
	r.audit.Close()
}

func TestTwoReplicasOfOneCellShareStateAndTakeConcurrentPayments(t *testing.T) {
	url := os.Getenv("OPENUPI_TEST_PG")
	if url == "" {
		t.Skip("OPENUPI_TEST_PG is not set")
	}
	ctx := context.Background()

	// A clean database.
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	boot := pgstore.New(pool)
	if err := boot.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE outbox, txn RESTART IDENTITY CASCADE; TRUNCATE audit_record, risk_attempt;
		UPDATE audit_head SET seq = 0, hash = '`+audit.Genesis+`' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}

	// Banks and the directory are shared participants, as in a real cell.
	la, lb := ledger.New("A"), ledger.New("B")
	la.Open("acct-alice", "Alice", 1_000_000)
	lb.Open("acct-bob", "Bob", 0)
	banks := directory.NewBanks()
	banks.Register("bank-a", bank.New("bank-a", la, bank.StaticPIN(pin), bank.Profile{}))
	banks.Register("bank-b", bank.New("bank-b", lb, bank.StaticPIN(pin), bank.Profile{}))
	vpas := directory.NewVPAs()
	vpas.Register("alice@alpha", orchestrator.Account{BankID: "bank-a", AccountRef: "acct-alice", Name: "Alice"})
	vpas.Register("bob@beta", orchestrator.Account{BankID: "bank-b", AccountRef: "acct-bob", Name: "Bob"})
	rules, _ := risk.Parse([]byte(`{"version":1,"rules":[]}`))
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	events := &eventCounter{seen: map[string]int{}}

	start := func() *replica {
		p, err := pgxpool.New(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		st := pgstore.New(p)
		as := st.Audit()
		led := audit.New(as, nil)
		engine := risk.NewEngine(rules, nil).WithCounter(st.RiskCounter(), time.Second, risk.DeclineOnCounterError)
		o := orchestrator.New(orchestrator.Config{ParticipantID: "switch-1", Cell: cell, LegTimeout: time.Second},
			vpas, banks, directory.RuleRisk{Engine: engine}, st, nil)
		mux := http.NewServeMux()
		mux.Handle(openupiv1connect.NewSwitchServiceHandler(connectx.SwitchHandler(o, quiet), connect.WithInterceptors(connectx.AuditServer(led))))
		srv := httptest.NewServer(mux)
		rctx, cancel := context.WithCancel(ctx)
		go (&orchestrator.Relay{Outbox: st, Bus: events, Lock: st.RelayLock}).Run(rctx, 10*time.Millisecond)
		return &replica{store: st, audit: as, srv: srv, stop: cancel,
			client: openupiv1connect.NewSwitchServiceClient(http.DefaultClient, srv.URL)}
	}
	reps := []*replica{start(), start()}
	defer func() {
		for _, r := range reps {
			r.shutDown()
		}
	}()

	w := &world{t: t}
	payOn := func(rs []*replica, n int) {
		var wg sync.WaitGroup
		sem := make(chan struct{}, 16)
		for i := 0; i < n; i++ {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-sem }()
				r := rs[i%len(rs)]
				resp, err := r.client.Pay(ctx, connect.NewRequest(payReq(w.newTxn(), "m1", "alice@alpha", "bob@beta", 100, pin)))
				if err != nil || resp.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
					t.Errorf("payment %d on replica %d: %v %v", i, i%len(rs), resp, err)
					return
				}
				r.paid.Add(1)
			}(i)
		}
		wg.Wait()
	}

	// Phase 1: both replicas take payments at once.
	payOn(reps, 200)
	if reps[0].paid.Load() == 0 || reps[1].paid.Load() == 0 {
		t.Fatalf("one replica took no payments: %d and %d", reps[0].paid.Load(), reps[1].paid.Load())
	}
	// Phase 2: one replica goes away; the other carries on.
	reps[0].shutDown()
	payOn(reps[1:], 200)

	// Money: every one of the 400 payments moved exactly 100.
	a, held, _ := la.Balance("acct-alice")
	b, _, _ := lb.Balance("acct-bob")
	if a != 1_000_000-400*100 || held != 0 || b != 400*100 {
		t.Fatalf("alice %d (held %d), bob %d", a, held, b)
	}

	// Audit: one chain, no forks or gaps, holding both replicas' work and the
	// survivor's after the other left. Each payment is a request and a response.
	led := audit.New(reps[1].audit, nil)
	if err := led.VerifyAll(ctx); err != nil {
		t.Fatalf("the chain across replicas is broken: %v", err)
	}
	recs, err := reps[1].audit.Range(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2*400 {
		t.Fatalf("%d audit records for 400 payments, want %d", len(recs), 2*400)
	}

	// Outbox: wait for the relays to drain it, then every event must have been
	// published exactly once even though two relays were running.
	var total int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		events.mu.Lock()
		n := len(events.seen)
		events.mu.Unlock()
		if n >= total || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	events.mu.Lock()
	defer events.mu.Unlock()
	if len(events.seen) != total {
		t.Fatalf("%d distinct events published, outbox holds %d", len(events.seen), total)
	}
	for k, n := range events.seen {
		if n != 1 {
			t.Fatalf("event %s was published %d times; the relay lock should make it once", k, n)
		}
	}
	var unrelayed int
	pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE relayed_at IS NULL`).Scan(&unrelayed)
	t.Logf("400 payments over two replicas: %d audit records, %d events published once each", len(recs), total)
}
