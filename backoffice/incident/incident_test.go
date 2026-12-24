package incident

import (
	"context"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC)

func newMon() (*Monitor, *Memory, *time.Time) {
	now := t0
	st := NewMemory()
	return NewMonitor(Config{DeemedMin: 3, ExceptionsMin: 10, NotifyDeadMin: 1, ClearAfter: 2}, st, func() time.Time { return now }), st, &now
}

func TestThresholdsOpenIncidentsAndBelowThemNothingHappens(t *testing.T) {
	m, st, _ := newMon()
	ctx := context.Background()
	if o, err := m.Check(ctx, Snapshot{DeemedStuck: 2, OpenExceptions: 9, Health: map[string]bool{"bank-a": true}}); err != nil || len(o) != 0 {
		t.Fatalf("%v %v", o, err)
	}
	o, err := m.Check(ctx, Snapshot{DeemedStuck: 3, OpenExceptions: 10, NotifyDead: 1, Health: map[string]bool{"bank-a": true, "bank-b": false}})
	if err != nil || len(o) != 4 {
		t.Fatalf("%d %v", len(o), err)
	}
	kinds := map[Kind]string{}
	for _, i := range o {
		kinds[i.Kind] = i.Subject
		if i.Status != StatusOpen || len(i.Timeline) != 1 || i.Timeline[0].By != "monitor" || i.Summary == "" {
			t.Errorf("%+v", i)
		}
	}
	if kinds[KindServiceDown] != "bank-b" || len(kinds) != 4 {
		t.Fatalf("%v", kinds)
	}
	if all, _ := st.List(ctx, StatusOpen); len(all) != 4 {
		t.Fatalf("%d open", len(all))
	}
}

func TestTheSameProblemIsOneIncidentWithCurrentNumbers(t *testing.T) {
	m, st, _ := newMon()
	ctx := context.Background()
	m.Check(ctx, Snapshot{DeemedStuck: 3})
	o, _ := m.Check(ctx, Snapshot{DeemedStuck: 7})
	if len(o) != 0 {
		t.Fatalf("a second incident opened: %v", o)
	}
	all, _ := st.List(ctx, "")
	if len(all) != 1 || all[0].Signals["deemedStuck"] != "7" || !strings.Contains(all[0].Summary, "7 payments") {
		t.Fatalf("%+v", all)
	}
	// Two services down are two incidents.
	m2, st2, _ := newMon()
	m2.Check(ctx, Snapshot{Health: map[string]bool{"a": false, "b": false}})
	if all, _ := st2.List(ctx, ""); len(all) != 2 {
		t.Fatalf("%d", len(all))
	}
}

func TestAnIncidentResolvesOnlyAfterTheSignalStaysClear(t *testing.T) {
	m, st, now := newMon()
	ctx := context.Background()
	m.Check(ctx, Snapshot{DeemedStuck: 5})
	quiet := Snapshot{}
	m.Check(ctx, quiet) // one clear check: still open
	if o, _ := st.List(ctx, StatusOpen); len(o) != 1 {
		t.Fatal("resolved after one clear check")
	}
	m.Check(ctx, Snapshot{DeemedStuck: 5}) // it came back: the count starts over
	m.Check(ctx, quiet)
	if o, _ := st.List(ctx, StatusOpen); len(o) != 1 {
		t.Fatal("a flapping signal resolved the incident")
	}
	*now = t0.Add(10 * time.Minute)
	m.Check(ctx, quiet)
	all, _ := st.List(ctx, "")
	if len(all) != 1 || all[0].Status != StatusResolved || !all[0].ResolvedAt.Equal(*now) {
		t.Fatalf("%+v", all)
	}
	last := all[0].Timeline[len(all[0].Timeline)-1]
	if last.By != "monitor" || !strings.Contains(last.What, "resolved") {
		t.Fatalf("%+v", last)
	}
	// A later recurrence is a new incident, not a reopened one.
	o, _ := m.Check(ctx, Snapshot{DeemedStuck: 9})
	if len(o) != 1 || o[0].ID == all[0].ID {
		t.Fatalf("%v", o)
	}
}

func TestClearAnswersForOneIncident(t *testing.T) {
	m, _, _ := newMon()
	if ok, _ := m.Clear(Snapshot{DeemedStuck: 1}, KindDeemedBacklog, ""); !ok {
		t.Fatal("below the threshold is clear")
	}
	if ok, why := m.Clear(Snapshot{DeemedStuck: 9}, KindDeemedBacklog, ""); ok || !strings.Contains(why, "still present") {
		t.Fatalf("%v %s", ok, why)
	}
	if ok, _ := m.Clear(Snapshot{Health: map[string]bool{"a": false}}, KindServiceDown, "b"); !ok {
		t.Fatal("another service being down does not count")
	}
	if ok, _ := m.Clear(Snapshot{Health: map[string]bool{"a": false}}, KindServiceDown, "a"); ok {
		t.Fatal("a is down")
	}
}

func TestServiceNotesAndEscalation(t *testing.T) {
	m, st, _ := newMon()
	ctx := context.Background()
	o, _ := m.Check(ctx, Snapshot{NotifyDead: 2})
	svc := NewService(st, func() time.Time { return t0 })
	if err := svc.Note(ctx, o[0].ID, "asha", " looked at it "); err != nil {
		t.Fatal(err)
	}
	if err := svc.Escalate(ctx, o[0].ID, "runbook", "oncall"); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, o[0].ID)
	if !got.Escalated || got.EscalatedTo != "oncall" || len(got.Timeline) != 3 || got.Timeline[1].What != "looked at it" {
		t.Fatalf("%+v", got)
	}
	if err := svc.Note(ctx, "INC-none", "x", "y"); err != ErrNotFound {
		t.Fatalf("%v", err)
	}
}

func TestKindsListsEveryKind(t *testing.T) {
	if got := strings.Join(Kinds(), ","); got != "DEEMED_BACKLOG,EXCEPTION_SPIKE,NOTIFY_DEAD,SERVICE_DOWN" {
		t.Fatal(got)
	}
}
