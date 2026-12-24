package ops

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/runbook"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var t0 = time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)

type quietReporter struct{}

func (quietReporter) Report(context.Context, string, time.Time, time.Time) ([]reconciliation.BankEntry, error) {
	return nil, nil
}

type countResumer struct{ n int }

func (c *countResumer) Resume(context.Context, string) error { c.n++; return nil }

type fakeProber map[string]bool

func (f fakeProber) Probe(context.Context) map[string]bool { return f }

var seq int64

func addTxn(p *reconciliation.Projection, id string, st openupiv1.TxnState, at time.Time) {
	seq++ // the projection keeps only the newest event for a payment
	b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: id, Seq: seq, To: st, At: timestamppb.New(at), RemitterBank: "A", BeneficiaryBank: "B",
		Amount: &openupiv1.Amount{MinorUnits: 100, Currency: "INR"}})
	p.Handle(context.Background(), eventbus.Message{Value: b})
}

func TestTheCollectorCountsOnlyPaymentsStuckLongEnough(t *testing.T) {
	proj := reconciliation.NewProjection()
	exc := reconciliation.NewMemoryStore()
	addTxn(proj, "old1", openupiv1.TxnState_TXN_STATE_DEEMED, t0.Add(-time.Hour))
	addTxn(proj, "old2", openupiv1.TxnState_TXN_STATE_DEEMED, t0.Add(-30*time.Minute))
	addTxn(proj, "fresh", openupiv1.TxnState_TXN_STATE_DEEMED, t0.Add(-time.Minute))
	addTxn(proj, "done", openupiv1.TxnState_TXN_STATE_SUCCESS, t0.Add(-time.Hour))
	exc.Upsert(context.Background(), reconciliation.Exception{ID: "x1", TxnID: "old1", Kind: reconciliation.KindDeemed, OpenedAt: t0})
	exc.Upsert(context.Background(), reconciliation.Exception{ID: "x2", TxnID: "old2", Kind: reconciliation.KindDeemed, OpenedAt: t0})
	exc.Resolve(context.Background(), "x2", "done", t0)
	c := &Collector{Proj: proj, Exceptions: exc, NotifyDead: func() int { return 3 }, Prober: fakeProber{"bank-a": true, "bank-b": false},
		DeemedAfter: 10 * time.Minute, Now: func() time.Time { return t0 }}
	s, err := c.Snapshot(context.Background())
	if err != nil || s.DeemedStuck != 2 || s.OpenExceptions != 1 || s.NotifyDead != 3 || s.Health["bank-b"] || !s.Health["bank-a"] {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestHTTPProberReportsHealthyUnhealthyAndUnreachable(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer ok.Close()
	defer bad.Close()
	p := HTTPProber{Targets: map[string]string{"up": ok.URL, "sick": bad.URL, "gone": "http://127.0.0.1:1/healthz"}, Client: &http.Client{Timeout: time.Second}}
	got := p.Probe(context.Background())
	if !got["up"] || got["sick"] || got["gone"] || len(got) != 3 {
		t.Fatalf("%v", got)
	}
	if strings.Join(SortedNames(got), ",") != "gone,sick,up" {
		t.Fatal("SortedNames")
	}
}

func TestKubectlRunsOnlyTheTwoRolloutCommandsOnAPlainName(t *testing.T) {
	var calls [][]string
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		return nil, nil
	}
	k := Kubectl{Namespace: "openupi", Context: "k3d-test", Wait: 90 * time.Second, Run: run}
	msg, err := k.Restart(context.Background(), "bank-b")
	if err != nil || !strings.Contains(msg, "bank-b") || len(calls) != 2 {
		t.Fatalf("%q %v %v", msg, err, calls)
	}
	want := []string{"kubectl --context k3d-test -n openupi rollout restart deployment/bank-b", "kubectl --context k3d-test -n openupi rollout status deployment/bank-b --timeout=90s"}
	for i, c := range calls {
		if strings.Join(c, " ") != want[i] {
			t.Errorf("call %d: %s", i, strings.Join(c, " "))
		}
	}
	calls = nil
	for _, bad := range []string{"", "bank-b; rm -rf /", "../x", "Bank", "a b", "-n", "deployment/x", strings.Repeat("a", 70)} {
		if _, err := k.Restart(context.Background(), bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("a bad name reached kubectl: %v", calls)
	}
	if _, err := (Kubectl{Run: run}).Restart(context.Background(), "bank-b"); err == nil {
		t.Fatal("no namespace accepted")
	}
	// Failures say which step failed, briefly.
	fail := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[len(args)-1] == "deployment/bank-b" && args[len(args)-2] == "restart" {
			return []byte("Error from server (Forbidden)\nmore\nlines"), errors.New("exit 1")
		}
		return nil, nil
	}
	if _, err := (Kubectl{Namespace: "n", Run: fail}).Restart(context.Background(), "bank-b"); err == nil || !strings.Contains(err.Error(), "Forbidden") || strings.Contains(err.Error(), "lines") {
		t.Fatalf("%v", err)
	}
	slow := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[2] == "rollout" && args[3] == "status" {
			return []byte("timed out waiting"), errors.New("exit 1")
		}
		return nil, nil
	}
	if _, err := (Kubectl{Namespace: "n", Run: slow}).Restart(context.Background(), "bank-b"); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("%v", err)
	}
}

