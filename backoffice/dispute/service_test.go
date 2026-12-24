package dispute

import (
	"context"
	"errors"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/objectstore"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var t0 = time.Date(2026, 10, 17, 10, 0, 0, 0, time.UTC)

type env struct {
	svc  *Service
	proj *reconciliation.Projection
	exc  *reconciliation.MemoryStore
	bus  *eventbus.Memory
	now  time.Time
}

func newEnv() *env {
	e := &env{proj: reconciliation.NewProjection(), exc: reconciliation.NewMemoryStore(), bus: eventbus.NewMemory(), now: t0}
	e.svc = New(Config{InvestigateWithin: 48 * time.Hour, RefundWithin: 24 * time.Hour}, NewMemory(), e.proj, e.exc, e.bus, func() time.Time { return e.now })
	return e
}

func (e *env) txn(id string, st openupiv1.TxnState, amt int64) {
	b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: id, Seq: 9, To: st, At: timestamppb.New(t0), RemitterBank: "A", BeneficiaryBank: "B",
		Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"}})
	e.proj.Handle(context.Background(), eventbus.Message{Value: b})
}

func (e *env) exception(txn string, k reconciliation.Kind) {
	e.exc.Upsert(context.Background(), reconciliation.Exception{ID: txn + "/" + string(k), TxnID: txn, Kind: k, OpenedAt: t0})
}

func (e *env) raise(t *testing.T, txn string, r Reason) Dispute {
	t.Helper()
	d, err := e.svc.Raise(context.Background(), RaiseRequest{TxnID: txn, Reason: r, RaisedBy: "psp-alpha", Note: "customer says so"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRaiseNeedsAKnownTransaction(t *testing.T) {
	e := newEnv()
	if _, err := e.svc.Raise(context.Background(), RaiseRequest{TxnID: "nope", Reason: ReasonOther, RaisedBy: "psp"}); !errors.Is(err, ErrUnknownTxn) {
		t.Fatalf("got %v", err)
	}
}

func TestRaisingTheSameComplaintTwiceReturnsTheOpenOne(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	a := e.raise(t, "t1", ReasonDebitedNotCredited)
	b := e.raise(t, "t1", ReasonDebitedNotCredited)
	if a.ID != b.ID {
		t.Fatalf("two disputes: %s %s", a.ID, b.ID)
	}
	if a.Amount != 500 || a.Remitter != "A" || a.Beneficiary != "B" || a.Status != StatusOpen || !a.DueAt.Equal(t0.Add(48*time.Hour)) {
		t.Fatalf("%+v", a)
	}
	if c := e.raise(t, "t1", ReasonWrongAmount); c.ID == a.ID {
		t.Fatal("a different reason is a different dispute")
	}
}

func TestTriageUpholdsWhenReconciliationFoundTheMissingCredit(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	e.exception("t1", reconciliation.KindMissingCredit)
	d := e.raise(t, "t1", ReasonDebitedNotCredited)

	d, err := e.svc.Triage(context.Background(), d.ID)
	if err != nil {
		t.Fatal(err)
	}
	r := d.Recommendation
	if d.Status != StatusInvestigating || r.Outcome != OutcomeUphold || r.Remedy != RemedySettlement || len(r.Evidence) < 2 {
		t.Fatalf("%+v", d)
	}
}

func TestTriageRejectsWhenTheRecordsAreClean(t *testing.T) {
	e := newEnv()
	e.txn("ok", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	e.txn("rev", openupiv1.TxnState_TXN_STATE_REVERSED, 500)
	for _, id := range []string{"ok", "rev"} {
		d, _ := e.svc.Triage(context.Background(), e.raise(t, id, ReasonDebitedNotCredited).ID)
		if d.Recommendation.Outcome != OutcomeReject {
			t.Fatalf("%s: %+v", id, d.Recommendation)
		}
	}
}

func TestTriageSendsUnclearCasesToAPerson(t *testing.T) {
	e := newEnv()
	e.txn("deemed", openupiv1.TxnState_TXN_STATE_DEEMED, 500)
	e.txn("fraud", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	d, _ := e.svc.Triage(context.Background(), e.raise(t, "deemed", ReasonDebitedNotCredited).ID)
	f, _ := e.svc.Triage(context.Background(), e.raise(t, "fraud", ReasonUnauthorised).ID)
	if d.Recommendation.Outcome != OutcomeNeedsReview || f.Recommendation.Outcome != OutcomeNeedsReview {
		t.Fatalf("%+v %+v", d.Recommendation, f.Recommendation)
	}
}

func TestADecisionNeedsADifferentPerson(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	e.exception("t1", reconciliation.KindMissingCredit)
	d, _ := e.svc.Triage(context.Background(), e.raise(t, "t1", ReasonDebitedNotCredited).ID)

	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, By: "psp-alpha"}); !errors.Is(err, ErrSamePerson) {
		t.Fatalf("got %v", err)
	}
	for _, by := range []string{"PSP-Alpha", " psp-alpha ", "  "} {
		if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, By: by}); !errors.Is(err, ErrSamePerson) {
			t.Fatalf("%q: %v", by, err)
		}
	}
	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold}); !errors.Is(err, ErrSamePerson) {
		t.Fatalf("anonymous: %v", err)
	}
	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeNeedsReview, By: "ops-1"}); !errors.Is(err, ErrBadDecision) {
		t.Fatalf("got %v", err)
	}
}

