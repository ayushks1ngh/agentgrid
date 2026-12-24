package proposal

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var t0 = time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC)

type env struct {
	disputes *dispute.Service
	proj     *reconciliation.Projection
	exc      *reconciliation.MemoryStore
	bus      *eventbus.Memory
	svc      *Service
	now      time.Time
	mu       sync.Mutex
}

func newEnv() *env {
	e := &env{proj: reconciliation.NewProjection(), exc: reconciliation.NewMemoryStore(), bus: eventbus.NewMemory(), now: t0}
	clock := func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now }
	e.disputes = dispute.New(dispute.Config{InvestigateWithin: 48 * time.Hour, RefundWithin: 24 * time.Hour}, dispute.NewMemory(), e.proj, e.exc, e.bus, clock)
	e.svc = New(Config{TTL: time.Hour, PerAgentHour: 5}, NewMemory(), e.disputes, e.exc, clock)
	return e
}

func (e *env) advance(d time.Duration) { e.mu.Lock(); e.now = e.now.Add(d); e.mu.Unlock() }

func (e *env) txn(id string, st openupiv1.TxnState) {
	b, _ := proto.Marshal(&openupiv1.TxnEvent{TxnId: id, Seq: 9, To: st, At: timestamppb.New(t0), RemitterBank: "A", BeneficiaryBank: "B",
		Amount: &openupiv1.Amount{MinorUnits: 500, Currency: "INR"}})
	e.proj.Handle(context.Background(), eventbus.Message{Value: b})
}

func (e *env) exception(txn string, k reconciliation.Kind) reconciliation.Exception {
	x := reconciliation.Exception{ID: txn + "/" + string(k), TxnID: txn, Kind: k, OpenedAt: t0, Action: reconciliation.ActionInvestigate}
	e.exc.Upsert(context.Background(), x)
	return x
}

// triaged returns a dispute that triage found should be upheld (missing credit).
func (e *env) triagedUphold(t *testing.T, txn string) dispute.Dispute {
	t.Helper()
	e.txn(txn, openupiv1.TxnState_TXN_STATE_SUCCESS)
	e.exception(txn, reconciliation.KindMissingCredit)
	d, err := e.disputes.Raise(context.Background(), dispute.RaiseRequest{TxnID: txn, Reason: dispute.ReasonDebitedNotCredited, RaisedBy: "psp-alpha"})
	if err != nil {
		t.Fatal(err)
	}
	d, err = e.disputes.Triage(context.Background(), d.ID)
	if err != nil || d.Recommendation.Outcome != dispute.OutcomeUphold {
		t.Fatalf("%+v %v", d, err)
	}
	return d
}

func (e *env) propose(t *testing.T, d dispute.Dispute, a Action) Proposal {
	t.Helper()
	p, created, err := e.svc.Propose(context.Background(), Request{Agent: "triage-1", Kind: SubjectDispute, SubjectID: d.ID, Action: a, Rationale: "banks disagree on the credit"})
	if err != nil || !created {
		t.Fatalf("%+v %v %v", p, created, err)
	}
	return p
}

func (e *env) status(t *testing.T, id string) dispute.Status {
	t.Helper()
	d, err := e.disputes.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d.Status
}

func TestProposeRecordsAndComparesWithRules(t *testing.T) {
	e := newEnv()
	d := e.triagedUphold(t, "t1")
	p := e.propose(t, d, ActionDecideUphold)
	if p.Status != StatusPending || p.ProposedBy != "agent:triage-1" || p.Rules != AgreementAgrees || p.Remedy != "SETTLEMENT_ADJUSTMENT" || !p.ExpiresAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("%+v", p)
	}
	if e.status(t, d.ID) != dispute.StatusInvestigating {
		t.Fatal("proposing changed the dispute")
	}
	// The same suggestion again is the waiting one; a different one conflicts.
	again, created, err := e.svc.Propose(context.Background(), Request{Agent: "triage-1", Kind: SubjectDispute, SubjectID: d.ID, Action: ActionDecideUphold, Rationale: "again"})
	if err != nil || created || again.ID != p.ID {
		t.Fatalf("%+v %v %v", again, created, err)
	}
	if _, _, err := e.svc.Propose(context.Background(), Request{Agent: "triage-1", Kind: SubjectDispute, SubjectID: d.ID, Action: ActionDecideReject, Rationale: "no"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("got %v", err)
	}
	// Disagreeing with the rules is allowed, and said so.
	e2 := newEnv()
	d2 := e2.triagedUphold(t, "t2")
	if q := e2.propose(t, d2, ActionDecideReject); q.Rules != AgreementDiffers {
		t.Fatalf("%+v", q)
	}
}

