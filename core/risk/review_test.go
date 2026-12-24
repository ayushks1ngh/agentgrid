package risk

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func rs(t *testing.T, v int, rules string) *RuleSet {
	t.Helper()
	r, err := Parse([]byte(fmt.Sprintf(`{"version":%d,"rules":[%s]}`, v, rules)))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestUntestableRulesAreThoseThatNameAPerson(t *testing.T) {
	r := rs(t, 1, `
	  {"id":"big","match":{"amount_over":100000},"decline":"LIMIT_EXCEEDED"},
	  {"id":"handle","match":{"payee_vpa":"*@badbank"},"decline":"RISK_DECLINED"},
	  {"id":"person","match":{"payer_vpa":"mallory@alpha"},"decline":"RISK_DECLINED"},
	  {"id":"person2","match":{"payee_vpa":"m*@alpha"},"decline":"RISK_DECLINED"},
	  {"id":"fast","match":{"velocity":{"window":"1m","count":5}},"decline":"RISK_DECLINED"}`)
	if got := strings.Join(r.Untestable(), ","); got != "person,person2" {
		t.Fatalf("%s", got)
	}
}

func TestDiffNamesWhatChanged(t *testing.T) {
	a := rs(t, 1, `{"id":"big","match":{"amount_over":100000},"decline":"LIMIT_EXCEEDED"},{"id":"old","match":{"amount_over":5},"decline":"RISK_DECLINED"}`)
	b := rs(t, 2, `{"id":"big","match":{"amount_over":50000},"decline":"LIMIT_EXCEEDED"},{"id":"new","match":{"payee_vpa":"*@x"},"decline":"RISK_DECLINED"}`)
	var got []string
	for _, c := range Diff(a, b) {
		got = append(got, c.Kind+" "+c.ID+": "+c.Summary)
	}
	want := []string{"changed big: amount over 100000 -> LIMIT_EXCEEDED -> amount over 50000 -> LIMIT_EXCEEDED", "added new: payee *@x -> RISK_DECLINED", "removed old: amount over 5 -> RISK_DECLINED"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q\nwant %q", got, want)
	}
	if len(Diff(a, a)) != 0 {
		t.Fatal("no change should be no diff")
	}
}

func samples(n int, amount int64, payer func(i int) string) []Sample {
	t0 := time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC)
	var out []Sample
	for i := 0; i < n; i++ {
		out = append(out, Sample{TxnID: fmt.Sprint(i), At: t0.Add(time.Duration(i) * time.Second), Payer: payer(i), Payee: "p@beta", Amount: amount, Succeeded: true})
	}
	return out
}

func TestBacktestCountsHowManyGoodPaymentsAChangeWouldStop(t *testing.T) {
	cur := rs(t, 1, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"}`)
	next := rs(t, 2, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"mid","match":{"amount_over":4000},"decline":"RISK_DECLINED"}`)
	ss := append(samples(90, 1000, func(i int) string { return fmt.Sprintf("p%d@a", i) }), samples(10, 9000, func(i int) string { return fmt.Sprintf("q%d@a", i) })...)
	rep := Backtest(cur, next, ss)
	if rep.Total != 100 || rep.Succeeded != 100 || rep.NewlyDeclinedSucceeded != 10 || len(rep.NewlyDeclined) != 10 {
		t.Fatalf("%+v", rep)
	}
	// Payments that failed anyway are not counted as good ones stopped.
	for i := range ss {
		if ss[i].Amount == 9000 {
			ss[i].Succeeded = false
		}
	}
	if rep := Backtest(cur, next, ss); rep.Succeeded != 90 || rep.NewlyDeclinedSucceeded != 0 || len(rep.NewlyDeclined) != 10 {
		t.Fatalf("%+v", rep)
	}
}

func TestTheGuardRefusesWhatShouldNotBeProposed(t *testing.T) {
	g := DefaultGuard()
	cur := rs(t, 3, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"}`)
	ss := samples(300, 1000, func(i int) string { return fmt.Sprintf("p%d@a", i%50) })
	check := func(next *RuleSet) string {
		return strings.Join(g.Check(cur, next, Backtest(cur, next, ss)), " | ")
	}
	good := rs(t, 4, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"burst","match":{"velocity":{"window":"1m","count":5000}},"decline":"RISK_DECLINED"}`)
	if v := check(good); v != "" {
		t.Fatalf("a harmless change was refused: %s", v)
	}
	for name, c := range map[string]struct {
		next *RuleSet
		want string
	}{
		"wrong version":     {rs(t, 9, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"x","match":{"payee_vpa":"*@zzz"},"decline":"RISK_DECLINED"}`), "must be 4"},
		"no change":         {rs(t, 4, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"}`), "same as the ones in force"},
		"names a person":    {rs(t, 4, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"m","match":{"payer_vpa":"mallory@alpha"},"decline":"RISK_DECLINED"}`), "cannot be tested"},
		"stops good ones":   {rs(t, 4, `{"id":"small","match":{"amount_over":500},"decline":"RISK_DECLINED"}`), "stopped 300 of 300"},
		"fires on a retry":  {rs(t, 4, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"r","match":{"velocity":{"window":"1m","count":2}},"decline":"RISK_DECLINED"}`), "ordinary retries"},
		"looks back a week": {rs(t, 4, `{"id":"huge","match":{"amount_over":10000000},"decline":"LIMIT_EXCEEDED"},{"id":"r","match":{"velocity":{"window":"168h","count":9}},"decline":"RISK_DECLINED"}`), "looks back further"},
	} {
		if v := check(c.next); !strings.Contains(v, c.want) {
			t.Errorf("%s: %q lacks %q", name, v, c.want)
		}
	}
	// Too little history to say anything.
	few := samples(20, 1000, func(i int) string { return "p@a" })
	if v := g.Check(cur, good, Backtest(cur, good, few)); len(v) == 0 || !strings.Contains(strings.Join(v, "|"), "at least 200") {
		t.Fatalf("%v", v)
	}
	// Too many rules.
	var many []string
	for i := 0; i < 60; i++ {
		many = append(many, fmt.Sprintf(`{"id":"r%d","match":{"payee_vpa":"*@h%d"},"decline":"RISK_DECLINED"}`, i, i))
	}
	if v := check(rs(t, 4, strings.Join(many, ","))); !strings.Contains(v, "more than 50 rules") {
		t.Fatalf("%s", v)
	}
	// A deployment can set its own limits.
	loose := g
	loose.MaxNewlyDeclinedSucceededPct = 100
	small := rs(t, 4, `{"id":"small","match":{"amount_over":500},"decline":"RISK_DECLINED"}`)
	if v := loose.Check(cur, small, Backtest(cur, small, ss)); len(v) != 0 {
		t.Fatalf("%v", v)
	}
}
