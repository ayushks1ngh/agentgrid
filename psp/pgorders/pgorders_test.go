package pgorders

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

// Needs a database: OPENUPI_TEST_PG=postgres://user:pass@host:5432/db go test ./pgorders
func store(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv("OPENUPI_TEST_PG")
	if url == "" {
		t.Skip("OPENUPI_TEST_PG is not set")
	}
	s, err := Connect(context.Background(), url, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.pool.Exec(context.Background(), `DELETE FROM gw_order WHERE merchant_id LIKE 'test-%'`)
		s.pool.Exec(context.Background(), `DELETE FROM gw_doc WHERE kind LIKE 'test-%'`)
		s.Close()
	})
	return s
}

func TestSaveLoadDeleteKeepEverythingARestartNeeds(t *testing.T) {
	s := store(t)
	ctx := context.Background()
	at := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	rec := app.OrderRecord{ID: "order_pgtest1", MerchantID: "test-m", Merchant: "Shop", OrderID: "R1", Amount: 49900, Status: "PAID", Metadata: map[string]string{"cart": "c_1", "user": "u 9"},
		CreatedAt: at, ExpiresAt: at.Add(5 * time.Minute), EverPaid: true, Phone: "+919876543210", LastHook: "PAID",
		Attempts: []app.Attempt{{TxnID: "txn-1", State: "SUCCESS", At: at}},
		OTP:      app.OTPRecord{Hash: []byte{1, 2, 3}, SentAt: at, Expires: at.Add(5 * time.Minute), Sends: 2, Tries: 4, Verified: true},
		Refunds:  []app.Refund{{Attempt: app.Attempt{TxnID: "txn-r1", State: "SUCCESS", At: at}, ID: "R1", Amount: 400, Reason: "damaged", Payer: "alice@alpha", Hooked: "PROCESSED"}},
		Hooks: []app.HookRecord{
			{ID: "order_pgtest1:order.paid", Event: "order.paid", Body: []byte(`{"a":1}`), Made: at, Created: at, Next: at.Add(time.Minute), Tries: 3, LastErr: "HTTP 500", LastAt: at},
			{ID: "order_pgtest1:order.reversed", Event: "order.reversed", Body: []byte(`{"b":2}`), Made: at, Created: at}}}
	if err := s.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	rec.Status, rec.Hooks[0].Done = "REVERSED", true // saving again replaces
	if err := s.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	all, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got *app.OrderRecord
	for i := range all {
		if all[i].ID == rec.ID {
			got = &all[i]
		}
	}
	if got == nil {
		t.Fatal("the order was not loaded")
	}
	if got.Status != "REVERSED" || got.Amount != 49900 || len(got.Attempts) != 1 || got.Attempts[0].TxnID != "txn-1" ||
		got.OTP.Tries != 4 || got.OTP.Sends != 2 || len(got.OTP.Hash) != 3 || len(got.Hooks) != 2 || !got.Hooks[0].Done || string(got.Hooks[0].Body) != `{"a":1}` || got.Hooks[0].LastErr != "HTTP 500" ||
		!got.CreatedAt.Equal(at) || got.Hooks[0].Tries != 3 || got.Hooks[1].Event != "order.reversed" ||
		len(got.Refunds) != 1 || got.Refunds[0].TxnID != "txn-r1" || got.Refunds[0].Amount != 400 || got.Refunds[0].Payer != "alice@alpha" || got.Refunds[0].Hooked != "PROCESSED" {
		t.Fatalf("the stored order lost something: %+v", got)
	}

	if got.Metadata["cart"] != "c_1" || got.Metadata["user"] != "u 9" || len(got.Metadata) != 2 {
		t.Fatalf("metadata is kept in the order's JSON document and must come back: %+v", got.Metadata)
	}
	rec.Status = "CANCELLED" // the new final status is just text in the document
	if err := s.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	all, _ = s.Load(ctx)
	seen := false
	for _, r := range all {
		seen = seen || r.ID == rec.ID && r.Status == "CANCELLED"
	}
	if !seen {
		t.Fatal("a CANCELLED order was not stored as such")
	}

	other := rec
	other.ID = "order_pgtest2" // the same shop reference under another id must be refused
	if err := s.Save(ctx, other); err == nil {
		t.Fatal("two orders for one (merchant, orderId) were stored")
	}
	if err := s.Delete(ctx, rec.ID); err != nil {
		t.Fatal(err)
	}
	all, _ = s.Load(ctx)
	for _, r := range all {
		if r.ID == rec.ID {
			t.Fatal("a deleted order was loaded")
		}
	}
}

