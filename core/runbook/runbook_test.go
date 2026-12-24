package runbook

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

var kinds = []string{"DEEMED_BACKLOG", "SERVICE_DOWN", "EXCEPTION_SPIKE"}

const good = `{
  "version": 1,
  "restartable": ["bank-b", "switch-1"],
  "runbooks": [
    {"id": "RB-DEEMED", "title": "Clear a DEEMED backlog", "appliesTo": ["DEEMED_BACKLOG"],
     "steps": [{"op": "reconcile"}, {"op": "auto_resolve_exceptions"}, {"op": "verify_signal"}]},
    {"id": "RB-RESTART-BANK", "title": "Restart a bank", "appliesTo": ["SERVICE_DOWN"], "subjects": ["bank-b"], "approvals": 2,
     "steps": [{"op": "note", "params": {"text": "restarting bank-b"}}, {"op": "restart_workload", "params": {"workload": "bank-b"}}, {"op": "verify_signal"}, {"op": "escalate", "params": {"to": "oncall"}}]}
  ]
}`

func TestAGoodCatalogueLoadsWithDefaults(t *testing.T) {
	c, err := Parse([]byte(good), kinds)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := c.Get("RB-DEEMED")
	b, _ := c.Get("RB-RESTART-BANK")
	if a.Approvals != 1 || b.Approvals != 2 || len(c.ForKind("SERVICE_DOWN")) != 1 || len(c.ForKind("NOPE")) != 0 {
		t.Fatalf("%+v %+v", a, b)
	}
	if _, ok := c.Get("RB-NONE"); ok {
		t.Fatal("found a runbook that is not there")
	}
	// A runbook can be narrowed to the incidents it is meant for.
	if !b.Fits("SERVICE_DOWN", "bank-b") || b.Fits("SERVICE_DOWN", "switch-1") || b.Fits("DEEMED_BACKLOG", "bank-b") {
		t.Fatal("Fits")
	}
	if !a.Fits("DEEMED_BACKLOG", "") || !a.Fits("DEEMED_BACKLOG", "anything") || a.Fits("SERVICE_DOWN", "") {
		t.Fatal("an un-narrowed runbook fits any subject of its kinds")
	}
	if len(c.For("SERVICE_DOWN", "bank-b")) != 1 || len(c.For("SERVICE_DOWN", "bank-a")) != 0 {
		t.Fatal("For")
	}
}

