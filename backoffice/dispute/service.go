package dispute

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Config sets the SLA for each stage.
type Config struct {
	// InvestigateWithin is how long a new dispute may wait for triage and a decision.
	InvestigateWithin time.Duration
	// RefundWithin is how long an upheld dispute may wait for the refund to be confirmed.
	RefundWithin time.Duration
}

// Watcher arms and cancels a dispute's SLA timer (ADR-020). workflow.Engine
// satisfies it. Failing to arm is not a failure of the dispute: CheckSLAs, run
// periodically, catches anything a timer missed.
type Watcher interface {
	WatchDispute(ctx context.Context, id string, due time.Time) error
	UnwatchDispute(ctx context.Context, id string) error
}

// Service runs disputes.
type Service struct {
	cfg   Config
	store Store
	proj  *reconciliation.Projection
	exc   reconciliation.ExceptionStore
	bus   eventbus.Publisher
	now   func() time.Time

	watch      Watcher
	onWatchErr func(id string, err error)
}

func New(cfg Config, store Store, proj *reconciliation.Projection, exc reconciliation.ExceptionStore, bus eventbus.Publisher, now func() time.Time) *Service {
	if cfg.InvestigateWithin == 0 {
		cfg.InvestigateWithin = 48 * time.Hour
	}
	if cfg.RefundWithin == 0 {
		cfg.RefundWithin = 5 * 24 * time.Hour
	}
	if now == nil {
		now = time.Now
	}
	return &Service{cfg: cfg, store: store, proj: proj, exc: exc, bus: bus, now: now}
}

// SetWatcher makes the service arm a timer for each dispute and cancel it when
// the dispute ends. onErr, which may be nil, hears about failures to do so.
func (s *Service) SetWatcher(w Watcher, onErr func(id string, err error)) {
	s.watch, s.onWatchErr = w, onErr
}

// Rearm arms the timer of every unfinished dispute. A process that has just
// started calls it, because an engine that keeps its timers in the process lost
// them with the previous one; for an engine that keeps them elsewhere it changes
// nothing. It returns how many it armed.
func (s *Service) Rearm(ctx context.Context) (int, error) {
	if s.watch == nil {
		return 0, nil
	}
	all, err := s.store.List(ctx, "")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, d := range all {
		if d.Status.Terminal() {
			continue
		}
		s.arm(ctx, d.ID, d.DueAt)
		n++
	}
	return n, nil
}

func (s *Service) arm(ctx context.Context, id string, due time.Time) {
	if s.watch == nil {
		return
	}
	if err := s.watch.WatchDispute(ctx, id, due); err != nil && s.onWatchErr != nil {
		s.onWatchErr(id, err)
	}
}

func (s *Service) disarm(ctx context.Context, id string) {
	if s.watch == nil {
		return
	}
	if err := s.watch.UnwatchDispute(ctx, id); err != nil && s.onWatchErr != nil {
		s.onWatchErr(id, err)
	}
}

// RaiseRequest is a customer complaint arriving through a PSP.
type RaiseRequest struct {
	TxnID    string
	Reason   Reason
	RaisedBy string // the participant or agent taking the complaint
	Note     string
}

// Raise opens a dispute. Raising the same complaint again returns the open one.
func (s *Service) Raise(ctx context.Context, r RaiseRequest) (Dispute, error) {
	v, ok := s.proj.Get(r.TxnID)
	if !ok {
		return Dispute{}, ErrUnknownTxn
	}
	now := s.now()
	d := Dispute{
		ID: newID(now), TxnID: r.TxnID, Reason: r.Reason,
		RaisedBy: r.RaisedBy, Note: r.Note, Amount: v.Amount, Remitter: v.Remitter, Beneficiary: v.Beneficiary,
		Status: StatusOpen, OpenedAt: now, DueAt: now.Add(s.cfg.InvestigateWithin),
		History: []Entry{{At: now, By: r.RaisedBy, What: "raised: " + string(r.Reason)}},
	}
	got, created, err := s.store.Create(ctx, d)
	if err == nil && created {
		s.arm(ctx, got.ID, got.DueAt)
	}
	return got, err
}

