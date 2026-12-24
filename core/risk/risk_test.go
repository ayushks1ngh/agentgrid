package risk_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/core/risk"
)

const (
	ok       = risk.Allow
	declined = risk.Declined
	limit    = risk.LimitExceeded
)

var t0 = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

const v1 = `{"version":1,"rules":[
  {"id":"cap","match":{"amount_over":200000},"decline":"LIMIT_EXCEEDED"},
  {"id":"badbank","match":{"payee_vpa":"*@badbank"},"decline":"RISK_DECLINED"}
]}`

func engine(t *testing.T, rules string) *risk.Engine {
	t.Helper()
	rs, err := risk.Parse([]byte(rules))
	if err != nil {
		t.Fatal(err)
	}
	return risk.NewEngine(rs, nil)
}

func TestRulesDecideAndRecordWhich(t *testing.T) {
	e := engine(t, v1)
	cases := []struct {
		payee  string
		amount int64
		want   risk.Outcome
		rule   string
	}{
		{"bob@beta", 100, ok, ""},
		{"bob@beta", 200_000, ok, ""}, // the cap is "over", so the boundary passes
		{"bob@beta", 200_001, limit, "cap"},
		{"x@badbank", 100, declined, "badbank"},
		{"x@badbank", 300_000, limit, "cap"}, // first matching rule wins
	}
	for _, c := range cases {
		d := e.Evaluate(t0, "alice@alpha", c.payee, c.amount)
		if d.Outcome != c.want || d.RuleID != c.rule || d.Version != 1 {
			t.Errorf("%s %d: got %+v, want code %v rule %q", c.payee, c.amount, d, c.want, c.rule)
		}
	}
}

func TestBuiltinsCannotBeSwitchedOffByData(t *testing.T) {
	e := engine(t, `{"version":1,"rules":[]}`)
	for _, c := range []struct {
		payer, payee string
		amount       int64
	}{{"a@x", "b@x", 0}, {"a@x", "b@x", -5}, {"a@x", "a@x", 10}} {
		if d := e.Evaluate(t0, c.payer, c.payee, c.amount); d.Outcome != declined {
			t.Errorf("%+v allowed: %+v", c, d)
		}
	}
}

func TestVelocity(t *testing.T) {
	e := engine(t, `{"version":1,"rules":[{"id":"fast","match":{"velocity":{"window":"1m","count":3}},"decline":"RISK_DECLINED"}]}`)
	for i := 0; i < 3; i++ {
		if d := e.Evaluate(t0.Add(time.Duration(i)*10*time.Second), "a@x", "b@y", 10); d.Outcome != ok {
			t.Fatalf("attempt %d declined: %+v", i, d)
		}
	}
	if d := e.Evaluate(t0.Add(30*time.Second), "a@x", "b@y", 10); d.RuleID != "fast" {
		t.Fatalf("fourth attempt in the window: %+v", d)
	}
	// Another payer is unaffected.
	if d := e.Evaluate(t0.Add(30*time.Second), "c@x", "b@y", 10); d.Outcome != ok {
		t.Fatalf("other payer declined: %+v", d)
	}
	// Once the window has passed the payer is clear again.
	if d := e.Evaluate(t0.Add(10*time.Minute), "a@x", "b@y", 10); d.Outcome != ok {
		t.Fatalf("after the window: %+v", d)
	}
}

