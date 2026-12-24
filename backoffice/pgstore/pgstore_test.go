package pgstore_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/autonomy"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/onboarding"
	"github.com/ayushks1ngh/npci/backoffice/pgstore"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Needs a database: OPENUPI_TEST_PG=postgres://user:pass@host:5432/db go test ./pgstore
// `make test-pg-backoffice` starts one in Docker.
func open(t *testing.T) *pgstore.DB {
	t.Helper()
	url := os.Getenv("OPENUPI_TEST_PG")
	if url == "" {
		t.Skip("OPENUPI_TEST_PG is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := pgstore.New(pool)
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE settlement_entry, settlement_adjustment, settlement_cycle, recon_exception, dispute, proposal, incident, onboarding, autonomy_state, autonomy_event, autonomy_eval, autonomy_action, txn_event, notify_pending`); err != nil {
		t.Fatal(err)
	}
	return db
}

// ts is a time Postgres stores without loss.
func ts(sec int) time.Time { return time.Unix(1_700_000_000+int64(sec), 0).UTC() }

func TestMigrateIsRepeatable(t *testing.T) {
	db := open(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSettlement(t *testing.T) {
	ctx := context.Background()
	s := open(t).Settlement()

	e := settlement.Entry{TxnID: "t1", CycleID: "c1", Remitter: "a", Beneficiary: "b", Amount: 100, At: ts(1)}
	if ok, err := s.Record(ctx, e); err != nil || !ok {
		t.Fatalf("first record: %v %v", ok, err)
	}
	if ok, err := s.Record(ctx, e); err != nil || ok {
		t.Fatalf("duplicate record should report false: %v %v", ok, err)
	}
	adj := settlement.Adjustment{ID: "adj1", CycleID: "c1", From: "b", To: "a", Amount: 40, Reference: "d1", At: ts(2)}
	if ok, _ := s.RecordAdjustment(ctx, adj); !ok {
		t.Fatal("adjustment not recorded")
	}
	if ok, _ := s.RecordAdjustment(ctx, adj); ok {
		t.Fatal("duplicate adjustment recorded")
	}
	s.Record(ctx, settlement.Entry{TxnID: "t2", CycleID: "c2", Remitter: "a", Beneficiary: "b", Amount: 5, At: ts(3)})
	if got, ok, err := s.Lookup(ctx, "t2"); err != nil || !ok || got.CycleID != "c2" || got.Amount != 5 || got.Beneficiary != "b" {
		t.Fatalf("lookup of a recorded payment: %+v %v %v", got, ok, err)
	}
	if _, ok, err := s.Lookup(ctx, "nope"); err != nil || ok {
		t.Fatalf("lookup of an unknown payment: %v %v", ok, err)
	}

	open1, _ := s.Open(ctx)
	if len(open1) != 2 || open1[0] != "c1" || open1[1] != "c2" {
		t.Fatalf("open = %v", open1)
	}
	es, as, err := s.Contents(ctx, "c1")
	if err != nil || len(es) != 1 || len(as) != 1 {
		t.Fatalf("contents: %v %v %v", es, as, err)
	}
	if !es[0].At.Equal(e.At) || !as[0].At.Equal(adj.At) {
		t.Fatalf("times changed: %v %v", es[0].At, as[0].At)
	}
	es[0].At, as[0].At = e.At, adj.At
	if es[0] != e || as[0] != adj {
		t.Fatalf("contents: %v %v %v", es, as, err)
	}

	// A close computed from stale contents is refused, and the cycle stays open.
	stale := settlement.Result{CycleID: "c1", Start: ts(0), End: ts(100), Positions: map[string]int64{}, FileKey: "k", FileSHA: "sha", ClosedAt: ts(101)}
	if _, err := s.Close(ctx, stale, 0, 1); !errors.Is(err, settlement.ErrCycleChanged) {
		t.Fatalf("stale close: %v", err)
	}
	if closed, _ := s.IsClosed(ctx, "c1"); closed {
		t.Fatal("a refused close closed the cycle")
	}

	r := settlement.Result{CycleID: "c1", Start: ts(0), End: ts(100), Positions: map[string]int64{"a": -60, "b": 60},
		TxnCount: 1, Gross: 100, FileKey: "k", FileSHA: "sha", ClosedAt: ts(101)}
	got, err := s.Close(ctx, r, 1, 1)
	if err != nil || got.CycleID != "c1" {
		t.Fatalf("close: %v %v", got, err)
	}
	// A second close returns the stored result, not the new one.
	other := r
	other.Gross = 999
	got, _ = s.Close(ctx, other, 1, 1)
	if got.Gross != 100 || got.Positions["a"] != -60 || got.Positions["b"] != 60 {
		t.Fatalf("second close changed the result: %+v", got)
	}
	if closed, _ := s.IsClosed(ctx, "c1"); !closed {
		t.Fatal("c1 should be closed")
	}
	// Nothing can be recorded into a closed cycle.
	if _, err := s.Record(ctx, settlement.Entry{TxnID: "late", CycleID: "c1", Remitter: "a", Beneficiary: "b", Amount: 1, At: ts(102)}); !errors.Is(err, settlement.ErrCycleClosed) {
		t.Fatalf("record into a closed cycle: %v", err)
	}
	if _, err := s.RecordAdjustment(ctx, settlement.Adjustment{ID: "late", CycleID: "c1", From: "a", To: "b", Amount: 1, At: ts(102)}); !errors.Is(err, settlement.ErrCycleClosed) {
		t.Fatalf("adjustment into a closed cycle: %v", err)
	}
	if open2, _ := s.Open(ctx); len(open2) != 1 || open2[0] != "c2" {
		t.Fatalf("open after close = %v", open2)
	}
	if res, ok, _ := s.Closed(ctx, "c1"); !ok || res.FileSHA != "sha" || !res.Start.Equal(ts(0)) {
		t.Fatalf("closed = %+v %v", res, ok)
	}
	if _, ok, _ := s.Closed(ctx, "nope"); ok {
		t.Fatal("unknown cycle reported closed")
	}
	list, _ := s.ClosedCycles(ctx, 10)
	if len(list) != 1 {
		t.Fatalf("closed cycles = %d", len(list))
	}
}

func TestExceptions(t *testing.T) {
	ctx := context.Background()
	s := open(t).Exceptions()

	e := reconciliation.Exception{ID: "x1", TxnID: "t1", Kind: reconciliation.KindMissingCredit, Bank: "b",
		Detail: "d", Amount: 10, Action: reconciliation.ActionInvestigate, OpenedAt: ts(1)}
	if err := s.Upsert(ctx, e); err != nil {
		t.Fatal(err)
	}
	// Refreshing an open exception keeps its original opened time.
	later := e
	later.Detail, later.OpenedAt = "newer", ts(50)
	s.Upsert(ctx, later)
	got, ok, _ := s.Get(ctx, "x1")
	if !ok || got.Detail != "newer" || !got.OpenedAt.Equal(ts(1)) || got.Status != reconciliation.StatusOpen {
		t.Fatalf("after refresh: %+v", got)
	}

	if err := s.Resolve(ctx, "x1", "fixed", ts(60)); err != nil {
		t.Fatal(err)
	}
	got, _, _ = s.Get(ctx, "x1")
	if got.Status != reconciliation.StatusResolved || got.Note != "fixed" || !got.ResolvedAt.Equal(ts(60)) {
		t.Fatalf("after resolve: %+v", got)
	}
	if err := s.Resolve(ctx, "missing", "n", ts(1)); err != nil {
		t.Fatalf("resolving an unknown id should not fail: %v", err)
	}

	// Found again after resolution: reopened with the new opened time.
	again := e
	again.OpenedAt = ts(100)
	s.Upsert(ctx, again)
	got, _, _ = s.Get(ctx, "x1")
	if got.Status != reconciliation.StatusOpen || got.Note != "" || !got.ResolvedAt.IsZero() || !got.OpenedAt.Equal(ts(100)) {
		t.Fatalf("after reopen: %+v", got)
	}

	s.Upsert(ctx, reconciliation.Exception{ID: "x2", TxnID: "t2", Kind: reconciliation.KindStuck, Action: reconciliation.ActionResume, OpenedAt: ts(200)})
	s.Resolve(ctx, "x2", "", ts(201))
	all, _ := s.List(ctx, "")
	if len(all) != 2 || all[0].ID != "x2" {
		t.Fatalf("list all (newest first) = %+v", all)
	}
	if open, _ := s.List(ctx, reconciliation.StatusOpen); len(open) != 1 || open[0].ID != "x1" {
		t.Fatalf("list open = %+v", open)
	}
	if _, ok, _ := s.Get(ctx, "none"); ok {
		t.Fatal("unknown id found")
	}
}

func newDispute(id, txn string, reason dispute.Reason, at int) dispute.Dispute {
	return dispute.Dispute{ID: id, TxnID: txn, Reason: reason, RaisedBy: "maker", Note: "n", Amount: 250,
		Remitter: "a", Beneficiary: "b", Status: dispute.StatusOpen, OpenedAt: ts(at), DueAt: ts(at + 3600),
		History: []dispute.Entry{{At: ts(at), By: "maker", What: "raised"}}}
}

func TestDisputes(t *testing.T) {
	ctx := context.Background()
	s := open(t).Disputes()

	d := newDispute("d1", "t1", dispute.ReasonDebitedNotCredited, 1)
	got, created, err := s.Create(ctx, d)
	if err != nil || !created || got.ID != "d1" {
		t.Fatalf("create: %+v %v %v", got, created, err)
	}
	// Same transaction and reason while open returns the existing dispute.
	dup, created, err := s.Create(ctx, newDispute("d2", "t1", dispute.ReasonDebitedNotCredited, 2))
	if err != nil || created || dup.ID != "d1" {
		t.Fatalf("duplicate: %+v %v %v", dup, created, err)
	}
	// A different reason is a different dispute.
	if _, created, _ := s.Create(ctx, newDispute("d3", "t1", dispute.ReasonWrongAmount, 3)); !created {
		t.Fatal("different reason should create")
	}

	// Save round-trips the recommendation and the history.
	d.Status = dispute.StatusUpheld
	d.Remedy = dispute.RemedySettlement
	d.Escalated = true
	d.Recommendation = &dispute.Recommendation{Outcome: dispute.OutcomeUphold, Remedy: dispute.RemedySettlement,
		Reason: "bank has no credit", Evidence: []string{"x1", "x2"}}
	d.History = append(d.History, dispute.Entry{At: ts(5), By: "checker", What: "upheld"})
	if err := s.Save(ctx, d); err != nil {
		t.Fatal(err)
	}
	got, err = s.Get(ctx, "d1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != dispute.StatusUpheld || got.Remedy != dispute.RemedySettlement || !got.Escalated ||
		got.Recommendation == nil || got.Recommendation.Outcome != dispute.OutcomeUphold || len(got.Recommendation.Evidence) != 2 ||
		len(got.History) != 2 || got.History[1].By != "checker" || !got.History[1].At.Equal(ts(5)) {
		t.Fatalf("after save: %+v", got)
	}
	if first, _ := s.Get(ctx, "d3"); first.Recommendation != nil {
		t.Fatalf("a dispute without a recommendation came back with one: %+v", first.Recommendation)
	}

	// Once terminal, the same transaction and reason may be raised again.
	d.Status = dispute.StatusRefunded
	s.Save(ctx, d)
	if _, created, _ := s.Create(ctx, newDispute("d4", "t1", dispute.ReasonDebitedNotCredited, 6)); !created {
		t.Fatal("a closed dispute should not block a new one")
	}

	if _, err := s.Get(ctx, "nope"); !errors.Is(err, dispute.ErrNotFound) {
		t.Fatalf("get unknown: %v", err)
	}
	if err := s.Save(ctx, newDispute("nope", "t9", dispute.ReasonOther, 1)); !errors.Is(err, dispute.ErrNotFound) {
		t.Fatalf("save unknown: %v", err)
	}

	all, _ := s.List(ctx, "")
	if len(all) != 3 || all[0].ID != "d4" {
		t.Fatalf("list (newest first) = %d, first %s", len(all), all[0].ID)
	}
	if open, _ := s.List(ctx, dispute.StatusOpen); len(open) != 2 {
		t.Fatalf("open = %d", len(open))
	}
}

func TestConcurrentCreateMakesOneDispute(t *testing.T) {
	ctx := context.Background()
	s := open(t).Disputes()
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
	)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, ok, err := s.Create(ctx, newDispute("d"+string(rune('a'+i)), "t1", dispute.ReasonDuplicate, i))
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				created++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if created != 1 {
		t.Fatalf("%d disputes created for one transaction and reason, want 1", created)
	}
}

func TestProposals(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	st := db.Proposals()
	mk := func(id, subject string, status proposal.Status) proposal.Proposal {
		return proposal.Proposal{ID: id, Kind: proposal.SubjectDispute, SubjectID: subject, Action: proposal.ActionDecideReject,
			Rationale: "because", ProposedBy: "agent:a", ProposedAt: ts(0), ExpiresAt: ts(3600), Basis: "INVESTIGATING|REJECT/",
			Rules: proposal.AgreementAgrees, Status: status}
	}
	p, created, err := st.Create(ctx, mk("P1", "D1", proposal.StatusPending))
	if err != nil || !created {
		t.Fatalf("%+v %v %v", p, created, err)
	}
	// One waiting proposal per subject, decided by the database.
	got, created, err := st.Create(ctx, mk("P2", "D1", proposal.StatusPending))
	if err != nil || created || got.ID != "P1" {
		t.Fatalf("second create: %+v %v %v", got, created, err)
	}
	// Different subject is fine; a non-pending one does not block.
	if _, created, err := st.Create(ctx, mk("P3", "D2", proposal.StatusPending)); err != nil || !created {
		t.Fatal(created, err)
	}
	back, err := st.Get(ctx, "P1")
	if err != nil || back.Rules != proposal.AgreementAgrees || !back.ProposedAt.Equal(ts(0)) || !back.DecidedAt.IsZero() {
		t.Fatalf("%+v %v", back, err)
	}
	if _, err := st.Get(ctx, "nope"); !errors.Is(err, proposal.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	// Swap is a compare-and-set.
	claim := back
	claim.Status, claim.DecidedBy, claim.DecidedAt = proposal.StatusApplying, "asha", ts(5)
	if ok, err := st.Swap(ctx, claim, proposal.StatusPending); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if ok, err := st.Swap(ctx, claim, proposal.StatusPending); err != nil || ok {
		t.Fatalf("a second claim must lose: %v %v", ok, err)
	}
	// Even from the right status, a write made from an old read loses.
	stale := claim
	stale.Status = proposal.StatusApproved
	if ok, _ := st.Swap(ctx, stale, proposal.StatusApplying); ok {
		t.Fatal("a stale version wrote")
	}
	if _, err := st.Swap(ctx, mk("nope", "D9", proposal.StatusApproved), proposal.StatusPending); !errors.Is(err, proposal.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	done := claim
	done.Version++ // the claim moved it on
	done.Status, done.Result, done.Approvals = proposal.StatusApproved, "dispute is now REFUNDED", []string{"asha", "ravi"}
	if ok, _ := st.Swap(ctx, done, proposal.StatusApplying); !ok {
		t.Fatal("finish failed")
	}
	// Once decided, the subject may have a new proposal.
	if _, created, err := st.Create(ctx, mk("P4", "D1", proposal.StatusPending)); err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	if l, _ := st.List(ctx, proposal.StatusApproved); len(l) != 1 || l[0].DecidedBy != "asha" || !l[0].DecidedAt.Equal(ts(5)) ||
		len(l[0].Approvals) != 2 || l[0].Version != 2 || l[0].Required != 1 {
		t.Fatalf("%+v", l)
	}
	if l, _ := st.List(ctx, ""); len(l) != 3 {
		t.Fatalf("%d", len(l))
	}
	if n, _ := st.CountBy(ctx, "agent:a", ts(-10)); n != 3 {
		t.Fatalf("count %d", n)
	}
	if n, _ := st.CountBy(ctx, "agent:a", ts(10)); n != 0 {
		t.Fatalf("count %d", n)
	}
}

func TestConcurrentProposalsForOneSubjectMakeOne(t *testing.T) {
	db := open(t)
	st := db.Proposals()
	var wg sync.WaitGroup
	var mu sync.Mutex
	created := 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := proposal.Proposal{ID: "PC" + string(rune('a'+i)), Kind: proposal.SubjectException, SubjectID: "E1", Action: proposal.ActionAdvise,
				Advice: proposal.AdviceWait, Rationale: "x", ProposedBy: "agent:a", ProposedAt: ts(0), ExpiresAt: ts(60), Basis: "b",
				Rules: proposal.AgreementNone, Status: proposal.StatusPending}
			if _, c, err := st.Create(context.Background(), p); err != nil {
				t.Error(err)
			} else if c {
				mu.Lock()
				created++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if created != 1 {
		t.Fatalf("%d proposals were created for one subject", created)
	}
}

func TestRunbookProposalFieldsRoundTrip(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	st := db.Proposals()
	p := proposal.Proposal{ID: "PR1", Kind: proposal.SubjectIncident, SubjectID: "INC-1", Action: proposal.ActionRunRunbook, Runbook: "RB-RESTART-BANK",
		Required: 2, Rationale: "x", ProposedBy: "agent:sre", ProposedAt: ts(0), ExpiresAt: ts(60), Basis: "OPEN|SERVICE_DOWN|bank-b",
		Rules: proposal.AgreementNone, Status: proposal.StatusPending}
	if _, created, err := st.Create(ctx, p); err != nil || !created {
		t.Fatal(created, err)
	}
	got, _ := st.Get(ctx, "PR1")
	if got.Runbook != "RB-RESTART-BANK" || got.Required != 2 || got.Version != 0 || got.Approvals != nil && len(got.Approvals) != 0 {
		t.Fatalf("%+v", got)
	}
	first := got
	first.Approvals, first.DecidedBy = []string{"asha"}, "asha"
	if ok, _ := st.Swap(ctx, first, proposal.StatusPending); !ok {
		t.Fatal("first approval")
	}
	// A second approver who read the proposal before the first wrote loses and must look again.
	second := got
	second.Approvals, second.DecidedBy = []string{"ravi"}, "ravi"
	if ok, _ := st.Swap(ctx, second, proposal.StatusPending); ok {
		t.Fatal("a second approver overwrote the first")
	}
	now, _ := st.Get(ctx, "PR1")
	if len(now.Approvals) != 1 || now.Approvals[0] != "asha" || now.Version != 1 {
		t.Fatalf("%+v", now)
	}
}

func TestRiskProposalPayloadAndEvidenceRoundTrip(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	st := db.Proposals()
	p := proposal.Proposal{ID: "PK1", Kind: proposal.SubjectRisk, SubjectID: proposal.RiskSubject, Action: proposal.ActionPublishRiskRules, Required: 2,
		Payload: `{"version":4,"rules":[]}`, Evidence: `{"Replayed":505}`, Rationale: "x", ProposedBy: "agent:r", ProposedAt: ts(0), ExpiresAt: ts(60),
		Basis: "version=3", Rules: proposal.AgreementNone, Status: proposal.StatusPending}
	if _, created, err := st.Create(ctx, p); err != nil || !created {
		t.Fatal(created, err)
	}
	got, err := st.Get(ctx, "PK1")
	if err != nil || got.Payload != p.Payload || got.Evidence != p.Evidence || got.Required != 2 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestIncidents(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	st := db.Incidents()
	mk := func(id string, k incident.Kind, subj string) incident.Incident {
		return incident.Incident{ID: id, Kind: k, Subject: subj, Severity: incident.SevMajor, Summary: "s", Signals: map[string]string{"n": "1"},
			Status: incident.StatusOpen, OpenedAt: ts(0), Timeline: []incident.Entry{{At: ts(0), By: "monitor", What: "opened"}}}
	}
	i, created, err := st.Open(ctx, mk("I1", incident.KindServiceDown, "bank-b"))
	if err != nil || !created {
		t.Fatalf("%+v %v %v", i, created, err)
	}
	got, created, err := st.Open(ctx, mk("I2", incident.KindServiceDown, "bank-b"))
	if err != nil || created || got.ID != "I1" {
		t.Fatalf("one open incident per kind and subject: %+v %v %v", got, created, err)
	}
	if _, created, _ := st.Open(ctx, mk("I3", incident.KindServiceDown, "bank-a")); !created {
		t.Fatal("a different subject is a different incident")
	}
	back, err := st.Get(ctx, "I1")
	if err != nil || back.Signals["n"] != "1" || len(back.Timeline) != 1 || !back.OpenedAt.Equal(ts(0)) || !back.ResolvedAt.IsZero() {
		t.Fatalf("%+v %v", back, err)
	}
	back.Status, back.ResolvedAt, back.Escalated, back.EscalatedTo = incident.StatusResolved, ts(9), true, "oncall"
	back.Timeline = append(back.Timeline, incident.Entry{At: ts(9), By: "monitor", What: "resolved"})
	if err := st.Save(ctx, back); err != nil {
		t.Fatal(err)
	}
	// Once resolved, a new one may open for the same kind and subject.
	if _, created, err := st.Open(ctx, mk("I4", incident.KindServiceDown, "bank-b")); err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	if err := st.Save(ctx, mk("none", incident.KindServiceDown, "x")); !errors.Is(err, incident.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if _, err := st.Get(ctx, "none"); !errors.Is(err, incident.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if l, _ := st.List(ctx, incident.StatusOpen); len(l) != 2 {
		t.Fatalf("%d open", len(l))
	}
	r, _ := st.Get(ctx, "I1")
	if r.Status != incident.StatusResolved || !r.Escalated || r.EscalatedTo != "oncall" || len(r.Timeline) != 2 || !r.ResolvedAt.Equal(ts(9)) {
		t.Fatalf("%+v", r)
	}
}

func TestOnboarding(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	st := db.Onboarding()
	mk := func(id, bankID string) onboarding.Request {
		return onboarding.Request{ID: id, BankID: bankID, Name: "Bank", SandboxURL: "https://s.example", FiledBy: "asha", FiledAt: ts(0),
			Status: onboarding.StatusSubmitted, Required: 2, Fixtures: onboarding.Fixtures{RichAccount: "r", Amount: 1000, PIN: "1234", WrongPIN: "0"}}
	}
	r, created, err := st.Create(ctx, mk("O1", "bank-c"))
	if err != nil || !created {
		t.Fatalf("%+v %v %v", r, created, err)
	}
	// One request per bank, decided by the database; the existing one is returned.
	got, created, err := st.Create(ctx, mk("O2", "bank-c"))
	if err != nil || created || got.ID != "O1" {
		t.Fatalf("%+v %v %v", got, created, err)
	}
	back, err := st.Get(ctx, "O1")
	if err != nil || back.Fixtures.PIN != "1234" || back.Version != 0 || !back.FiledAt.Equal(ts(0)) {
		t.Fatalf("%+v %v", back, err)
	}
	if _, err := st.Get(ctx, "nope"); !errors.Is(err, onboarding.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	// Compare-and-set on the version: the second writer from the same read loses.
	first, second := back, back
	first.Status = onboarding.StatusReady
	first.Approvals = []onboarding.Approval{{By: "ravi", At: ts(1), PublicKey: "k"}}
	second.Status = onboarding.StatusRejected
	if ok, err := st.Swap(ctx, first); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if ok, _ := st.Swap(ctx, second); ok {
		t.Fatal("a write from an old read overwrote a newer one")
	}
	now, _ := st.Get(ctx, "O1")
	if now.Status != onboarding.StatusReady || now.Version != 1 || len(now.Approvals) != 1 || now.Approvals[0].By != "ravi" {
		t.Fatalf("%+v", now)
	}
	if _, err := st.Swap(ctx, mk("none", "bank-x")); !errors.Is(err, onboarding.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	st.Create(ctx, mk("O3", "bank-d"))
	if l, _ := st.List(ctx); len(l) != 2 {
		t.Fatalf("%d", len(l))
	}
}

func TestAutonomyStore(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	st := db.Autonomy()
	// An unknown capability is at review, version 0.
	s, err := st.State(ctx, "exception_advice")
	if err != nil || s.Level != autonomy.Review || s.Version != 0 {
		t.Fatalf("%+v %v", s, err)
	}
	s.Approvals = []string{"asha"}
	if ok, err := st.SwapState(ctx, s); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	// A second writer from the same (version 0) read loses.
	other := autonomy.State{Capability: "exception_advice", Level: autonomy.Autonomous, Approvals: []string{"x", "y"}}
	if ok, _ := st.SwapState(ctx, other); ok {
		t.Fatal("a write from an old read won")
	}
	s, _ = st.State(ctx, "exception_advice")
	if s.Version != 1 || len(s.Approvals) != 1 {
		t.Fatalf("%+v", s)
	}
	s.Level, s.Fingerprint, s.Since, s.Approvals = autonomy.Autonomous, "fp", ts(5), []string{"asha", "ravi"}
	if ok, _ := st.SwapState(ctx, s); !ok {
		t.Fatal("promotion")
	}
	if got, _ := st.State(ctx, "exception_advice"); got.Level != autonomy.Autonomous || got.Fingerprint != "fp" || !got.Since.Equal(ts(5)) || got.Version != 2 || len(got.Approvals) != 2 {
		t.Fatalf("%+v", got)
	}
	if all, _ := st.States(ctx); len(all) != 1 {
		t.Fatalf("%+v", all)
	}
	// Events, newest first.
	st.AddEvent(ctx, "exception_advice", autonomy.Event{At: ts(1), By: "asha", Kind: "APPROVED_FOR_PROMOTION", Detail: "a"})
	st.AddEvent(ctx, "exception_advice", autonomy.Event{At: ts(2), By: "ravi", Kind: "PROMOTED", Detail: "b"})
	if evs, _ := st.Events(ctx, "exception_advice", 10); len(evs) != 2 || evs[0].Kind != "PROMOTED" {
		t.Fatalf("%+v", evs)
	}
	// Evaluation reports, newest first.
	r1, err := st.AddEval(ctx, autonomy.EvalReport{At: ts(1), Fingerprint: "fp", Model: "m", RegisteredBy: "asha", ByCapability: map[string]autonomy.EvalSummary{"exception_advice": {Cases: 4, Passed: 4, Abstentions: 1, AbstentionsPassed: 1}}})
	if err != nil || r1.ID == 0 {
		t.Fatalf("%+v %v", r1, err)
	}
	st.AddEval(ctx, autonomy.EvalReport{At: ts(9), Fingerprint: "fp2", Model: "m", RegisteredBy: "asha", ByCapability: map[string]autonomy.EvalSummary{"dispute_reject": {Cases: 6, Passed: 5}}})
	evals, _ := st.Evals(ctx)
	if len(evals) != 2 || evals[0].Fingerprint != "fp2" || evals[1].ByCapability["exception_advice"].Abstentions != 1 {
		t.Fatalf("%+v", evals)
	}
	// Actions, and flagging one.
	st.AddAction(ctx, autonomy.Action{ProposalID: "P1", Capability: "exception_advice", At: ts(3), Outcome: "APPROVED", Result: "ok"})
	st.AddAction(ctx, autonomy.Action{ProposalID: "P1", Capability: "exception_advice", At: ts(3), Outcome: "APPROVED"}) // a repeat is ignored
	st.AddAction(ctx, autonomy.Action{ProposalID: "P2", Capability: "dispute_reject", At: ts(4), Outcome: "FAILED"})
	if acts, _ := st.Actions(ctx, "exception_advice", ts(0)); len(acts) != 1 {
		t.Fatalf("%+v", acts)
	}
	if acts, _ := st.Actions(ctx, "", ts(0)); len(acts) != 2 || acts[0].ProposalID != "P2" {
		t.Fatalf("%+v", acts)
	}
	if acts, _ := st.Actions(ctx, "", ts(100)); len(acts) != 0 {
		t.Fatalf("%+v", acts)
	}
	a, err := st.Flag(ctx, "P1", "asha", "wrong")
	if err != nil || !a.Flagged || a.FlaggedBy != "asha" || a.Capability != "exception_advice" {
		t.Fatalf("%+v %v", a, err)
	}
	if _, err := st.Flag(ctx, "nope", "asha", "x"); !errors.Is(err, autonomy.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestNotificationsKeepTheNewestStateOfAPayment(t *testing.T) {
	ctx, s := context.Background(), open(t).Notifications()
	put := func(seq int64, attempts int) {
		t.Helper()
		if err := s.Save(ctx, notify.Pending{TxnID: "t1", PSP: "psp-a", Seq: seq, Attempts: attempts, Next: ts(attempts), LastErr: "down",
			Req: &openupiv1.NotifyStatusRequest{Seq: seq}}); err != nil {
			t.Fatal(err)
		}
	}
	kept := func() (out []notify.Pending) {
		t.Helper()
		if err := s.Each(ctx, func(p notify.Pending) { out = append(out, p) }); err != nil {
			t.Fatal(err)
		}
		return
	}
	put(5, 1)
	put(5, 2)
	put(4, 9) // late, and older
	if k := kept(); len(k) != 1 || k[0].Seq != 5 || k[0].Attempts != 2 || !k[0].Next.Equal(ts(2)) || k[0].Req.GetSeq() != 5 || k[0].PSP != "psp-a" {
		t.Fatalf("%+v", k)
	}
	if err := s.Delete(ctx, "t1", 4); err != nil || len(kept()) != 1 {
		t.Fatalf("an older delivery removed the newer state: %v", err)
	}
	if err := s.Delete(ctx, "t1", 5); err != nil || len(kept()) != 0 {
		t.Fatalf("still kept: %v", err)
	}
}
