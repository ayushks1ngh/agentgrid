package reconciliation

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
)

// BankEntry is a bank's record of one transaction.
type BankEntry struct {
	TxnID                                        string
	HoldPlaced, CreditPosted, Captured, Reversed bool
	HoldMinor, CreditMinor                       int64
	FirstSeen                                    time.Time
}

// Reporter fetches a bank's report for a window of first-seen times.
type Reporter interface {
	Report(ctx context.Context, bankID string, from, to time.Time) ([]BankEntry, error)
}

// Resumer asks the switch to finish a transaction it can finish by itself.
type Resumer interface {
	Resume(ctx context.Context, txnID string) error
}

// Config tunes a Reconciler.
type Config struct {
	// Grace is how long an unfinished transaction is left alone before it is
	// reported. It keeps in-flight payments out of the results.
	Grace time.Duration
	// Banks lists every participant bank. Their reports are always fetched, so
	// a transaction only a bank knows about is found even when the switch has
	// no records in the window.
	Banks []string
	// Margin widens the window used to fetch bank reports, because a bank sees
	// a transaction before the switch records its final state.
	Margin time.Duration
}

// Reconciler runs the comparison.
type Reconciler struct {
	cfg      Config
	proj     *Projection
	reporter Reporter
	store    ExceptionStore
	resumer  Resumer
	now      func() time.Time
}

func New(cfg Config, proj *Projection, rep Reporter, store ExceptionStore, resumer Resumer, now func() time.Time) *Reconciler {
	if cfg.Grace == 0 {
		cfg.Grace = time.Hour
	}
	if cfg.Margin == 0 {
		cfg.Margin = 24 * time.Hour
	}
	if now == nil {
		now = time.Now
	}
	return &Reconciler{cfg: cfg, proj: proj, reporter: rep, store: store, resumer: resumer, now: now}
}

// Summary is the result of one run.
type Summary struct {
	Checked    int // transactions compared
	Matched    int
	Exceptions int // open exceptions found by this run
	Cleared    int // earlier exceptions that no longer apply
}

// Run reconciles transactions last updated in [from, to).
func (r *Reconciler) Run(ctx context.Context, from, to time.Time) (Summary, error) {
	views := r.proj.Between(from, to)

	banks := map[string]bool{}
	for _, b := range r.cfg.Banks {
		banks[b] = true
	}
	for _, v := range views {
		banks[v.Remitter], banks[v.Beneficiary] = true, true
	}
	delete(banks, "")
	reports := map[string]map[string]BankEntry{}
	for b := range banks {
		entries, err := r.reporter.Report(ctx, b, from.Add(-r.cfg.Margin), to.Add(r.cfg.Margin))
		if err != nil {
			return Summary{}, fmt.Errorf("reconciliation: report from %s: %w", b, err)
		}
		m := map[string]BankEntry{}
		for _, e := range entries {
			m[e.TxnID] = e
		}
		reports[b] = m
	}

	found := map[string]Exception{}
	add := func(e Exception) { found[e.ID] = e }
	sum := Summary{}
	for _, v := range views {
		var rem, ben *BankEntry
		if e, ok := reports[v.Remitter][v.TxnID]; ok {
			rem = &e
		}
		if e, ok := reports[v.Beneficiary][v.TxnID]; ok {
			ben = &e
		}
		exs := r.classify(v, rem, ben)
		sum.Checked++
		if len(exs) == 0 {
			sum.Matched++
		}
		for _, e := range exs {
			e.OpenedAt = r.now()
			add(e)
		}
	}
	// Transactions a bank has and the switch never recorded.
	for bank, m := range reports {
		for id, e := range m {
			if e.FirstSeen.Before(from) || !e.FirstSeen.Before(to) {
				continue
			}
			if _, known := r.proj.Get(id); !known {
				add(Exception{
					ID: exID(id, KindOrphan, bank), TxnID: id, Kind: KindOrphan, Bank: bank, OpenedAt: r.now(),
					Amount: max(e.HoldMinor, e.CreditMinor), Action: ActionInvestigate,
					Detail: "the bank has this transaction but the switch has no record of it",
				})
			}
		}
	}

	for _, e := range found {
		if err := r.store.Upsert(ctx, e); err != nil {
			return sum, err
		}
	}
	sum.Exceptions = len(found)

	// Anything open for a transaction in this window that is no longer found has cleared.
	open, err := r.store.List(ctx, StatusOpen)
	if err != nil {
		return sum, err
	}
	inWindow := map[string]bool{}
	for _, v := range views {
		inWindow[v.TxnID] = true
	}
	for _, e := range open {
		if e.Kind == KindNeedsAttention {
			// A run cannot see why a payment is stuck, so it must not clear this just
			// because it did not re-find it. It clears when the payment is final.
			if v, ok := r.proj.Get(e.TxnID); ok && isFinal(v.State) {
				if err := r.store.Resolve(ctx, e.ID, "the payment reached a final state", r.now()); err != nil {
					return sum, err
				}
				sum.Cleared++
			}
			continue
		}
		if _, still := found[e.ID]; still {
			continue
		}
		if inWindow[e.TxnID] || e.Kind == KindOrphan {
			if err := r.store.Resolve(ctx, e.ID, "no longer present on re-run", r.now()); err != nil {
				return sum, err
			}
			sum.Cleared++
		}
	}
	return sum, nil
}

func exID(txn string, k Kind, bank string) string { return txn + "/" + string(k) + "/" + bank }