func TestParseRejectsBadRules(t *testing.T) {
	bad := map[string]string{
		"unknown field":   `{"version":1,"rules":[{"id":"a","match":{"amount_ovr":5},"decline":"RISK_DECLINED"}]}`,
		"empty match":     `{"version":1,"rules":[{"id":"a","match":{},"decline":"RISK_DECLINED"}]}`,
		"bad decline":     `{"version":1,"rules":[{"id":"a","match":{"amount_over":5},"decline":"OK"}]}`,
		"duplicate id":    `{"version":1,"rules":[{"id":"a","match":{"amount_over":5},"decline":"RISK_DECLINED"},{"id":"a","match":{"amount_over":6},"decline":"RISK_DECLINED"}]}`,
		"no version":      `{"rules":[]}`,
		"bad pattern":     `{"version":1,"rules":[{"id":"a","match":{"payer_vpa":"[x"},"decline":"RISK_DECLINED"}]}`,
		"bad velocity":    `{"version":1,"rules":[{"id":"a","match":{"velocity":{"window":"0s","count":1}},"decline":"RISK_DECLINED"}]}`,
		"bad window text": `{"version":1,"rules":[{"id":"a","match":{"velocity":{"window":"soon","count":1}},"decline":"RISK_DECLINED"}]}`,
		"not json":        `rules`,
	}
	for name, doc := range bad {
		if _, err := risk.Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBacktestShowsWhatWouldChange(t *testing.T) {
	before, _ := risk.Parse([]byte(v1))
	after, err := risk.Parse([]byte(`{"version":2,"rules":[
	  {"id":"cap","match":{"amount_over":50000},"decline":"LIMIT_EXCEEDED"},
	  {"id":"badbank","match":{"payee_vpa":"*@badbank"},"decline":"LIMIT_EXCEEDED"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s := func(id string, sec int, payee string, amt int64) risk.Sample {
		return risk.Sample{TxnID: id, At: t0.Add(time.Duration(sec) * time.Second), Payer: "a@x", Payee: payee, Amount: amt}
	}
	// Deliberately out of order: the replay sorts by time.
	rep := risk.Backtest(before, after, []risk.Sample{
		s("3", 3, "x@badbank", 10),
		s("1", 1, "b@y", 100),
		s("2", 2, "b@y", 60_000),
	})
	if rep.Total != 3 || rep.DeclinedBefore != 1 || rep.DeclinedAfter != 2 {
		t.Fatalf("totals: %+v", rep)
	}
	if len(rep.NewlyDeclined) != 1 || rep.NewlyDeclined[0].TxnID != "2" || rep.NewlyDeclined[0].After.RuleID != "cap" {
		t.Fatalf("newly declined: %+v", rep.NewlyDeclined)
	}
	if len(rep.OutcomeChanged) != 1 || rep.OutcomeChanged[0].TxnID != "3" {
		t.Fatalf("code changed: %+v", rep.OutcomeChanged)
	}
	if len(rep.NewlyAllowed) != 0 {
		t.Fatalf("newly allowed: %+v", rep.NewlyAllowed)
	}
}

func TestWatchSwapsValidFilesAndKeepsGoodRulesOnBadOnes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rules.json")
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(v1)
	rs, err := risk.LoadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	e := risk.NewEngine(rs, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan error, 16)
	go e.Watch(ctx, file, 10*time.Millisecond, func(_ int, err error) { events <- err })
	wait := func(cond func() bool) {
		t.Helper()
		for i := 0; i < 300; i++ {
			if cond() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out")
	}

	write(`{"version":2,"rules":[{"id":"cap","match":{"amount_over":10},"decline":"LIMIT_EXCEEDED"}]}`)
	wait(func() bool { return e.Version() == 2 })
	if d := e.Evaluate(t0, "a@x", "b@y", 11); d.RuleID != "cap" || d.Version != 2 {
		t.Fatalf("new rules not in force: %+v", d)
	}

	write(`{"version":3,"rules":[{"id":"x","match":{},"decline":"RISK_DECLINED"}]}`) // invalid
	wait(func() bool {
		select {
		case err := <-events:
			return err != nil && strings.Contains(err.Error(), "no conditions")
		default:
			return false
		}
	})
	if e.Version() != 2 {
		t.Fatalf("an invalid file replaced the rules: version %d", e.Version())
	}

	write(v1) // an older version
	wait(func() bool {
		select {
		case err := <-events:
			return err != nil && strings.Contains(err.Error(), "lower")
		default:
			return false
		}
	})
	if e.Version() != 2 {
		t.Fatalf("a rollback replaced the rules: version %d", e.Version())
	}
}

func TestAmountOnlyKeepsAmountRulesAndNamesTheRest(t *testing.T) {
	rs, err := risk.Parse([]byte(`{"version":4,"rules":[
	  {"id":"cap","match":{"amount_over":100},"decline":"LIMIT_EXCEEDED"},
	  {"id":"bank","match":{"payee_vpa":"*@bad"},"decline":"RISK_DECLINED"},
	  {"id":"fast","match":{"velocity":{"window":"1m","count":2}},"decline":"RISK_DECLINED"},
	  {"id":"mixed","match":{"amount_over":5,"payer_vpa":"a*"},"decline":"RISK_DECLINED"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	kept, skipped := rs.AmountOnly()
	if kept.Version != 4 || len(kept.Rules) != 1 || kept.Rules[0].ID != "cap" {
		t.Fatalf("kept: %+v", kept)
	}
	if strings.Join(skipped, ",") != "bank,fast,mixed" {
		t.Fatalf("skipped: %v", skipped)
	}
	if err := kept.Validate(); err != nil {
		t.Fatalf("reduced set is not valid: %v", err)
	}
}