func TestCannotDecideBeforeTriage(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	d := e.raise(t, "t1", ReasonOther)
	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeReject, By: "ops-1"}); !errors.Is(err, ErrBadState) {
		t.Fatalf("got %v", err)
	}
}

func TestRejectedIsFinal(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	d, _ := e.svc.Triage(context.Background(), e.raise(t, "t1", ReasonDebitedNotCredited).ID)
	d, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeReject, By: "ops-1", Note: "records clean"})
	if err != nil || d.Status != StatusRejected {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, By: "ops-2", Remedy: RemedySettlement}); !errors.Is(err, ErrBadState) {
		t.Fatalf("a closed dispute was reopened: %v", err)
	}
	// A rejected dispute no longer blocks a new complaint about the same payment.
	if again := e.raise(t, "t1", ReasonDebitedNotCredited); again.ID == d.ID {
		t.Fatal("a rejected dispute must not absorb a new one")
	}
}

// The whole chain: an upheld refund reaches settlement and nets the payment out.
func TestUpheldRefundIsSettledThroughTheNextCycle(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 1_000)
	e.exception("t1", reconciliation.KindMissingCredit)
	d, _ := e.svc.Triage(context.Background(), e.raise(t, "t1", ReasonDebitedNotCredited).ID)
	d, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, By: "ops-1", Note: "confirmed with bank B"})
	if err != nil || d.Status != StatusRefunded || d.Remedy != RemedySettlement {
		t.Fatalf("%+v %v", d, err)
	}

	msgs := e.bus.Messages(eventbus.TopicSettlementAdj)
	if len(msgs) != 1 {
		t.Fatalf("published %d adjustments", len(msgs))
	}
	var adj openupiv1.Adjustment
	proto.Unmarshal(msgs[0].Value, &adj)
	if adj.FromBank != "B" || adj.ToBank != "A" || adj.Amount.MinorUnits != 1_000 || adj.AdjustmentId != "disp-"+d.ID {
		t.Fatalf("%+v", &adj)
	}

	// Settlement: the payment moved 1000 from A to B; the refund moves it back.
	clock := t0
	eng := settlement.New(settlement.Config{CycleLength: 24 * time.Hour}, settlement.NewMemory(), objectstore.Dir{Root: t.TempDir()}, eventbus.NewMemory(), func() time.Time { return clock })
	paid, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: "t1", To: openupiv1.TxnState_TXN_STATE_SUCCESS, At: timestamppb.New(t0),
		RemitterBank: "A", BeneficiaryBank: "B", Amount: &openupiv1.Amount{MinorUnits: 1_000}})
	eng.HandleTxnEvent(context.Background(), eventbus.Message{Value: paid})
	eng.HandleAdjustment(context.Background(), msgs[0])
	eng.HandleAdjustment(context.Background(), msgs[0]) // redelivery
	clock = t0.Add(25 * time.Hour)
	closed, err := eng.CloseDue(context.Background())
	if err != nil || len(closed) != 1 || closed[0].Positions["A"] != 0 || closed[0].Positions["B"] != 0 {
		t.Fatalf("%+v %v", closed, err)
	}
}

func TestRemitterRefundWaitsForConfirmation(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_FAILED, 400)
	e.exception("t1", reconciliation.KindDebitOnFailed)
	d, _ := e.svc.Triage(context.Background(), e.raise(t, "t1", ReasonDebitedNotCredited).ID)
	d, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, By: "ops-1"})
	if err != nil || d.Status != StatusUpheld || d.Remedy != RemedyRemitter {
		t.Fatalf("%+v %v", d, err)
	}
	if n := len(e.bus.Messages(eventbus.TopicSettlementAdj)); n != 0 {
		t.Fatalf("a remitter refund must not touch settlement, published %d", n)
	}
	d, err = e.svc.ConfirmRefund(context.Background(), d.ID, "bank-a")
	if err != nil || d.Status != StatusRefunded {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := e.svc.ConfirmRefund(context.Background(), d.ID, "bank-a"); !errors.Is(err, ErrBadState) {
		t.Fatalf("confirmed twice: %v", err)
	}
}