func TestDocsAreKeptPerKindAndReplaced(t *testing.T) {
	s := store(t)
	ctx := context.Background()
	if err := s.SaveDoc(ctx, "test-key", "a", []byte(`{"v":1}`)); err != nil {
		t.Fatal(err)
	}
	s.SaveDoc(ctx, "test-key", "b", []byte(`{"v":2}`))
	s.SaveDoc(ctx, "test-link", "a", []byte(`{"v":3}`))
	s.SaveDoc(ctx, "test-key", "a", []byte(`{"v":9}`)) // replaces
	got, err := s.LoadDocs(ctx, "test-key")
	if err != nil || len(got) != 2 || string(got["a"]) != `{"v": 9}` && string(got["a"]) != `{"v":9}` {
		t.Fatalf("%v %v", got, err)
	}
	if other, _ := s.LoadDocs(ctx, "test-link"); len(other) != 1 {
		t.Fatalf("kinds must not mix: %v", other)
	}
}

// A shop may use one order id in test mode and again live; twice in one mode it may not.
func TestTheSameOrderIDInTestAndLive(t *testing.T) {
	s, ctx := store(t), context.Background()
	rec := func(id string, test bool) app.OrderRecord {
		return app.OrderRecord{ID: id, MerchantID: "test-ref", OrderID: "INV-1", Test: test, CreatedAt: time.Now()}
	}
	if err := s.Save(ctx, rec("ref-test", true)); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, rec("ref-live", false)); err != nil {
		t.Fatalf("the live order was refused: %v", err)
	}
	if err := s.Save(ctx, rec("ref-live-2", false)); err == nil {
		t.Fatal("a second live order with the same id was stored")
	}
}