func TestProposeRefusesWhatCannotBeRuledOn(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	e.txn("t1", openupiv1.TxnState_TXN_STATE_SUCCESS)
	open, _ := e.disputes.Raise(ctx, dispute.RaiseRequest{TxnID: "t1", Reason: dispute.ReasonOther, RaisedBy: "psp"})
	req := func(r Request) error { _, _, err := e.svc.Propose(ctx, r); return err }
	base := Request{Agent: "a", Kind: SubjectDispute, SubjectID: open.ID, Action: ActionDecideReject, Rationale: "x"}
	if err := req(base); !errors.Is(err, ErrSubjectGone) {
		t.Fatalf("an untriaged dispute: %v", err)
	}
	for name, r := range map[string]Request{
		"unknown dispute":       {Agent: "a", Kind: SubjectDispute, SubjectID: "D-none", Action: ActionDecideReject, Rationale: "x"},
		"ruling on exception":   {Agent: "a", Kind: SubjectException, SubjectID: "x", Action: ActionDecideReject, Rationale: "x"},
		"unknown action":        {Agent: "a", Kind: SubjectDispute, SubjectID: open.ID, Action: "REFUND_NOW", Rationale: "x"},
		"no agent":              {Kind: SubjectDispute, SubjectID: open.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "x"},
		"no rationale":          {Agent: "a", Kind: SubjectDispute, SubjectID: open.ID, Action: ActionAdvise, Advice: AdviceWait},
		"long rationale":        {Agent: "a", Kind: SubjectDispute, SubjectID: open.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: strings.Repeat("x", MaxRationale+1)},
		"control char":          {Agent: "a", Kind: SubjectDispute, SubjectID: open.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "a\x00b"},
		"made-up advice":        {Agent: "a", Kind: SubjectDispute, SubjectID: open.ID, Action: ActionAdvise, Advice: "PAY_THEM", Rationale: "x"},
		"advice on gone object": {Agent: "a", Kind: SubjectException, SubjectID: "nope", Action: ActionAdvise, Advice: AdviceWait, Rationale: "x"},
	} {
		if err := req(r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Upholding needs a remedy: triage said NEEDS_REVIEW, so none is implied.
	d, _ := e.disputes.Triage(ctx, open.ID)
	if d.Recommendation.Outcome != dispute.OutcomeNeedsReview {
		t.Fatalf("%+v", d.Recommendation)
	}
	if err := req(Request{Agent: "a", Kind: SubjectDispute, SubjectID: d.ID, Action: ActionDecideUphold, Rationale: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("uphold without a remedy: %v", err)
	}
	if err := req(Request{Agent: "a", Kind: SubjectDispute, SubjectID: d.ID, Action: ActionDecideReject, Remedy: "REMITTER_REFUND", Rationale: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a rejection with a remedy: %v", err)
	}
	if p, _, err := e.svc.Propose(ctx, Request{Agent: "a", Kind: SubjectDispute, SubjectID: d.ID, Action: ActionDecideReject, Rationale: "line one\nline two\t3"}); err != nil || p.Rationale != "line one line two 3" || p.Rules != AgreementDiffers {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestApprovingCarriesItOutAsThePersonAndLeavesAMark(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	d := e.triagedUphold(t, "t1")
	p := e.propose(t, d, ActionDecideUphold)

	got, err := e.svc.Approve(ctx, p.ID, "asha", "evidence checks out")
	if err != nil || got.Status != StatusApproved || got.DecidedBy != "asha" || !strings.Contains(got.Result, "REFUNDED") {
		t.Fatalf("%+v %v", got, err)
	}
	after, _ := e.disputes.Get(ctx, d.ID)
	if after.Status != dispute.StatusRefunded {
		t.Fatalf("dispute is %s", after.Status)
	}
	last := after.History[len(after.History)-2] // the ruling comes before the settlement line
	if last.By != "asha" || !strings.Contains(last.What, p.ID) || !strings.Contains(last.What, "agent:triage-1") {
		t.Fatalf("the ruling does not name the person and the proposal: %+v", after.History)
	}
	if _, err := e.svc.Approve(ctx, p.ID, "bo", ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("approving twice: %v", err)
	}
}

func TestOnlyAPersonCanDecide(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	d := e.triagedUphold(t, "t1")
	p := e.propose(t, d, ActionDecideUphold)
	for _, who := range []string{"agent:triage-1", "Agent:other", " agent:x"} {
		if _, err := e.svc.Approve(ctx, p.ID, who, ""); !errors.Is(err, ErrAgentDecider) {
			t.Errorf("%q approved: %v", who, err)
		}
		if _, err := e.svc.Reject(ctx, p.ID, who, ""); !errors.Is(err, ErrAgentDecider) {
			t.Errorf("%q rejected: %v", who, err)
		}
	}
	if _, err := e.svc.Approve(ctx, p.ID, "  ", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nobody: %v", err)
	}
	if e.status(t, d.ID) != dispute.StatusInvestigating {
		t.Fatal("the dispute changed")
	}
}

func TestThePersonWhoRaisedTheDisputeCannotApproveItsRulingButAnotherCan(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	d := e.triagedUphold(t, "t1") // raised by psp-alpha
	p := e.propose(t, d, ActionDecideUphold)
	if _, err := e.svc.Approve(ctx, p.ID, "psp-alpha", ""); !errors.Is(err, dispute.ErrSamePerson) {
		t.Fatalf("got %v", err)
	}
	if cur, _ := e.svc.Get(ctx, p.ID); cur.Status != StatusPending || cur.DecidedBy != "" {
		t.Fatalf("the proposal should be waiting again: %+v", cur)
	}
	if got, err := e.svc.Approve(ctx, p.ID, "asha", ""); err != nil || got.Status != StatusApproved {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestAProposalIsNotAppliedToASubjectThatChanged(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	d := e.triagedUphold(t, "t1")
	p := e.propose(t, d, ActionDecideUphold)
	// A person rules on it themselves before the proposal is read.
	if _, err := e.disputes.Decide(ctx, d.ID, dispute.Decision{Outcome: dispute.OutcomeReject, By: "bo", Note: "own ruling"}); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.Approve(ctx, p.ID, "asha", "")
	if !errors.Is(err, ErrStale) || got.Status != StatusStale {
		t.Fatalf("%+v %v", got, err)
	}
	if e.status(t, d.ID) != dispute.StatusRejected {
		t.Fatal("the stale proposal changed the dispute")
	}
	// New evidence changes triage's recommendation: also stale.
	e2 := newEnv()
	d2 := e2.triagedUphold(t, "t2")
	p2 := e2.propose(t, d2, ActionDecideUphold)
	e2.exc.Resolve(ctx, "t2/"+string(reconciliation.KindMissingCredit), "fixed", t0)
	if _, err := e2.disputes.Triage(ctx, d2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e2.svc.Approve(ctx, p2.ID, "asha", ""); !errors.Is(err, ErrStale) {
		t.Fatalf("after re-triage: %v", err)
	}
}

func TestAnUnreadProposalExpiresAndAppliesNothing(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	d := e.triagedUphold(t, "t1")
	p := e.propose(t, d, ActionDecideUphold)
	e.advance(time.Hour)
	if list, _ := e.svc.List(ctx, StatusExpired); len(list) != 1 {
		t.Fatalf("%+v", list)
	}
	if _, err := e.svc.Approve(ctx, p.ID, "asha", ""); !errors.Is(err, ErrExpired) {
		t.Fatalf("got %v", err)
	}
	if e.status(t, d.ID) != dispute.StatusInvestigating {
		t.Fatal("an expired proposal changed the dispute")
	}
	// After it expired, the agent may propose again.
	if _, created, err := e.svc.Propose(ctx, Request{Agent: "triage-1", Kind: SubjectDispute, SubjectID: d.ID, Action: ActionDecideUphold, Rationale: "again"}); err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
}

func TestRejectingChangesNothing(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	d := e.triagedUphold(t, "t1")
	p := e.propose(t, d, ActionDecideUphold)
	got, err := e.svc.Reject(ctx, p.ID, "asha", "not convinced")
	if err != nil || got.Status != StatusRejected || got.DecisionNote != "not convinced" {
		t.Fatalf("%+v %v", got, err)
	}
	if e.status(t, d.ID) != dispute.StatusInvestigating {
		t.Fatal("rejecting changed the dispute")
	}
	if _, err := e.svc.Approve(ctx, p.ID, "bo", ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("approving a rejected one: %v", err)
	}
}

func TestOnlyOneOfManySimultaneousApproversCarriesItOut(t *testing.T) {
	e := newEnv()
	d := e.triagedUphold(t, "t1")
	p := e.propose(t, d, ActionDecideUphold)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, lost := 0, 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.svc.Approve(context.Background(), p.ID, "person-"+string(rune('a'+i)), "")
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won++
			} else if errors.Is(err, ErrNotPending) {
				lost++
			} else {
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if won != 1 || lost != 19 {
		t.Fatalf("won %d lost %d", won, lost)
	}
	after, _ := e.disputes.Get(context.Background(), d.ID)
	rulings := 0
	for _, h := range after.History {
		if strings.HasPrefix(h.What, "upheld") {
			rulings++
		}
	}
	if rulings != 1 {
		t.Fatalf("the dispute was ruled on %d times", rulings)
	}
	if msgs := e.bus.Messages(eventbus.TopicSettlementAdj); len(msgs) > 1 {
		t.Fatalf("%d settlement adjustments", len(msgs))
	}
}

func TestAdviceOnAnExceptionChangesNothing(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	x := e.exception("t9", reconciliation.KindStuck)
	p, created, err := e.svc.Propose(ctx, Request{Agent: "triage-1", Kind: SubjectException, SubjectID: x.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "the switch retries this by itself"})
	if err != nil || !created || p.Rules != AgreementNone {
		t.Fatalf("%+v %v %v", p, created, err)
	}
	got, err := e.svc.Approve(ctx, p.ID, "asha", "")
	if err != nil || got.Status != StatusApproved || got.Result != "advice acknowledged" {
		t.Fatalf("%+v %v", got, err)
	}
	cur, _, _ := e.exc.Get(ctx, x.ID)
	if cur.Status != reconciliation.StatusOpen || cur.Note != "" {
		t.Fatalf("the exception changed: %+v", cur)
	}
	// If the exception is resolved after the advice, approving it is stale.
	y := e.exception("t10", reconciliation.KindStuck)
	q, _, _ := e.svc.Propose(ctx, Request{Agent: "triage-1", Kind: SubjectException, SubjectID: y.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "wait"})
	e.exc.Resolve(ctx, y.ID, "done", t0)
	if _, err := e.svc.Approve(ctx, q.ID, "asha", ""); !errors.Is(err, ErrStale) {
		t.Fatalf("got %v", err)
	}
}

func TestAnAgentIsRateLimited(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		x := e.exception("t"+string(rune('a'+i)), reconciliation.KindStuck)
		if _, _, err := e.svc.Propose(ctx, Request{Agent: "noisy", Kind: SubjectException, SubjectID: x.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	x := e.exception("tz", reconciliation.KindStuck)
	req := Request{Agent: "noisy", Kind: SubjectException, SubjectID: x.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "x"}
	if _, _, err := e.svc.Propose(ctx, req); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("got %v", err)
	}
	req.Agent = "quiet" // another agent has its own allowance
	if _, _, err := e.svc.Propose(ctx, req); err != nil {
		t.Fatal(err)
	}
	e.advance(time.Hour + time.Minute)
	req.Agent, req.SubjectID = "noisy", x.ID
	e.svc.Reject(ctx, mustPending(t, e), "asha", "")
	if _, _, err := e.svc.Propose(ctx, req); err != nil {
		t.Fatalf("the allowance should come back after an hour: %v", err)
	}
}

func mustPending(t *testing.T, e *env) string {
	t.Helper()
	l, _ := e.svc.List(context.Background(), StatusPending)
	for _, p := range l {
		return p.ID
	}
	return "none"
}

// staleStore can answer Get with an old copy, as a second approver who read the
// proposal before the first claimed it would see.
type staleStore struct {
	*Memory
	stale *Proposal
}

func (b *staleStore) Get(ctx context.Context, id string) (Proposal, error) {
	if b.stale != nil && b.stale.ID == id {
		return *b.stale, nil
	}
	return b.Memory.Get(ctx, id)
}

// The claim is what stops two approvers who both saw "pending" from both
// carrying it out. Advice has no other guard (its subject is unchanged), so it
// isolates the claim.
func TestAnApproverWhoSawItPendingAfterAnotherClaimedItIsTurnedAway(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	store := &staleStore{Memory: NewMemory()}
	e.svc = New(Config{TTL: time.Hour}, store, e.disputes, e.exc, func() time.Time { return t0 })
	x := e.exception("t9", reconciliation.KindStuck)
	p, _, err := e.svc.Propose(ctx, Request{Agent: "triage-1", Kind: SubjectException, SubjectID: x.ID, Action: ActionAdvise, Advice: AdviceWait, Rationale: "wait"})
	if err != nil {
		t.Fatal(err)
	}
	pending := p
	if _, err := e.svc.Approve(ctx, p.ID, "asha", ""); err != nil {
		t.Fatal(err)
	}
	store.stale = &pending
	if _, err := e.svc.Approve(ctx, p.ID, "ravi", ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("the second approver was not turned away: %v", err)
	}
	store.stale = nil
	if cur, _ := e.svc.Get(ctx, p.ID); cur.DecidedBy != "asha" {
		t.Fatalf("decided by %q", cur.DecidedBy)
	}
}
