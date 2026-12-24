package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
)

// ErrInconsistent means the two banks report facts that cannot both be true,
// for example a credit posted with no debit hold. The transaction is left as
// it is for a person to look at; guessing could create or destroy money.
var ErrInconsistent = errors.New("orchestrator: banks disagree about the transaction")

// resumable are the states Resume knows how to move forward. Every other
// non-terminal state is either mid-flight in Pay or finishes by itself.
var resumable = []txnstate.State{txnstate.Deemed, txnstate.Captured, txnstate.ReversalPending, txnstate.Reversing}

// abandonable are the states a transaction is only in while a Pay is running. If
// one has sat unchanged far longer than any Pay can take, the process that was
// running it is gone (ADR-019).
var abandonable = []txnstate.State{txnstate.Initiated, txnstate.Validated, txnstate.DebitHeld, txnstate.CreditSent}

// Resume moves a stuck transaction forward. It is safe to call at any time and
// from several workers: every bank call is idempotent, and a stale write is
// rejected by the store, which makes the loser stop.
//
//	DEEMED           ask both banks what happened (CheckTxn with fence), then
//	                 capture, reverse or fail accordingly
//	CAPTURED         retry the capture
//	REVERSAL_PENDING retry the reversal
//	REVERSING        retry the reversal
func (o *Orchestrator) Resume(ctx context.Context, id txnid.ID) error {
	t, err := o.store.Get(ctx, id)
	if err != nil {
		return err
	}
	switch t.State {
	case txnstate.Deemed:
		return o.resolveDeemed(ctx, t)
	case txnstate.Captured:
		remitter, err := o.banks.Bank(ctx, t.Payer.BankID)
		if err != nil {
			return err
		}
		if !o.capture(ctx, t, remitter) {
			return fmt.Errorf("orchestrator: capture for %s not yet acknowledged", id)
		}
	case txnstate.ReversalPending, txnstate.Reversing:
		remitter, err := o.banks.Bank(ctx, t.Payer.BankID)
		if err != nil {
			return err
		}
		o.completeReversal(ctx, t, remitter, openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE)
		if t.State != txnstate.Reversed {
			return fmt.Errorf("orchestrator: reversal for %s not yet acknowledged", id)
		}
	}
	return nil
}

// ResumeStuck resumes up to limit transactions that have sat in a resumable
// state for at least minAge. It returns how many reached a different state and
// the first error seen; one failing transaction does not stop the others.
func (o *Orchestrator) ResumeStuck(ctx context.Context, minAge time.Duration, limit int) (moved int, err error) {
	_, moved, err = o.ResumeStuckN(ctx, minAge, limit)
	return moved, err
}

// resolveDeemed asks both banks what they did and finishes the transaction.
//
// Each CheckTxn carries a fence. That is what makes the decision safe: a debit
// or credit that was delayed in the network and arrives after this point is
// refused, so the facts returned here cannot change afterwards.
func (o *Orchestrator) resolveDeemed(ctx context.Context, t *Txn) error {
	remitter, err := o.banks.Bank(ctx, t.Payer.BankID)
	if err != nil {
		return err
	}
	beneficiary, err := o.banks.Bank(ctx, t.Payee.BankID)
	if err != nil {
		return err
	}
	check := func(id string, b Bank) (*openupiv1.CheckTxnResponse, error) {
		var r *openupiv1.CheckTxnResponse
		err := o.leg(ctx, id, "check", func(c context.Context) (e error) {
			r, e = b.CheckTxn(c, &openupiv1.CheckTxnRequest{Header: o.header(t.ID, "check"), Fence: true})
			return e
		})
		if err == nil && r.GetCode() != openupiv1.ResponseCode_RESPONSE_CODE_OK {
			err = fmt.Errorf("orchestrator: CheckTxn answered %s", r.GetCode())
		}
		return r, err
	}
	rem, err := check(t.Payer.BankID, remitter)
	if err != nil {
		return err // no answer: stay DEEMED, try again later
	}
	ben, err := check(t.Payee.BankID, beneficiary)
	if err != nil {
		return err
	}

	// The Debit reply may have been the one that was lost, so take the hold
	// reference from the bank's own record.
	if rem.GetHoldRef() != "" {
		t.HoldRef = rem.GetHoldRef()
	}

	reason := openupiv1.ResponseCode_RESPONSE_CODE_BANK_UNAVAILABLE
	switch {
	case ben.GetCreditPosted() && (!rem.GetHoldPlaced() || rem.GetReversed()):
		// Money credited with no live hold to pay for it.
		return fmt.Errorf("%w: %s", ErrInconsistent, t.ID)

	case !rem.GetHoldPlaced():
		// The remitter never placed a hold and now never will.
		o.apply(ctx, t, txnstate.EvCheckNoDebit, reason)

	case ben.GetCreditPosted():
		// Hold and credit both exist: the payment succeeded. Finish it.
		if !o.apply(ctx, t, txnstate.EvCheckCredited, openupiv1.ResponseCode_RESPONSE_CODE_OK) {
			return fmt.Errorf("orchestrator: could not record resolution of %s", t.ID)
		}
		o.capture(ctx, t, remitter) // idempotent at the bank, so safe even if it already captured

	default:
		// A hold with no credit, and the beneficiary is fenced: release the hold.
		if !o.apply(ctx, t, txnstate.EvCheckNotCredited, reason) {
			return fmt.Errorf("orchestrator: could not record resolution of %s", t.ID)
		}
		o.completeReversal(ctx, t, remitter, reason)
	}
	return nil
}

// RecoverAbandoned deals with transactions whose Pay died with its process: the
// switch was killed, or lost its machine, between two steps. They sit in
// INITIATED, VALIDATED, DEBIT_HELD or CREDIT_SENT and nothing else would ever
// move them, leaving a payer's money on hold or a credit unmatched.
//
// age must be well above the longest a Pay can legitimately take (several bank
// legs); a Pay still running in another replica when its transaction is taken
// over loses safely: its next write is stale and it stops, and a bank call it
// had in flight lands after the fence and is refused (ADR-013).
//
//	INITIATED   nothing has moved (only a read-only ValAdd could have run), so
//	            it is declined
//	the others  money may have moved without being recorded, so the outcome is
//	            DEEMED and the usual fenced CheckTxn resolves it
//
// It returns how many transactions it took over and the first error seen.
func (o *Orchestrator) RecoverAbandoned(ctx context.Context, age time.Duration, limit int) (taken int, err error) {
	ids, err := o.store.Stuck(ctx, abandonable, o.now().Add(-age), limit)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		t, e := o.store.Get(ctx, id)
		if e != nil {
			if err == nil {
				err = e
			}
			continue
		}
		switch t.State {
		case txnstate.Initiated:
			o.decline(ctx, t, openupiv1.ResponseCode_RESPONSE_CODE_INTERNAL)
			taken++
		case txnstate.Validated, txnstate.DebitHeld, txnstate.CreditSent:
			if !o.apply(ctx, t, txnstate.EvTimeout, openupiv1.ResponseCode_RESPONSE_CODE_DEEMED) {
				continue // someone else moved it first
			}
			taken++
			if e := o.resolveDeemed(ctx, t); e != nil {
				if errors.Is(e, ErrInconsistent) {
					o.RaiseAttention(ctx, t.ID.String(), e.Error())
				}
				if err == nil {
					err = e // stays DEEMED; the regular sweep and any recovery process keep trying
				}
			}
		}
	}
	return taken, err
}