// A database made by the first version is moved over, and starting again changes nothing.
func TestAnOldTableIsMovedOver(t *testing.T) {
	s, ctx := store(t), context.Background()
	for _, q := range []string{
		`DROP TABLE gw_order`,
		`CREATE TABLE gw_order (id text PRIMARY KEY, merchant_id text NOT NULL, order_ref text NOT NULL, created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL DEFAULT now(), doc jsonb NOT NULL, UNIQUE (merchant_id, order_ref))`,
		`INSERT INTO gw_order VALUES ('old-test','test-old','A',now(),now(),'{"id":"old-test","merchantId":"test-old","orderId":"A","test":true}'), ('old-live','test-old','B',now(),now(),'{"id":"old-live","merchantId":"test-old","orderId":"B"}')`,
	} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.pool.Exec(ctx, `DROP TABLE psp_lease, psp_epoch`); err != nil { // nor had it these
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Save(ctx, app.OrderRecord{ID: "new-live", MerchantID: "test-old", OrderID: "A", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("the old test order still blocks a live one: %v", err)
	}
	if err := s.Save(ctx, app.OrderRecord{ID: "again", MerchantID: "test-old", OrderID: "B", CreatedAt: time.Now()}); err == nil {
		t.Fatal("the old live order no longer guards its id")
	}
}

func TestAStoreWritesNothingOnceAnotherCopyLeads(t *testing.T) {
	old, next := store(t), store(t)
	ctx := context.Background()
	reset := func() {
		old.pool.Exec(ctx, `UPDATE psp_lease SET holder = '', address = '', expires_at = '-infinity'`)
	}
	reset()
	t.Cleanup(reset)
	const ttl = time.Second
	if won, _, err := old.Acquire(ctx, "old", "10.0.0.1", ttl); !won || err != nil {
		t.Fatalf("a free lease: %v %v", won, err)
	}
	if won, leader, err := next.Acquire(ctx, "next", "10.0.0.2", ttl); won || leader != "10.0.0.1" || err != nil {
		t.Fatalf("a held lease: %v %q %v", won, leader, err)
	}
	if still, err := old.Renew(ctx, "old", ttl); !still || err != nil {
		t.Fatalf("renew: %v %v", still, err)
	}
	rec := app.OrderRecord{ID: "order_fence", MerchantID: "test-m", OrderID: "F1", Status: "CREATED", CreatedAt: time.Now()}
	if err := old.Save(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := old.Delete(ctx, "order_never_was"); err != nil {
		t.Fatalf("the leader deleting what is not there: %v", err)
	}
	time.Sleep(ttl + 100*time.Millisecond) // the old leader is silent
	if won, _, err := next.Acquire(ctx, "next", "10.0.0.2", ttl); !won || err != nil {
		t.Fatalf("a lease that ran out: %v %v", won, err)
	}
	rec.Status = "PAID"
	for what, err := range map[string]error{"save": old.Save(ctx, rec), "doc": old.SaveDoc(ctx, "test-f", "a", []byte(`{}`)),
		"doc until": old.SaveDocUntil(ctx, "test-f", "b", []byte(`{}`), time.Now().Add(time.Hour)), "delete": old.Delete(ctx, rec.ID)} {
		if !errors.Is(err, ErrNotLeader) {
			t.Errorf("%s by a replaced leader: %v", what, err)
		}
	}
	if still, err := old.Renew(ctx, "old", ttl); still || err != nil {
		t.Fatalf("a replaced leader renewed: %v %v", still, err)
	}
	if err := old.Release(ctx, "old"); err != nil { // must not free the new leader's lease
		t.Fatal(err)
	}
	if still, _ := next.Renew(ctx, "next", ttl); !still {
		t.Fatal("the new leader lost its lease to the old one's goodbye")
	}
	all, err := next.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range all {
		if r.ID == rec.ID {
			found = true
			if r.Status != "CREATED" {
				t.Fatalf("a stale write landed: %s", r.Status)
			}
		}
	}
	if docs, _ := next.LoadDocs(ctx, "test-f"); !found || len(docs) != 0 {
		t.Fatalf("found %v, stale docs %v", found, docs)
	}
	if err := next.Save(ctx, rec); err != nil {
		t.Fatalf("the new leader cannot write: %v", err)
	}
}

// A takeover waits for writes already under way, so the new leader reads all of them.
func TestATakeoverSeesEveryWriteThatSucceeded(t *testing.T) {
	old, next := store(t), store(t)
	ctx := context.Background()
	reset := func() {
		old.pool.Exec(ctx, `UPDATE psp_lease SET holder = '', address = '', expires_at = '-infinity'`)
	}
	reset()
	t.Cleanup(reset)
	if won, _, err := old.Acquire(ctx, "old", "a", 300*time.Millisecond); !won || err != nil {
		t.Fatal(won, err)
	}
	var mu sync.Mutex
	saved := map[string]bool{}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				id := fmt.Sprintf("w%d-%d", w, i)
				if err := old.SaveDoc(ctx, "test-race", id, []byte(`{}`)); err != nil {
					if !errors.Is(err, ErrNotLeader) {
						t.Error(err)
					}
					return
				}
				mu.Lock()
				saved[id] = true
				mu.Unlock()
			}
		}()
	}
	for {
		won, _, err := next.Acquire(ctx, "next", "b", 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if won {
			break
		}
	}
	docs, err := next.LoadDocs(ctx, "test-race")
	if err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	for id := range saved {
		if docs[id] == nil {
			t.Fatalf("%s was saved, but the new leader did not see it (%d of %d)", id, len(docs), len(saved))
		}
	}
	if len(docs) != len(saved) || len(docs) == 0 {
		t.Fatalf("%d read, %d saved", len(docs), len(saved))
	}
}

func TestRecordsExpireAndTheNewestAreFound(t *testing.T) {
	s := store(t)
	ctx := context.Background()
	for i, id := range []string{"a", "b", "c"} {
		if err := s.SaveDoc(ctx, "test-new", id, []byte(fmt.Sprintf(`{"n":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	s.SaveDoc(ctx, "test-new", "a", []byte(`{"n":9}`)) // the newest now
	if got, err := s.NewestDocs(ctx, "test-new", 2); err != nil || len(got) != 2 || got["a"] == nil || got["c"] == nil {
		t.Fatalf("%v %v", got, err)
	}
	if err := s.SaveDocUntil(ctx, "test-new", "old", []byte(`{}`), time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d, err := s.GetDoc(ctx, "test-new", "old"); d != nil || err != nil {
		t.Fatalf("an expired record: %s %v", d, err)
	}
	if d, err := s.GetDoc(ctx, "test-new", "a"); err != nil || !strings.Contains(string(d), "9") {
		t.Fatalf("%s %v", d, err)
	}
}
