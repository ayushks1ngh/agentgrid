package triage

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/runtime"
)

type console struct {
	mu         sync.Mutex
	disputes   string
	exception  string
	incidents  string
	onboarding string
	proposals  string // returned for /api/proposals with no status
	pending    string // returned for ?status=PENDING
}

func (c *console) Get(_ context.Context, path string, q url.Values, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var s string
	switch path {
	case "/api/disputes":
		s = c.disputes
	case "/api/exceptions":
		s = c.exception
	case "/api/incidents":
		s = c.incidents
	case "/api/onboarding":
		s = c.onboarding
	case "/api/proposals":
		s = c.proposals
		if q.Get("status") == "PENDING" {
			s = c.pending
		}
	default:
		return errors.New("unexpected " + path)
	}
	return json.Unmarshal([]byte(s), out)
}

// asks is a model that records what it was asked and ends at once.
type asks struct {
	system string
	asked  []string
}

func (a *asks) Generate(_ context.Context, r model.Request) (model.Reply, error) {
	a.system = r.System
	a.asked = append(a.asked, r.Messages[0].Blocks[0].Text)
	return model.Reply{Stop: model.StopEnd, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: "nothing to add"}}}}, nil
}

type noTools struct{}

func (noTools) Specs(context.Context) []model.ToolSpec { return nil }
func (noTools) Call(context.Context, string, json.RawMessage) (string, bool, error) {
	return "", false, errors.New("no tools")
}

var due = func(h int) string { return time.Date(2026, 10, 21, h, 0, 0, 0, time.UTC).Format(time.RFC3339) }

func TestOnlyItemsThatNeedHelpAreTriagedAndTheMostUrgentComeFirst(t *testing.T) {
	c := &console{
		disputes: `[
		  {"ID":"D-late","Status":"INVESTIGATING","DueAt":"` + due(9) + `"},
		  {"ID":"D-soon","Status":"INVESTIGATING","DueAt":"` + due(5) + `"},
		  {"ID":"D-open","Status":"OPEN","DueAt":"` + due(1) + `"},
		  {"ID":"D-done","Status":"REFUNDED","DueAt":"` + due(1) + `"},
		  {"ID":"D-waiting","Status":"INVESTIGATING","DueAt":"` + due(2) + `"},
		  {"ID":"D-refused","Status":"INVESTIGATING","DueAt":"` + due(3) + `"},
		  {"ID":"D-expired","Status":"INVESTIGATING","DueAt":"` + due(7) + `"}
		]`,
		exception: `[{"ID":"E-new","Status":"OPEN","OpenedAt":"` + due(4) + `"},{"ID":"E-seen","Status":"OPEN","OpenedAt":"` + due(1) + `"}]`,
		proposals: `[
		  {"ID":"P1","Kind":"dispute","SubjectID":"D-waiting","Status":"PENDING"},
		  {"ID":"P2","Kind":"dispute","SubjectID":"D-refused","Status":"REJECTED"},
		  {"ID":"P3","Kind":"dispute","SubjectID":"D-expired","Status":"EXPIRED"},
		  {"ID":"P4","Kind":"exception","SubjectID":"E-seen","Status":"APPROVED"}
		]`,
		pending: `[]`,
	}
	m := &asks{}
	w := &Worker{Console: c, Caller: noTools{}, Model: m, Cfg: Config{MaxPerPass: 10}}
	items, err := w.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, it := range items {
		ids = append(ids, it.Kind+"/"+it.ID)
	}
	// Disputes by deadline, then exceptions oldest first. The open, finished,
	// waiting, refused and acknowledged items are left alone; an expired one is retried.
	// By deadline: D-soon (5), D-expired (7), D-late (9).
	want := "dispute/D-soon,dispute/D-expired,dispute/D-late,exception/E-new"
	if strings.Join(ids, ",") != want {
		t.Fatalf("%v\nwant %s", ids, want)
	}
	if m.system != System {
		t.Fatal("the triage instruction was not used")
	}
	for _, q := range m.asked {
		if strings.Count(q, "\n") > 0 || len(q) > 300 {
			t.Errorf("the question carries more than an id: %q", q)
		}
	}
}