func newID(now time.Time) string {
	var b [4]byte
	rand.Read(b[:])
	return "D-" + now.UTC().Format("20060102") + "-" + hex.EncodeToString(b[:])
}

// Triage looks at the evidence and records a recommendation. It never decides.
func (s *Service) Triage(ctx context.Context, id string) (Dispute, error) {
	d, err := s.store.Get(ctx, id)
	if err != nil {
		return Dispute{}, err
	}
	if d.Status != StatusOpen && d.Status != StatusInvestigating {
		return Dispute{}, fmt.Errorf("%w: %s", ErrBadState, d.Status)
	}
	rec, err := s.recommend(ctx, d)
	if err != nil {
		return Dispute{}, err
	}
	d.Recommendation = &rec
	d.Status = StatusInvestigating
	d.History = append(d.History, Entry{At: s.now(), By: "triage", What: fmt.Sprintf("recommends %s: %s", rec.Outcome, rec.Reason)})
	return d, s.store.Save(ctx, d)
}

func (s *Service) recommend(ctx context.Context, d Dispute) (Recommendation, error) {
	v, ok := s.proj.Get(d.TxnID)
	if !ok {
		return Recommendation{}, ErrUnknownTxn
	}
	open, err := s.exc.List(ctx, reconciliation.StatusOpen)
	if err != nil {
		return Recommendation{}, err
	}
	kinds := map[reconciliation.Kind]reconciliation.Exception{}
	for _, e := range open {
		if e.TxnID == d.TxnID {
			kinds[e.Kind] = e
		}
	}
	state := v.State
	settled := state == openupiv1.TxnState_TXN_STATE_SUCCESS
	ev := []string{fmt.Sprintf("switch state %s", state)}
	for k := range kinds {
		ev = append(ev, "reconciliation exception "+string(k))
	}
	rec := func(o Outcome, r Remedy, why string) (Recommendation, error) {
		return Recommendation{Outcome: o, Remedy: r, Reason: why, Evidence: ev}, nil
	}

	switch d.Reason {
	case ReasonDebitedNotCredited:
		if _, ok := kinds[reconciliation.KindMissingCredit]; ok {
			return rec(OutcomeUphold, RemedySettlement, "the payer was debited and the beneficiary bank has no credit")
		}
		if _, ok := kinds[reconciliation.KindDebitOnFailed]; ok {
			return rec(OutcomeUphold, RemedyRemitter, "the payment failed but the payer's bank kept the debit")
		}
		switch state {
		case openupiv1.TxnState_TXN_STATE_SUCCESS:
			if len(kinds) == 0 {
				return rec(OutcomeReject, RemedyNone, "the payment completed and both banks agree the beneficiary was credited")
			}
		case openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.TxnState_TXN_STATE_REVERSED:
			if len(kinds) == 0 {
				return rec(OutcomeReject, RemedyNone, "the payment did not complete and the payer's bank released the hold")
			}
		}
		return rec(OutcomeNeedsReview, RemedyNone, "the transaction is unfinished or the records conflict")
	case ReasonWrongAmount:
		if _, ok := kinds[reconciliation.KindAmountMismatch]; ok {
			r := RemedyRemitter
			if settled {
				r = RemedySettlement
			}
			return rec(OutcomeUphold, r, "the banks and the switch disagree on the amount")
		}
		if settled && len(kinds) == 0 {
			return rec(OutcomeReject, RemedyNone, "the amount is the same at the switch and at both banks")
		}
	}
	return rec(OutcomeNeedsReview, RemedyNone, "this kind of complaint needs a person to look at it")
}

// Decision is a person's ruling.
type Decision struct {
	Outcome Outcome // OutcomeUphold or OutcomeReject
	Remedy  Remedy  // for an upheld dispute; defaults to the triage remedy
	By      string
	Note    string
}

