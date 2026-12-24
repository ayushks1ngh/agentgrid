package pgstore_test

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/core/audit"
	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/ayushks1ngh/npci/switch/pgstore"
	"github.com/jackc/pgx/v5/pgxpool"
)

// replicas opens n independent stores on the same database: each has its own
// pool, as separate processes would.
func replicas(t *testing.T, n int) []*pgstore.Store {
	t.Helper()
	url := dsn(t)
	ctx := context.Background()
	var out []*pgstore.Store
	for i := 0; i < n; i++ {
		pool, err := pgxpool.New(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		s := pgstore.New(pool)
		if i == 0 {
			if err := s.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			// audit_record's trigger blocks UPDATE and DELETE but not TRUNCATE.
			if _, err := pool.Exec(ctx, `TRUNCATE audit_record, risk_attempt;
				UPDATE audit_head SET seq = 0, hash = '`+audit.Genesis+`' WHERE id = 1`); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, s)
	}
	return out
}

func rec(i int) audit.Record {
	return audit.Record{Direction: audit.In, Peer: "psp", Procedure: "/x/Pay", TxnID: "t" + strconv.Itoa(i), MsgID: "m", Kind: "request", Digest: "d"}
}

func TestTwoReplicasAppendToOneChainThatNeverForks(t *testing.T) {
	rs := replicas(t, 2)
	stores := []*pgstore.AuditStore{rs[0].Audit(), rs[1].Audit()}
	defer stores[0].Close()
	defer stores[1].Close()
	ledgers := []*audit.Ledger{audit.New(stores[0], nil), audit.New(stores[1], nil)}

	const perReplica, workers = 200, 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[uint64]bool{}
	for li := range ledgers {
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(li, w int) {
				defer wg.Done()
				for i := 0; i < perReplica/workers; i++ {
					r, err := ledgers[li].Append(context.Background(), rec(li*10000+w*100+i))
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					if seen[r.Seq] {
						t.Errorf("seq %d handed out twice", r.Seq)
					}
					seen[r.Seq] = true
					mu.Unlock()
				}
			}(li, w)
		}
	}
	wg.Wait()

	all, err := stores[0].Range(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2*perReplica {
		t.Fatalf("%d records, want %d", len(all), 2*perReplica)
	}
	if all[0].PrevHash != audit.Genesis || all[0].Seq != 1 {
		t.Fatalf("the chain does not start at genesis: %+v", all[0])
	}
	if bad, err := audit.Verify(all, audit.Genesis); err != nil {
		t.Fatalf("chain broken at %d: %v", bad, err)
	}
	// Either replica's ledger verifies the whole chain, including the other's records.
	for i, l := range ledgers {
		if err := l.VerifyAll(context.Background()); err != nil {
			t.Fatalf("replica %d: %v", i, err)
		}
	}
	last, ok, _ := stores[1].Last(context.Background())
	if !ok || last.Seq != uint64(2*perReplica) {
		t.Fatalf("last: %+v %v", last, ok)
	}
}

func TestTheChainContinuesAfterARestart(t *testing.T) {
	rs := replicas(t, 1)
	a := rs[0].Audit()
	l := audit.New(a, nil)
	for i := 0; i < 5; i++ {
		if _, err := l.Append(context.Background(), rec(i)); err != nil {
			t.Fatal(err)
		}
	}
	a.Close()
	b := rs[0].Audit() // a new process
	defer b.Close()
	l2 := audit.New(b, nil)
	r, err := l2.Append(context.Background(), rec(99))
	if err != nil || r.Seq != 6 {
		t.Fatalf("%+v %v", r, err)
	}
	if err := l2.VerifyAll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestTheDatabaseRefusesToChangeOrRemoveAnAuditRecord(t *testing.T) {
	rs := replicas(t, 1)
	a := rs[0].Audit()
	defer a.Close()
	audit.New(a, nil).Append(context.Background(), rec(1))
	url := dsn(t)
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(context.Background(), `UPDATE audit_record SET peer = 'x'`); err == nil {
		t.Fatal("an audit record was updated")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM audit_record`); err == nil {
		t.Fatal("an audit record was deleted")
	}
}

func TestAnAppendFailsWhenTheDatabaseCannotBeWrittenAndNothingIsAcknowledged(t *testing.T) {
	url := dsn(t)
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	s := pgstore.New(pool)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	a := s.Audit()
	l := audit.New(a, nil)
	if _, err := l.Append(context.Background(), rec(1)); err != nil {
		t.Fatal(err)
	}
	pool.Close() // the database is now unreachable
	if _, err := l.Append(context.Background(), rec(2)); err == nil {
		t.Fatal("an append was acknowledged with no database")
	}
	a.Close()
	if _, err := l.Append(context.Background(), rec(3)); err == nil {
		t.Fatal("an append was acknowledged after Close")
	}
}

func TestVelocityIsCountedAcrossReplicasAndAStrictLimitHolds(t *testing.T) {
	rs := replicas(t, 2)
	rules, err := risk.Parse([]byte(`{"version":1,"rules":[{"id":"burst","match":{"velocity":{"window":"1m","count":5}},"decline":"RISK_DECLINED"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	engines := []*risk.Engine{
		risk.NewEngine(rules, nil).WithCounter(rs[0].RiskCounter(), time.Second, risk.DeclineOnCounterError),
		risk.NewEngine(rules, nil).WithCounter(rs[1].RiskCounter(), time.Second, risk.DeclineOnCounterError),
	}
	// Many rounds of 40 simultaneous attempts by one payer, spread over both
	// replicas and released at the same instant. With the limit at 5 earlier
	// attempts, exactly 5 may get through each round. A counter that only reads
	// then writes lets several slip past each other; one round is rarely enough
	// to see that, so there are many.
	at := time.Now().UTC()
	for round := 0; round < 15; round++ {
		payer := "alice" + strconv.Itoa(round) + "@alpha"
		var allowed atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 40; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				d := engines[i%2].Decide(context.Background(), at.Add(time.Duration(i)*time.Millisecond), payer, "bob@beta", 100)
				if d.Outcome == risk.Allow {
					allowed.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if allowed.Load() != 5 {
			t.Fatalf("round %d: %d attempts allowed across two replicas, want exactly 5", round, allowed.Load())
		}
	}
	// Another payer is unaffected, and the window expires.
	if d := engines[0].Decide(context.Background(), at, "carol@alpha", "bob@beta", 100); d.Outcome != risk.Allow {
		t.Fatalf("another payer: %+v", d)
	}
	if d := engines[1].Decide(context.Background(), at.Add(5*time.Minute), "alice0@alpha", "bob@beta", 100); d.Outcome != risk.Allow {
		t.Fatalf("after the window: %+v", d)
	}
}

func TestAnUnavailableCounterDeclinesByDefaultAndCanBeToldToAllow(t *testing.T) {
	url := dsn(t)
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	s := pgstore.New(pool)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	pool.Close() // the counter's database is unreachable
	rules, _ := risk.Parse([]byte(`{"version":1,"rules":[{"id":"burst","match":{"velocity":{"window":"1m","count":5}},"decline":"RISK_DECLINED"}]}`))
	closed := risk.NewEngine(rules, nil).WithCounter(s.RiskCounter(), 300*time.Millisecond, risk.DeclineOnCounterError)
	if d := closed.Decide(context.Background(), time.Now(), "a@x", "b@y", 100); d.Outcome != risk.Declined || d.RuleID != "counter-unavailable" {
		t.Fatalf("fail closed: %+v", d)
	}
	open := risk.NewEngine(rules, nil).WithCounter(s.RiskCounter(), 300*time.Millisecond, risk.AllowOnCounterError)
	if d := open.Decide(context.Background(), time.Now(), "a@x", "b@y", 100); d.Outcome != risk.Allow {
		t.Fatalf("fail open: %+v", d)
	}
	// The built-in checks never depend on the counter.
	if d := open.Decide(context.Background(), time.Now(), "a@x", "a@x", 100); d.Outcome != risk.Declined {
		t.Fatalf("self payment: %+v", d)
	}
}

func TestPruneRemovesOldAttemptsOnly(t *testing.T) {
	rs := replicas(t, 1)
	c := rs[0].RiskCounter()
	now := time.Now().UTC()
	c.Record(context.Background(), "old@x", now.Add(-3*time.Hour), time.Minute)
	c.Record(context.Background(), "new@x", now, time.Minute)
	n, err := c.Prune(context.Background(), now.Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	prior, _ := c.Record(context.Background(), "new@x", now.Add(time.Second), time.Minute)
	if len(prior) != 1 {
		t.Fatalf("a recent attempt was pruned: %v", prior)
	}
}

func TestOnlyOneReplicaHoldsTheRelayLockAtATime(t *testing.T) {
	rs := replicas(t, 2)
	ctx := context.Background()
	release, ok, err := rs[0].RelayLock(ctx)
	if err != nil || !ok {
		t.Fatalf("first: %v %v", ok, err)
	}
	if _, ok, err := rs[1].RelayLock(ctx); err != nil || ok {
		t.Fatalf("second got the lock while the first holds it: %v %v", ok, err)
	}
	release()
	release2, ok, err := rs[1].RelayLock(ctx)
	if err != nil || !ok {
		t.Fatalf("after release: %v %v", ok, err)
	}
	release2()
}