type fakeRestarter struct {
	names []string
	err   error
}

func (f *fakeRestarter) Restart(_ context.Context, w string) (string, error) {
	f.names = append(f.names, w)
	return w + " restarted", f.err
}

const cat = `{"version":1,"restartable":["bank-b"],"runbooks":[
 {"id":"RB-DEEMED","title":"d","appliesTo":["DEEMED_BACKLOG"],"steps":[{"op":"reconcile"},{"op":"auto_resolve_exceptions"},{"op":"verify_signal"}]},
 {"id":"RB-BANK","title":"b","appliesTo":["SERVICE_DOWN"],"subjects":["bank-b"],"approvals":2,"steps":[{"op":"note","params":{"text":"restarting bank-b"}},{"op":"restart_workload","params":{"workload":"bank-b"}},{"op":"verify_signal"},{"op":"escalate","params":{"to":"oncall"}}]}
]}`

type rig struct {
	r      *Runner
	proj   *reconciliation.Projection
	exc    *reconciliation.MemoryStore
	incs   *incident.Memory
	mon    *incident.Monitor
	probe  fakeProber
	resume *countResumer
	rest   *fakeRestarter
	now    time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	g := &rig{proj: reconciliation.NewProjection(), exc: reconciliation.NewMemoryStore(), incs: incident.NewMemory(), probe: fakeProber{"bank-b": true},
		resume: &countResumer{}, rest: &fakeRestarter{}, now: t0}
	clock := func() time.Time { return g.now }
	c, err := runbook.Parse([]byte(cat), incident.Kinds())
	if err != nil {
		t.Fatal(err)
	}
	g.mon = incident.NewMonitor(incident.Config{DeemedMin: 2, ClearAfter: 1}, g.incs, clock)
	col := &Collector{Proj: g.proj, Exceptions: g.exc, Prober: g.probe, DeemedAfter: 10 * time.Minute, Now: clock}
	g.r = &Runner{
		Recon:     reconciliation.New(reconciliation.Config{Banks: []string{"A", "B"}}, g.proj, quietReporter{}, g.exc, g.resume, clock),
		Incidents: incident.NewService(g.incs, clock), Monitor: g.mon, Collector: col, Restarter: g.rest, Catalogue: c, Now: clock,
	}
	return g
}

func (g *rig) open(t *testing.T, snap incident.Snapshot) incident.Incident {
	t.Helper()
	o, err := g.mon.Check(context.Background(), snap)
	if err != nil || len(o) != 1 {
		t.Fatalf("%v %v", o, err)
	}
	return o[0]
}

func TestARunbookRunsItsStepsAndWritesTheTimeline(t *testing.T) {
	g := newRig(t)
	ctx := context.Background()
	// Two payments stuck in DEEMED: the monitor opens an incident.
	addTxn(g.proj, "a", openupiv1.TxnState_TXN_STATE_DEEMED, t0.Add(-time.Hour))
	addTxn(g.proj, "b", openupiv1.TxnState_TXN_STATE_DEEMED, t0.Add(-time.Hour))
	inc := g.open(t, incident.Snapshot{DeemedStuck: 2})
	rb, _ := g.r.Catalogue.Get("RB-DEEMED")

	// The reconcile step finds the DEEMED payments; the verify step still sees them stuck, so it stops.
	summary, ok, err := g.r.RunRunbook(ctx, inc.ID, rb, []string{"asha"})
	if err != nil || ok || !strings.Contains(summary, "stopped") || !strings.Contains(summary, "still present") {
		t.Fatalf("%q %v %v", summary, ok, err)
	}
	got, _ := g.r.Incidents.Get(ctx, inc.ID)
	var tl []string
	for _, e := range got.Timeline {
		tl = append(tl, e.By+": "+e.What)
	}
	joined := strings.Join(tl, "\n")
	if !strings.Contains(joined, "runbook: starting RB-DEEMED, approved by asha") || !strings.Contains(joined, "runbook: RB-DEEMED stopped") {
		t.Fatalf("%s", joined)
	}

	// The payments resolve; now the same runbook verifies clear and completes.
	for _, id := range []string{"a", "b"} {
		addTxn(g.proj, id, openupiv1.TxnState_TXN_STATE_SUCCESS, t0)
	}
	g.now = t0.Add(time.Minute)
	summary, ok, err = g.r.RunRunbook(ctx, inc.ID, rb, []string{"asha"})
	if err != nil || !ok || !strings.Contains(summary, "completed") {
		t.Fatalf("%q %v %v", summary, ok, err)
	}
}