// Decide records a person's ruling. The decider must not be the person who
// raised the dispute. An upheld dispute that needs an inter-bank refund
// publishes a settlement adjustment and is complete; one refunded by the
// remitter waits for ConfirmRefund.
func (s *Service) Decide(ctx context.Context, id string, dec Decision) (Dispute, error) {
	d, err := s.store.Get(ctx, id)
	if err != nil {
		return Dispute{}, err
	}
	if d.Status != StatusInvestigating {
		return Dispute{}, fmt.Errorf("%w: %s", ErrBadState, d.Status)
	}
	if strings.TrimSpace(dec.By) == "" || strings.EqualFold(strings.TrimSpace(dec.By), strings.TrimSpace(d.RaisedBy)) {
		return Dispute{}, ErrSamePerson
	}
	now := s.now()
	switch dec.Outcome {
	case OutcomeReject:
		d.Status = StatusRejected
		d.History = append(d.History, Entry{At: now, By: dec.By, What: "rejected: " + dec.Note})
		if won, err := s.store.SaveFrom(ctx, d, StatusInvestigating); err != nil {
			return d, err
		} else if !won {
			return Dispute{}, fmt.Errorf("%w: decided by someone else first", ErrBadState)
		}
		s.disarm(ctx, d.ID)
		return d, nil
	case OutcomeUphold:
		remedy := dec.Remedy
		if remedy == RemedyNone && d.Recommendation != nil {
			remedy = d.Recommendation.Remedy
		}
		if remedy == RemedyNone {
			return Dispute{}, fmt.Errorf("dispute: upholding needs a remedy")
		}
		before := d
		d.Remedy = remedy
		d.History = append(d.History, Entry{At: now, By: dec.By, What: "upheld: " + dec.Note})
		if remedy == RemedySettlement {
			d.Status = StatusRefunded
			d.History = append(d.History, Entry{At: now, By: "settlement", What: "adjustment queued for the next cycle"})
		} else {
			d.Status = StatusUpheld
			d.DueAt = now.Add(s.cfg.RefundWithin)
		}
		// Claim the ruling first: of two people deciding at once only one gets past
		// here, so only one can publish the adjustment (money moves on it).
		if won, err := s.store.SaveFrom(ctx, d, StatusInvestigating); err != nil {
			return d, err
		} else if !won {
			return Dispute{}, fmt.Errorf("%w: decided by someone else first", ErrBadState)
		}
		if remedy == RemedySettlement {
			if err := s.publishAdjustment(ctx, d, now); err != nil {
				// Give the claim back so the ruling can be made again. The adjustment's id is
				// the dispute's, so a repeat is ignored by settlement.
				if back, rerr := s.store.SaveFrom(ctx, before, d.Status); rerr != nil || !back {
					return d, fmt.Errorf("dispute: the adjustment was not published (%v) and the claim could not be undone: %v", err, rerr)
				}
				return Dispute{}, err
			}
		}
		if d.Status.Terminal() {
			s.disarm(ctx, d.ID)
		} else {
			s.arm(ctx, d.ID, d.DueAt) // a new stage has a new due time
		}
		return d, nil
	}
	return Dispute{}, ErrBadDecision
}

// ConfirmRefund records that the remitter bank refunded its customer.
func (s *Service) ConfirmRefund(ctx context.Context, id, by string) (Dispute, error) {
	d, err := s.store.Get(ctx, id)
	if err != nil {
		return Dispute{}, err
	}
	if d.Status != StatusUpheld {
		return Dispute{}, fmt.Errorf("%w: %s", ErrBadState, d.Status)
	}
	d.Status = StatusRefunded
	d.History = append(d.History, Entry{At: s.now(), By: by, What: "refund confirmed by the remitter bank"})
	if won, err := s.store.SaveFrom(ctx, d, StatusUpheld); err != nil {
		return d, err
	} else if !won {
		return Dispute{}, fmt.Errorf("%w: changed by someone else first", ErrBadState)
	}
	s.disarm(ctx, d.ID)
	return d, nil
}

// publishAdjustment sends the refund to settlement: the beneficiary bank,
// which received the money, pays it back to the remitter bank. The id is the
// dispute id, so a repeat is ignored by settlement.
func (s *Service) publishAdjustment(ctx context.Context, d Dispute, at time.Time) error {
	val, err := proto.Marshal(&openupiv1.Adjustment{
		AdjustmentId: "disp-" + d.ID, FromBank: d.Beneficiary, ToBank: d.Remitter,
		Amount: &openupiv1.Amount{MinorUnits: d.Amount, Currency: "INR"}, Reference: "dispute " + d.ID, At: timestamppb.New(at),
	})
	if err != nil {
		return err
	}
	return s.bus.Publish(ctx, eventbus.Message{Topic: eventbus.TopicSettlementAdj, Key: "disp-" + d.ID, Value: val})
}