func TestUpholdNeedsARemedy(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 400)
	d, _ := e.svc.Triage(context.Background(), e.raise(t, "t1", ReasonUnauthorised).ID) // needs review: no remedy
	if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, By: "ops-1"}); err == nil {
		t.Fatal("an upheld dispute with no remedy must be refused")
	}
	d, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeUphold, By: "ops-1", Remedy: RemedySettlement})
	if err != nil || d.Status != StatusRefunded {
		t.Fatalf("a person may choose the remedy: %+v %v", d, err)
	}
}

func TestSLAEscalation(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 400)
	e.txn("t2", openupiv1.TxnState_TXN_STATE_SUCCESS, 400)
	slow := e.raise(t, "t1", ReasonOther)
	e.now = t0.Add(24 * time.Hour)
	fresh := e.raise(t, "t2", ReasonOther)

	if esc, _ := e.svc.CheckSLAs(context.Background()); len(esc) != 0 {
		t.Fatal("nothing is overdue yet")
	}
	e.now = t0.Add(49 * time.Hour) // slow is overdue, fresh is not
	esc, err := e.svc.CheckSLAs(context.Background())
	if err != nil || len(esc) != 1 || esc[0].ID != slow.ID || !esc[0].Escalated {
		t.Fatalf("%+v %v", esc, err)
	}
	if again, _ := e.svc.CheckSLAs(context.Background()); len(again) != 0 {
		t.Fatal("escalated twice")
	}
	if f, _ := e.svc.Get(context.Background(), fresh.ID); f.Escalated {
		t.Fatal("a dispute inside its SLA was escalated")
	}

	// A finished dispute is never escalated.
	e.now = t0.Add(100 * time.Hour)
	d, _ := e.svc.Triage(context.Background(), fresh.ID)
	e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeReject, By: "ops-1"})
	if esc, _ := e.svc.CheckSLAs(context.Background()); len(esc) != 0 {
		t.Fatalf("%+v", esc)
	}
}

func TestHistoryRecordsEveryStep(t *testing.T) {
	e := newEnv()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 500)
	d, _ := e.svc.Triage(context.Background(), e.raise(t, "t1", ReasonDebitedNotCredited).ID)
	d, _ = e.svc.Decide(context.Background(), d.ID, Decision{Outcome: OutcomeReject, By: "ops-1", Note: "clean"})
	if len(d.History) != 3 || d.History[0].By != "psp-alpha" || d.History[1].By != "triage" || d.History[2].By != "ops-1" {
		t.Fatalf("%+v", d.History)
	}
}

// staleStore answers Get with a copy taken earlier: what the second of two people
// deciding at once sees, having read before the first one wrote.
type staleStore struct {
	*Memory
	seen Dispute
}

func (s *staleStore) Get(_ context.Context, _ string) (Dispute, error) { return s.seen, nil }

// Of two rulings made from the same read, only the first stands, and money moves
// (an adjustment is published) only if that was an uphold.
func TestTheSecondOfTwoSimultaneousRulingsLosesAndMovesNoMoney(t *testing.T) {
	for _, c := range []struct {
		first, second Outcome
		wantStatus    Status
		wantAdj       int
	}{
		{OutcomeUphold, OutcomeReject, StatusRefunded, 1},
		{OutcomeReject, OutcomeUphold, StatusRejected, 0},
		{OutcomeUphold, OutcomeUphold, StatusRefunded, 1},
	} {
		e := newEnv()
		e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS, 1_000)
		e.exception("t1", reconciliation.KindMissingCredit)
		d, _ := e.svc.Triage(context.Background(), e.raise(t, "t1", ReasonDebitedNotCredited).ID)
		mem := e.svc.store.(*Memory)
		e.svc.store = &staleStore{Memory: mem, seen: d}
		if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: c.first, By: "ops-a", Remedy: RemedySettlement}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Decide(context.Background(), d.ID, Decision{Outcome: c.second, By: "ops-b", Remedy: RemedySettlement}); !errors.Is(err, ErrBadState) {
			t.Fatalf("%s then %s: the second ruling got %v", c.first, c.second, err)
		}
		got, _ := mem.Get(context.Background(), d.ID)
		if got.Status != c.wantStatus || len(e.bus.Messages(eventbus.TopicSettlementAdj)) != c.wantAdj {
			t.Fatalf("%s then %s: %s with %d adjustments", c.first, c.second, got.Status, len(e.bus.Messages(eventbus.TopicSettlementAdj)))
		}
	}
}