func TestARestartRunbookRestartsOnlyWhatItNamesAndEscalatesAfterVerifying(t *testing.T) {
	g := newRig(t)
	ctx := context.Background()
	g.probe["bank-b"] = false
	inc := g.open(t, incident.Snapshot{Health: map[string]bool{"bank-b": false}})
	rb, _ := g.r.Catalogue.Get("RB-BANK")

	// The restart brings the service back (the fake flips the probe), so verify passes.
	g.rest.err = nil
	flip := &flipRestarter{g: g}
	g.r.Restarter = flip
	summary, ok, err := g.r.RunRunbook(ctx, inc.ID, rb, []string{"asha", "ravi"})
	if err != nil || !ok || len(flip.names) != 1 || flip.names[0] != "bank-b" {
		t.Fatalf("%q %v %v %v", summary, ok, err, flip.names)
	}
	got, _ := g.r.Incidents.Get(ctx, inc.ID)
	if !got.Escalated || got.EscalatedTo != "oncall" || !strings.Contains(got.Timeline[1].What, "asha and ravi") {
		t.Fatalf("%+v", got)
	}

	// If the service does not come back, verify stops the run before escalation, and says so.
	g2 := newRig(t)
	g2.probe["bank-b"] = false
	inc2 := g2.open(t, incident.Snapshot{Health: map[string]bool{"bank-b": false}})
	summary, ok, _ = g2.r.RunRunbook(ctx, inc2.ID, rb, []string{"asha", "ravi"})
	if ok || !strings.Contains(summary, "still present") {
		t.Fatalf("%q %v", summary, ok)
	}
	if got, _ := g2.r.Incidents.Get(ctx, inc2.ID); got.Escalated {
		t.Fatal("escalated although the service is still down")
	}

	// A restart that is not configured, or that fails, stops the run with the reason.
	g3 := newRig(t)
	g3.probe["bank-b"] = false
	inc3 := g3.open(t, incident.Snapshot{Health: map[string]bool{"bank-b": false}})
	g3.r.Restarter = nil
	if summary, ok, _ := g3.r.RunRunbook(ctx, inc3.ID, rb, []string{"a", "b"}); ok || !strings.Contains(summary, "not configured") {
		t.Fatalf("%q %v", summary, ok)
	}
	g3.r.Restarter = &fakeRestarter{err: errors.New("forbidden")}
	if summary, ok, _ := g3.r.RunRunbook(ctx, inc3.ID, rb, []string{"a", "b"}); ok || !strings.Contains(summary, "forbidden") {
		t.Fatalf("%q %v", summary, ok)
	}
}

type flipRestarter struct {
	g     *rig
	names []string
}

func (f *flipRestarter) Restart(_ context.Context, w string) (string, error) {
	f.names = append(f.names, w)
	f.g.probe[w] = true
	return w + " restarted", nil
}

func TestARunbookWillNotRunForAResolvedOrUnknownIncident(t *testing.T) {
	g := newRig(t)
	ctx := context.Background()
	inc := g.open(t, incident.Snapshot{NotifyDead: 0, DeemedStuck: 2})
	g.mon.Check(ctx, incident.Snapshot{}) // ClearAfter 1: resolves
	rb, _ := g.r.Catalogue.Get("RB-DEEMED")
	if _, _, err := g.r.RunRunbook(ctx, inc.ID, rb, []string{"asha"}); !errors.Is(err, incident.ErrClosed) {
		t.Fatalf("%v", err)
	}
	if _, _, err := g.r.RunRunbook(ctx, "INC-none", rb, []string{"asha"}); !errors.Is(err, incident.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestTheLoopMeasuresAndOpensIncidentsAndStops(t *testing.T) {
	g := newRig(t)
	g.probe["bank-b"] = false
	col := g.r.Collector
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	n := 0
	go func() {
		Loop(ctx, 5*time.Millisecond, col, g.mon, func(opened []incident.Incident, err error) {
			n++
			if err != nil {
				t.Error(err)
			}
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
	if open, _ := g.incs.List(ctx, incident.StatusOpen); len(open) != 1 || open[0].Kind != incident.KindServiceDown {
		t.Fatalf("%+v", open)
	}
}

func TestTheRunnerRefusesAnImplausibleWorkloadEvenIfTheCatalogueWasBypassed(t *testing.T) {
	g := newRig(t)
	e := &runEnv{r: g.r}
	if _, err := e.Restart(context.Background(), "bank-b; reboot"); err == nil || len(g.rest.names) != 0 {
		t.Fatalf("%v %v", err, g.rest.names)
	}
}
