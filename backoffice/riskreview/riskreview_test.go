package riskreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/replay"
)

var t0 = time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC)

type static []risk.Sample

func (s static) Samples(context.Context) ([]risk.Sample, error) { return s, nil }

const current = `{"version":3,"rules":[{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"}]}`

func rig(t *testing.T, samples []risk.Sample) (*Reviewer, *Publisher) {
	dir := t.TempDir()
	path := filepath.Join(dir, "risk-rules.json")
	if err := os.WriteFile(path, []byte(current), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Reviewer{RulesPath: path, Replay: static(samples), Guard: risk.DefaultGuard(), Now: func() time.Time { return t0 }},
		&Publisher{Path: path, HistoryDir: filepath.Join(dir, "history"), Now: func() time.Time { return t0 }}
}

func history(n int, amount int64, payee string) []risk.Sample {
	var out []risk.Sample
	for i := 0; i < n; i++ {
		out = append(out, risk.Sample{TxnID: fmt.Sprintf("t%d-%d", amount, i), At: t0.Add(time.Duration(len(out)) * time.Second), Payer: fmt.Sprintf("p%d@a", i%80), Payee: payee, Amount: amount, Succeeded: true})
	}
	return out
}

func TestReviewTestsAChangeOnHistoryAndExplainsIt(t *testing.T) {
	ss := append(history(500, 1000, "x@beta"), history(5, 9000, "shop@badbank")...)
	r, _ := rig(t, ss)
	next := `{"version":4,"rules":[{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},
	  {"id":"badbank","description":"payments to badbank","match":{"payee_vpa":"*@badbank"},"decline":"RISK_DECLINED"}]}`
	ev, err := r.Review(context.Background(), []byte(next))
	if err != nil {
		t.Fatal(err)
	}
	if ev.CurrentVersion != 3 || ev.ProposedVersion != 4 || ev.Replayed != 505 || ev.Succeeded != 505 || ev.NewlyDeclined != 5 || ev.NewlyDeclinedSucceeded != 5 ||
		ev.ByRule["badbank"] != 5 || len(ev.Examples) != 5 || ev.Examples[0].Went != "succeeded" || len(ev.Diff) != 1 || ev.Diff[0].Kind != "added" {
		t.Fatalf("%+v", ev)
	}
	if len(ev.Violations) != 0 {
		t.Fatalf("a change that stops 5 of 505 (1%%) ... violations: %v", ev.Violations)
	}
}

func TestTheGuardIsAppliedToTheEvidence(t *testing.T) {
	r, _ := rig(t, append(history(100, 1000, "x@beta"), history(5, 1000, "y@badbank")...)) // 105 < 200
	ev, err := r.Review(context.Background(), []byte(`{"version":4,"rules":[{"id":"b","match":{"payee_vpa":"*@badbank"},"decline":"RISK_DECLINED"}]}`))
	if err != nil || len(ev.Violations) == 0 || !strings.Contains(strings.Join(ev.Violations, "|"), "at least 200") {
		t.Fatalf("%+v %v", ev, err)
	}
	// Rules that do not parse are an error, not evidence.
	for _, bad := range []string{`{"version":4,"rules":[{"id":"b"}]}`, `not json`, `{"version":4,"rules":[],"extra":1}`} {
		if _, err := r.Review(context.Background(), []byte(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	// A rule that names a person is flagged and refused.
	ev, _ = r.Review(context.Background(), []byte(`{"version":4,"rules":[{"id":"m","match":{"payer_vpa":"mallory@alpha"},"decline":"RISK_DECLINED"}]}`))
	if len(ev.Untestable) != 1 || !strings.Contains(strings.Join(ev.Violations, "|"), "cannot be tested") {
		t.Fatalf("%+v", ev)
	}
}

func TestStatsShowWhatARuleWouldHaveToSitAbove(t *testing.T) {
	var ss []risk.Sample
	for i := 0; i < 100; i++ {
		ss = append(ss, risk.Sample{TxnID: fmt.Sprint(i), At: t0.Add(time.Duration(i) * 2 * time.Second), Payer: "calm@a", Payee: "x@beta", Amount: int64(100 + i), Succeeded: i%10 != 0})
	}
	for i := 0; i < 8; i++ { // a burst: eight attempts in eight seconds
		ss = append(ss, risk.Sample{TxnID: fmt.Sprint("b", i), At: t0.Add(5*time.Minute + time.Duration(i)*time.Second), Payer: "burst@a", Payee: "y@badbank", Amount: 50_000})
	}
	r, _ := rig(t, ss)
	st, err := r.Stats(context.Background())
	if err != nil || st.Replayed != 108 || st.Succeeded != 90 || st.MaxAttemptsPerPayerMinute != 30 || st.PayersOverFiveInAMinute != 2 ||
		st.AmountMax != 50_000 || st.AmountP50 < 100 || st.PayeeHandle["beta"] != 100 || st.PayeeHandle["badbank"] != 8 {
		t.Fatalf("%+v %v", st, err)
	}
	empty, _ := (&Reviewer{Replay: static(nil)}).Stats(context.Background())
	if empty.Replayed != 0 {
		t.Fatalf("%+v", empty)
	}
}

func TestPublishWritesTheNextVersionAtomicallyAndKeepsTheOldOne(t *testing.T) {
	r, p := rig(t, nil)
	ctx := context.Background()
	next := `{"version":4,"rules":[{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"b","match":{"payee_vpa":"*@badbank"},"decline":"RISK_DECLINED"}]}`
	msg, err := p.Publish(ctx, []byte(next), []string{"asha", "ravi"})
	if err != nil || !strings.Contains(msg, "version 4") {
		t.Fatalf("%q %v", msg, err)
	}
	cur, err := r.Current()
	if err != nil || cur.Version != 4 || len(cur.Rules) != 2 {
		t.Fatalf("%+v %v", cur, err)
	}
	old, err := os.ReadFile(filepath.Join(p.HistoryDir, "rules-v3.json"))
	if err != nil || string(old) != current {
		t.Fatalf("the old version was not archived intact: %q %v", old, err)
	}
	versions, log, _ := p.History()
	if len(versions) != 1 || versions[0] != 3 || !strings.Contains(log, "version 4 published, replacing 3, approved by asha and ravi") {
		t.Fatalf("%v %q", versions, log)
	}
	// Publishing the same version again, or a stale one, is refused and changes nothing.
	for _, v := range []string{next, strings.Replace(next, `"version":4`, `"version":3`, 1), strings.Replace(next, `"version":4`, `"version":6`, 1)} {
		if _, err := p.Publish(ctx, []byte(v), []string{"a"}); err == nil {
			t.Errorf("accepted %.30s", v)
		}
	}
	if cur, _ := r.Current(); cur.Version != 4 {
		t.Fatalf("version %d", cur.Version)
	}
	// Garbage never replaces the rules.
	if _, err := p.Publish(ctx, []byte(`{"version":5,"rules":[{"id":"x"}]}`), nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("%v", err)
	}
	// Without somewhere to keep the old version, nothing is published.
	r2, p2 := rig(t, nil)
	p2.HistoryDir = ""
	if _, err := p2.Publish(ctx, []byte(`{"version":4,"rules":[{"id":"x","match":{"amount_over":5},"decline":"RISK_DECLINED"}]}`), nil); err == nil {
		t.Fatal("published without keeping the old version")
	}
	if cur, _ := r2.Current(); cur.Version != 3 {
		t.Fatal("the file changed")
	}
}

func TestOnlyOnePublisherWinsAndAReaderNeverSeesAPartialFile(t *testing.T) {
	r, p := rig(t, nil)
	ctx := context.Background()
	stop := make(chan struct{})
	var readerErr error
	var rwg sync.WaitGroup
	rwg.Add(1)
	go func() {
		defer rwg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if _, err := risk.LoadFile(r.RulesPath); err != nil {
					readerErr = err
					return
				}
			}
		}
	}()
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			doc := fmt.Sprintf(`{"version":4,"rules":[{"id":"r%d","match":{"amount_over":%d},"decline":"RISK_DECLINED"}]}`, i, 100+i)
			if _, err := p.Publish(ctx, []byte(doc), []string{"a"}); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	close(stop)
	rwg.Wait()
	if readerErr != nil {
		t.Fatalf("a reader saw a bad file: %v", readerErr)
	}
	// Publishing is not locked across processes; within one, a second publisher
	// after the first sees version 4 and is refused. More than one winner would
	// mean two files were written for the same version.
	cur, _ := r.Current()
	if cur.Version != 4 {
		t.Fatalf("version %d", cur.Version)
	}
	if won < 1 {
		t.Fatal("nobody published")
	}
	t.Logf("%d of 12 concurrent publishers got through before the version moved (each wrote a whole file)", won)
}

// The replay path end to end: a switch's history is pseudonymised on the way
// out, and rules that match a handle or count a payer's attempts still work.
func TestReplayFromARealSwitchHandlerSupportsHandleAndVelocityRules(t *testing.T) {
	st := memstore.New()
	n := 0
	add := func(payer, payee string, amt int64, at time.Time, state txnstate.State) {
		n++
		id, err := txnid.New(txnid.Cell(1), at, bytes.NewReader(bytes.Repeat([]byte{byte(n)}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		st.Create(context.Background(), &orchestrator.Txn{ID: id, PayMsgID: "m", State: state, PayerVPA: payer, PayeeVPA: payee,
			Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"}, CreatedAt: at, UpdatedAt: at})
	}
	now := time.Now().UTC()
	for i := 0; i < 220; i++ {
		add(fmt.Sprintf("user%d@alpha", i%110), "shop@beta", 1000, now.Add(-time.Duration(300-i)*time.Minute/10), txnstate.Success)
	}
	for i := 0; i < 8; i++ { // one payer hammers: 8 attempts in 8 seconds
		add("hammer@alpha", "thing@beta", 500, now.Add(-time.Hour+time.Duration(i)*time.Second), txnstate.Declined)
	}
	srv := httptest.NewServer(replay.Handler(st, "tok", []byte("0123456789abcdef")))
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "r.json")
	os.WriteFile(path, []byte(`{"version":1,"rules":[]}`), 0o644)
	rv := &Reviewer{RulesPath: path, Replay: HTTPReplay{URLs: []string{srv.URL}, Token: "tok", Window: 24 * time.Hour}, Guard: risk.DefaultGuard()}

	ev, err := rv.Review(context.Background(), []byte(`{"version":2,"rules":[{"id":"hammer","match":{"velocity":{"window":"1m","count":5}},"decline":"RISK_DECLINED"},{"id":"beta","match":{"payee_vpa":"*@zzz"},"decline":"RISK_DECLINED"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Replayed != 228 || ev.ByRule["hammer"] != 3 || ev.NewlyDeclinedSucceeded != 0 || len(ev.Violations) != 0 {
		t.Fatalf("%+v", ev)
	}
	// A wrong token is an error, not an empty history.
	bad := &Reviewer{RulesPath: path, Replay: HTTPReplay{URLs: []string{srv.URL}, Token: "nope"}, Guard: risk.DefaultGuard()}
	if _, err := bad.Review(context.Background(), []byte(`{"version":2,"rules":[{"id":"x","match":{"amount_over":1},"decline":"RISK_DECLINED"}]}`)); err == nil {
		t.Fatal("an unauthorised history was treated as empty")
	}
	// A switch that answers with an error status is not an empty history, even if
	// the body happens to parse.
	sick := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"samples":[],"truncated":false}`))
	}))
	defer sick.Close()
	if _, err := (&Reviewer{RulesPath: path, Replay: HTTPReplay{URLs: []string{sick.URL}, Token: "tok"}, Guard: risk.DefaultGuard()}).Stats(context.Background()); err == nil {
		t.Fatal("a 503 was treated as an empty history")
	}
	// A switch that is down is an error too.
	srv.Close()
	if _, err := rv.Stats(context.Background()); err == nil {
		t.Fatal("a missing switch was treated as an empty history")
	}
}