func TestAPassIsBounded(t *testing.T) {
	c := &console{
		disputes:  `[{"ID":"D1","Status":"INVESTIGATING"},{"ID":"D2","Status":"INVESTIGATING"},{"ID":"D3","Status":"INVESTIGATING"}]`,
		exception: `[]`, proposals: `[]`, pending: `[]`,
	}
	m := &asks{}
	items, err := (&Worker{Console: c, Caller: noTools{}, Model: m, Cfg: Config{MaxPerPass: 2}}).RunOnce(context.Background())
	if err != nil || len(items) != 2 || len(m.asked) != 2 {
		t.Fatalf("%d items, %d asks, %v", len(items), len(m.asked), err)
	}
}

func TestAnItemIsMarkedProposedOnlyIfAProposalIsNowWaiting(t *testing.T) {
	c := &console{
		disputes:  `[{"ID":"D1","Status":"INVESTIGATING"},{"ID":"D2","Status":"INVESTIGATING"}]`,
		exception: `[]`, proposals: `[]`,
		pending: `[{"ID":"P1","Kind":"dispute","SubjectID":"D1","Status":"PENDING"}]`,
	}
	items, err := (&Worker{Console: c, Caller: noTools{}, Model: &asks{}}).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, it := range items {
		got[it.ID] = it.Proposed
	}
	if !got["D1"] || got["D2"] {
		t.Fatalf("%v", got)
	}
}

func TestAFailingBackOfficeStopsThePassWithoutAskingTheModel(t *testing.T) {
	m := &asks{}
	w := &Worker{Console: failing{}, Caller: noTools{}, Model: m}
	if _, err := w.RunOnce(context.Background()); err == nil || len(m.asked) != 0 {
		t.Fatalf("%v %d", err, len(m.asked))
	}
}

type failing struct{}

func (failing) Get(context.Context, string, url.Values, any) error { return errors.New("down") }