// classify turns one transaction and the two bank records into exceptions.
func (r *Reconciler) classify(v View, rem, ben *BankEntry) []Exception {
	ex := func(k Kind, bank string, action Action, amount int64, detail string) Exception {
		return Exception{ID: exID(v.TxnID, k, bank), TxnID: v.TxnID, Kind: k, Bank: bank, Action: action, Amount: amount, Detail: detail}
	}
	var out []Exception
	switch v.State {
	case openupiv1.TxnState_TXN_STATE_SUCCESS:
		switch {
		case rem == nil || !rem.HoldPlaced:
			out = append(out, ex(KindMissingCapture, v.Remitter, ActionRefundPayer, v.Amount, "switch says SUCCESS but the remitter has no hold"))
		case rem.Reversed:
			out = append(out, ex(KindMissingCapture, v.Remitter, ActionInvestigate, v.Amount, "switch says SUCCESS but the remitter reversed the debit"))
		case !rem.Captured:
			out = append(out, ex(KindMissingCapture, v.Remitter, ActionInvestigate, v.Amount, "switch says SUCCESS but the remitter never captured the hold"))
		case rem.HoldMinor != v.Amount:
			out = append(out, ex(KindAmountMismatch, v.Remitter, ActionInvestigate, v.Amount, fmt.Sprintf("switch %d, remitter %d", v.Amount, rem.HoldMinor)))
		}
		switch {
		case ben == nil || !ben.CreditPosted:
			out = append(out, ex(KindMissingCredit, v.Beneficiary, ActionInvestigate, v.Amount, "switch says SUCCESS but the beneficiary bank has no credit"))
		case ben.CreditMinor != v.Amount:
			out = append(out, ex(KindAmountMismatch, v.Beneficiary, ActionInvestigate, v.Amount, fmt.Sprintf("switch %d, beneficiary %d", v.Amount, ben.CreditMinor)))
		}

	case openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.TxnState_TXN_STATE_REVERSED:
		if ben != nil && ben.CreditPosted {
			out = append(out, ex(KindCreditOnFailed, v.Beneficiary, ActionReverseCredit, ben.CreditMinor, fmt.Sprintf("switch says %s but the beneficiary was credited", v.State)))
		}
		if rem != nil && rem.HoldPlaced && !rem.Reversed {
			if rem.Captured {
				out = append(out, ex(KindDebitOnFailed, v.Remitter, ActionRefundPayer, rem.HoldMinor, fmt.Sprintf("switch says %s but the payer was debited", v.State)))
			} else {
				out = append(out, ex(KindHoldLeftOpen, v.Remitter, ActionReleaseHold, rem.HoldMinor, fmt.Sprintf("switch says %s but the hold is still open", v.State)))
			}
		}

	case openupiv1.TxnState_TXN_STATE_DEEMED:
		if r.now().Sub(v.UpdatedAt) >= r.cfg.Grace {
			out = append(out, ex(KindDeemed, v.Remitter, ActionResume, v.Amount, "still DEEMED after the grace period"))
		}
	default:
		if r.now().Sub(v.UpdatedAt) >= r.cfg.Grace {
			out = append(out, ex(KindStuck, v.Remitter, ActionResume, v.Amount, fmt.Sprintf("in %s after the grace period", v.State)))
		}
	}
	return out
}

// AutoResolve asks the switch to resume every open exception whose action is
// ActionResume. Run Reconcile again afterwards: resolved ones clear themselves.
func (r *Reconciler) AutoResolve(ctx context.Context) (attempted int, err error) {
	open, err := r.store.List(ctx, StatusOpen)
	if err != nil {
		return 0, err
	}
	var ids []string
	for _, e := range open {
		if e.Action == ActionResume {
			ids = append(ids, e.TxnID)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		attempted++
		if e := r.resumer.Resume(ctx, id); e != nil && err == nil {
			err = e
		}
	}
	return attempted, err
}

// HandleAttention consumes txn.attention. The exception's id is stable, so the
// switch repeating the note while the problem lasts refreshes one exception
// instead of opening many. The exception needs a person: nothing here resumes
// the payment, since the switch is already trying.
func (r *Reconciler) HandleAttention(ctx context.Context, m eventbus.Message) error {
	var a openupiv1.TxnAttention
	if err := proto.Unmarshal(m.Value, &a); err != nil {
		return eventbus.Permanent(err) // never succeeds: parked, not retried for ever and not lost
	}
	if v, ok := r.proj.Get(a.TxnId); ok && isFinal(v.State) {
		return nil // it finished while the note was on its way
	}
	e := Exception{
		ID: exID(a.TxnId, KindNeedsAttention, "switch"), TxnID: a.TxnId, Kind: KindNeedsAttention, Bank: "",
		Action: ActionInvestigate, OpenedAt: a.At.AsTime(),
		Detail: fmt.Sprintf("the switch could not resolve this payment (stuck in %s): %s", short(a.State), a.Reason),
	}
	if v, ok := r.proj.Get(a.TxnId); ok {
		e.Amount = v.Amount
	}
	return r.store.Upsert(ctx, e)
}

func short(s openupiv1.TxnState) string { return strings.TrimPrefix(s.String(), "TXN_STATE_") }

// isFinal reports a payment state that cannot change any more.
func isFinal(s openupiv1.TxnState) bool {
	switch s {
	case openupiv1.TxnState_TXN_STATE_SUCCESS, openupiv1.TxnState_TXN_STATE_DECLINED,
		openupiv1.TxnState_TXN_STATE_FAILED, openupiv1.TxnState_TXN_STATE_REVERSED:
		return true
	}
	return false
}