func TestBadCataloguesAreRefusedWithEveryProblem(t *testing.T) {
	base := func(rb string) string {
		return `{"version":1,"restartable":["bank-b"],"runbooks":[` + rb + `]}`
	}
	for name, doc := range map[string]string{
		"unknown field":        `{"version":1,"restartable":[],"runbooks":[],"extra":true}`,
		"wrong version":        `{"version":2,"restartable":[],"runbooks":[]}`,
		"bad id":               base(`{"id":"deemed","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"reconcile"}]}`),
		"no title":             base(`{"id":"RB-ALPHA","title":" ","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"reconcile"}]}`),
		"unknown kind":         base(`{"id":"RB-ALPHA","title":"t","appliesTo":["WEATHER"],"steps":[{"op":"reconcile"}]}`),
		"no kind":              base(`{"id":"RB-ALPHA","title":"t","appliesTo":[],"steps":[{"op":"reconcile"}]}`),
		"no steps":             base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[]}`),
		"too many steps":       base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[` + strings.Repeat(`{"op":"reconcile"},`, 12) + `{"op":"reconcile"}]}`),
		"unknown op":           base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"drop_database"}]}`),
		"params on reconcile":  base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"reconcile","params":{"x":"y"}}]}`),
		"restart not listed":   base(`{"id":"RB-ALPHA","title":"t","appliesTo":["SERVICE_DOWN"],"subjects":["postgres-1"],"approvals":2,"steps":[{"op":"restart_workload","params":{"workload":"postgres-1"}}]}`),
		"restart odd name":     base(`{"id":"RB-ALPHA","title":"t","appliesTo":["SERVICE_DOWN"],"subjects":["bank-b"],"approvals":2,"steps":[{"op":"restart_workload","params":{"workload":"bank-b; rm -rf /"}}]}`),
		"restart extra":        base(`{"id":"RB-ALPHA","title":"t","appliesTo":["SERVICE_DOWN"],"subjects":["bank-b"],"approvals":2,"steps":[{"op":"restart_workload","params":{"workload":"bank-b","force":"yes"}}]}`),
		"restart one person":   base(`{"id":"RB-ALPHA","title":"t","appliesTo":["SERVICE_DOWN"],"subjects":["bank-b"],"approvals":1,"steps":[{"op":"restart_workload","params":{"workload":"bank-b"}}]}`),
		"restart no subject":   base(`{"id":"RB-ALPHA","title":"t","appliesTo":["SERVICE_DOWN"],"approvals":2,"steps":[{"op":"restart_workload","params":{"workload":"bank-b"}}]}`),
		"auto with two people": base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"approvals":2,"autoRunnable":true,"steps":[{"op":"reconcile"}]}`),
		"auto restart":         base(`{"id":"RB-ALPHA","title":"t","appliesTo":["SERVICE_DOWN"],"subjects":["bank-b"],"approvals":2,"autoRunnable":true,"steps":[{"op":"restart_workload","params":{"workload":"bank-b"}}]}`),
		"odd subject":          base(`{"id":"RB-ALPHA","title":"t","appliesTo":["SERVICE_DOWN"],"subjects":["bank b!"],"steps":[{"op":"reconcile"}]}`),
		"three approvals":      base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"approvals":3,"steps":[{"op":"reconcile"}]}`),
		"escalate nowhere":     base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"escalate","params":{"to":"everyone"}}]}`),
		"long note":            base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"note","params":{"text":"` + strings.Repeat("x", 301) + `"}}]}`),
		"duplicate id":         base(`{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"reconcile"}]},{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"reconcile"}]}`),
	} {
		if _, err := Parse([]byte(doc), kinds); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Every problem is reported, not just the first.
	_, err := Parse([]byte(base(`{"id":"x","title":"","appliesTo":[],"steps":[]}`)), kinds)
	if err == nil || strings.Count(err.Error(), ";") < 3 {
		t.Fatalf("%v", err)
	}
}

type env struct {
	calls    []string
	failOn   string
	notClear bool
}

func (e *env) rec(s string, err error) (string, error) {
	e.calls = append(e.calls, s)
	if e.failOn == s {
		return "", errors.New("boom")
	}
	return s + " done", err
}
func (e *env) Reconcile(context.Context) (string, error) { return e.rec("reconcile", nil) }
func (e *env) AutoResolveExceptions(context.Context) (string, error) {
	return e.rec("auto_resolve", nil)
}
func (e *env) Restart(_ context.Context, w string) (string, error) { return e.rec("restart:"+w, nil) }
func (e *env) Verify(context.Context, string) (bool, string, error) {
	e.calls = append(e.calls, "verify")
	return !e.notClear, "checked", nil
}
func (e *env) Note(_ context.Context, t string) error { _, err := e.rec("note:"+t, nil); return err }
func (e *env) Escalate(_ context.Context, to string) error {
	_, err := e.rec("escalate:"+to, nil)
	return err
}

func TestRunExecutesStepsInOrderAndStopsAtTheFirstFailure(t *testing.T) {
	c, _ := Parse([]byte(good), kinds)
	rb, _ := c.Get("RB-RESTART-BANK")
	e := &env{}
	res := c.Run(context.Background(), e, rb, "SERVICE_DOWN", func() time.Time { return time.Unix(1, 0) })
	if !res.OK || strings.Join(e.calls, ",") != "note:restarting bank-b,restart:bank-b,verify,escalate:oncall" {
		t.Fatalf("%+v %v", res, e.calls)
	}
	if !strings.Contains(res.Summary(), "completed") || !strings.Contains(res.Summary(), "4 steps run") {
		t.Fatal(res.Summary())
	}
	// A failing step stops the run: nothing after it is attempted.
	e = &env{failOn: "restart:bank-b"}
	res = c.Run(context.Background(), e, rb, "SERVICE_DOWN", nil)
	if res.OK || len(res.Steps) != 2 || res.Steps[1].Error != "boom" || strings.Join(e.calls, ",") != "note:restarting bank-b,restart:bank-b" {
		t.Fatalf("%+v %v", res, e.calls)
	}
	if !strings.Contains(res.Summary(), "stopped") || !strings.Contains(res.Summary(), "FAILED: boom") {
		t.Fatal(res.Summary())
	}
	// A verify that finds the problem still there stops the run too (no escalate).
	e = &env{notClear: true}
	res = c.Run(context.Background(), e, rb, "SERVICE_DOWN", nil)
	if res.OK || !strings.Contains(res.Steps[len(res.Steps)-1].Error, "not clear") || strings.Contains(strings.Join(e.calls, ","), "escalate") {
		t.Fatalf("%+v %v", res, e.calls)
	}
}