// Escalate escalates one dispute if it is unfinished, past its due date and not
// yet escalated. It is what a dispute's timer calls, and it is safe to call at
// any time: early, late, or twice. If the dispute's due time has moved later
// since the timer was armed, it re-arms for the new time and does nothing else.
func (s *Service) Escalate(ctx context.Context, id string) (escalated bool, err error) {
	d, err := s.store.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil // gone; nothing to escalate
		}
		return false, err
	}
	return s.escalateIfDue(ctx, d, true)
}

// escalateIfDue escalates d if it is due. rearm says whether a dispute that is
// not yet due should have its timer re-armed (a timer firing early) or be left
// alone (the periodic sweep, which must not signal every dispute every pass).
func (s *Service) escalateIfDue(ctx context.Context, d Dispute, rearm bool) (bool, error) {
	now := s.now()
	if d.Status.Terminal() || d.Escalated {
		return false, nil
	}
	if now.Before(d.DueAt) {
		if rearm {
			s.arm(ctx, d.ID, d.DueAt)
		}
		return false, nil
	}
	d.Escalated = true
	d.History = append(d.History, Entry{At: now, By: "sla", What: fmt.Sprintf("escalated: due %s, still %s", d.DueAt.Format(time.RFC3339), d.Status)})
	if err := s.store.Save(ctx, d); err != nil {
		return false, err
	}
	return true, nil
}

// CheckSLAs escalates every unfinished dispute past its due date, once. It
// returns the disputes it escalated. Timers do this per dispute; this sweep is
// the safety net for disputes whose timer was lost or never armed.
func (s *Service) CheckSLAs(ctx context.Context) ([]Dispute, error) {
	all, err := s.store.List(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []Dispute
	for _, d := range all {
		done, err := s.escalateIfDue(ctx, d, false)
		if err != nil {
			return out, err
		}
		if done {
			d.Escalated = true
			out = append(out, d)
		}
	}
	return out, nil
}

func (s *Service) Get(ctx context.Context, id string) (Dispute, error) { return s.store.Get(ctx, id) }

func (s *Service) List(ctx context.Context, st Status) ([]Dispute, error) {
	return s.store.List(ctx, st)
}

// AddEvidence records what the paid shop says about a dispute (ADR-054). The
// caller names the dispute's transaction (the PSP knows which of its shops'
// payments it is), it is accepted only while the dispute is undecided, and what
// it says is history for the person deciding, never a decision.
func (s *Service) AddEvidence(ctx context.Context, id, txnID, by, text string) (Dispute, error) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 1000 {
		return Dispute{}, fmt.Errorf("%w: evidence is 1 to 1000 characters", ErrBadState)
	}
	for try := 0; try < 3; try++ {
		d, err := s.store.Get(ctx, id)
		if err != nil {
			return Dispute{}, err
		}
		if d.TxnID != txnID {
			return Dispute{}, ErrNotFound // a dispute about another payment does not exist for this caller
		}
		if d.Status.Terminal() || d.Status == StatusUpheld {
			return Dispute{}, fmt.Errorf("%w: %s", ErrBadState, d.Status)
		}
		from := d.Status
		d.History = append(d.History, Entry{At: s.now(), By: "shop:" + by, What: "evidence: " + text})
		won, err := s.store.SaveFrom(ctx, d, from)
		if err != nil {
			return Dispute{}, err
		}
		if won {
			return d, nil
		}
	}
	return Dispute{}, fmt.Errorf("%w: the dispute is changing; try again", ErrBadState)
}

// ForTxns lists the disputes about the given transactions, newest first.
func (s *Service) ForTxns(ctx context.Context, txns []string) ([]Dispute, error) {
	want := map[string]bool{}
	for _, t := range txns {
		want[t] = true
	}
	all, err := s.store.List(ctx, "")
	if err != nil {
		return nil, err
	}
	out := []Dispute{}
	for _, d := range all {
		if want[d.TxnID] {
			out = append(out, d)
		}
	}
	return out, nil
}