func TestLoopRunsAgainAfterAFailedPassAndStops(t *testing.T) {
	var mu sync.Mutex
	passes, failed := 0, 0
	ctx, cancel := context.WithCancel(context.Background())
	w := &Worker{Console: failing{}, Caller: noTools{}, Model: &asks{}}
	done := make(chan struct{})
	go func() {
		w.Loop(ctx, 5*time.Millisecond, func(_ []Item, err error) {
			mu.Lock()
			passes++
			if err != nil {
				failed++
			}
			n := passes
			mu.Unlock()
			if n == 3 {
				cancel()
			}
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the loop did not stop")
	}
	if passes < 3 || failed != passes {
		t.Fatalf("passes %d failed %d", passes, failed)
	}
}

func TestAKilledAgentStopsThePassAndANewCallerIsAskedEveryPass(t *testing.T) {
	c := &console{disputes: `[{"ID":"D1","Status":"INVESTIGATING"}]`, exception: `[]`, proposals: `[]`, pending: `[]`}
	m := &asks{}
	asked, dead := 0, false
	w := &Worker{Console: c, Model: m, NewCaller: func(context.Context) (runtime.Caller, error) {
		asked++
		if dead {
			return nil, errors.New("policy: agents are switched off")
		}
		return noTools{}, nil
	}}
	if items, err := w.RunOnce(context.Background()); err != nil || len(items) != 1 {
		t.Fatalf("%v %v", items, err)
	}
	dead = true
	if _, err := w.RunOnce(context.Background()); err == nil || len(m.asked) != 1 {
		t.Fatalf("a killed agent still asked the model: %v, %d asks", err, len(m.asked))
	}
	if asked != 2 {
		t.Fatalf("NewCaller called %d times", asked)
	}
}

func TestTheIncidentWorkerLooksOnlyAtIncidentsAndUsesItsOwnInstruction(t *testing.T) {
	c := &console{
		disputes:  `[{"ID":"D1","Status":"INVESTIGATING"}]`,
		exception: `[{"ID":"E1","Status":"OPEN"}]`,
		proposals: `[{"ID":"P1","Kind":"incident","SubjectID":"INC-seen","Status":"PENDING"}]`,
		pending:   `[]`,
		incidents: `[{"ID":"INC-new","Status":"OPEN","OpenedAt":"` + due(1) + `"},{"ID":"INC-seen","Status":"OPEN","OpenedAt":"` + due(2) + `"},{"ID":"INC-done","Status":"RESOLVED"}]`,
	}
	m := &asks{}
	w := &Worker{Console: c, Caller: noTools{}, Model: m, Cfg: Config{Only: []string{KindIncident}}}
	items, err := w.RunOnce(context.Background())
	if err != nil || len(items) != 1 || items[0].Kind != "incident" || items[0].ID != "INC-new" {
		t.Fatalf("%+v %v", items, err)
	}
	if m.system != SRESystem {
		t.Fatal("the incident worker did not use its own instruction")
	}
	// The default worker (disputes and exceptions) never looks at incidents.
	m2 := &asks{}
	items, _ = (&Worker{Console: c, Caller: noTools{}, Model: m2}).RunOnce(context.Background())
	for _, it := range items {
		if it.Kind == "incident" {
			t.Fatal("the default worker took an incident")
		}
	}
	if m2.system != System {
		t.Fatal("wrong instruction")
	}
}

func TestTheOnboardingWorkerLeavesRequestsAlonethatArePassedOverOrWaitingForPeople(t *testing.T) {
	at := func(min int) string {
		return `{"At":"` + time.Date(2026, 10, 21, 12, min, 0, 0, time.UTC).Format(time.RFC3339) + `"}`
	}
	c := &console{
		disputes: `[]`, exception: `[]`, proposals: `[]`, pending: `[]`,
		onboarding: `[
		  {"ID":"ONB-new","Status":"SUBMITTED","Attempts":[]},
		  {"ID":"ONB-retry","Status":"NEEDS_WORK","Attempts":[` + at(0) + `]},
		  {"ID":"ONB-cooling","Status":"NEEDS_WORK","Attempts":[` + at(50) + `]},
		  {"ID":"ONB-giveup","Status":"NEEDS_WORK","Attempts":[` + at(0) + `,` + at(1) + `,` + at(2) + `,` + at(3) + `]},
		  {"ID":"ONB-ready","Status":"READY","Attempts":[` + at(0) + `]},
		  {"ID":"ONB-done","Status":"APPROVED","Attempts":[` + at(0) + `]},
		  {"ID":"ONB-no","Status":"REJECTED","Attempts":[]}]`,
	}
	m := &asks{}
	now := time.Date(2026, 10, 21, 13, 0, 0, 0, time.UTC)
	w := &Worker{Console: c, Caller: noTools{}, Model: m, Now: func() time.Time { return now }, Cfg: Config{Only: []string{KindOnboarding}, OnboardingAttempts: 4, OnboardingCooldown: 20 * time.Minute}}
	items, err := w.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	// New and the one whose last attempt is old enough. The cooling one, the one
	// at its attempt limit, and the ones waiting for or past people are left alone.
	if strings.Join(ids, ",") != "ONB-new,ONB-retry" {
		t.Fatalf("%v", ids)
	}
	if m.system != OnboardingSystem {
		t.Fatal("the onboarding worker did not use its own instruction")
	}
	for _, q := range m.asked {
		if strings.Contains(q, "evil") || len(q) > 400 {
			t.Errorf("the question carries more than an id: %q", q)
		}
	}
}