func TestAnAutoRunnableRunbookIsAllowedOnlyWhenItIsSafeToBe(t *testing.T) {
	c, err := Parse([]byte(`{"version":1,"restartable":[],"runbooks":[{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"],"autoRunnable":true,"steps":[{"op":"reconcile"},{"op":"verify_signal"}]}]}`), kinds)
	if err != nil {
		t.Fatal(err)
	}
	if rb, _ := c.Get("RB-ALPHA"); !rb.AutoRunnable || rb.Approvals != 1 {
		t.Fatalf("%+v", rb)
	}
}

func TestRunRechecksStepsBecauseACatalogueIsData(t *testing.T) {
	c, _ := Parse([]byte(good), kinds)
	e := &env{}
	// A runbook built by hand (not through Parse) with a step the catalogue forbids.
	rb := Runbook{ID: "RB-X", Steps: []Step{{Op: "restart_workload", Params: map[string]string{"workload": "postgres-1"}}}}
	if res := c.Run(context.Background(), e, rb, "SERVICE_DOWN", nil); res.OK || len(e.calls) != 0 {
		t.Fatalf("%+v %v", res, e.calls)
	}
	rb = Runbook{ID: "RB-Y", Steps: []Step{{Op: "format_disk"}}}
	if res := c.Run(context.Background(), e, rb, "", nil); res.OK || len(e.calls) != 0 {
		t.Fatalf("%+v %v", res, e.calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	good1, _ := c.Get("RB-DEEMED")
	if res := c.Run(ctx, e, good1, "DEEMED_BACKLOG", nil); res.OK || len(e.calls) != 0 {
		t.Fatalf("a cancelled run started: %+v %v", res, e.calls)
	}
}

func TestTheOperationSetIsClosedAndSmall(t *testing.T) {
	want := "auto_resolve_exceptions,escalate,note,reconcile,restart_workload,verify_signal"
	if got := strings.Join(Ops(), ","); got != want {
		t.Fatalf("operations changed: %s (adding one needs an ADR)", got)
	}
}

// An operation added to the closed set later is not autonomous by default: an
// autoRunnable runbook may use only the allowlist, so adding an op is not also a
// decision that no person looks at it.
func TestANewOperationIsNotAutoRunnableUntilItIsAllowlisted(t *testing.T) {
	ops["test_new_op"] = op{
		validate: func(_ *Catalogue, p map[string]string) error { return none(p) },
		run:      func(context.Context, Env, string, map[string]string) (string, error) { return "", nil },
	}
	defer delete(ops, "test_new_op")
	doc := func(auto string) []byte {
		return []byte(`{"version":1,"restartable":[],"runbooks":[{"id":"RB-ALPHA","title":"t","appliesTo":["DEEMED_BACKLOG"]` + auto + `,"steps":[{"op":"reconcile"},{"op":"test_new_op"}]}]}`)
	}
	if _, err := Parse(doc(""), kinds); err != nil {
		t.Fatalf("a person-run runbook may use it: %v", err)
	}
	if _, err := Parse(doc(`,"autoRunnable":true`), kinds); err == nil || !strings.Contains(err.Error(), "may not include test_new_op") {
		t.Fatalf("an autoRunnable runbook must not: %v", err)
	}
}
