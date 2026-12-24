// Package txnstate is the transaction state machine (ADR-012).
//
// All legal transitions live in one table. The orchestrator asks Next for the
// new state and persists the transition; nothing else decides what is legal.
package txnstate

import (
	"errors"
	"fmt"
)

// State is a transaction state.
type State uint8

const (
	Initiated State = iota + 1
	Validated
	DebitHeld
	CreditSent
	Captured
	Success
	Declined
	Failed
	Deemed
	ReversalPending
	Reversing
	Reversed
)

var stateNames = map[State]string{
	Initiated:       "INITIATED",
	Validated:       "VALIDATED",
	DebitHeld:       "DEBIT_HELD",
	CreditSent:      "CREDIT_SENT",
	Captured:        "CAPTURED",
	Success:         "SUCCESS",
	Declined:        "DECLINED",
	Failed:          "FAILED",
	Deemed:          "DEEMED",
	ReversalPending: "REVERSAL_PENDING",
	Reversing:       "REVERSING",
	Reversed:        "REVERSED",
}

func (s State) String() string {
	if n, ok := stateNames[s]; ok {
		return n
	}
	return fmt.Sprintf("State(%d)", uint8(s))
}

// States lists every state in declaration order.
func States() []State {
	out := make([]State, 0, len(stateNames))
	for s := Initiated; s <= Reversed; s++ {
		out = append(out, s)
	}
	return out
}

// IsTerminal reports whether no event can leave the state.
func (s State) IsTerminal() bool {
	switch s {
	case Success, Declined, Failed, Reversed:
		return true
	}
	return false
}

// Event is something that happened to a transaction.
type Event uint8

const (
	// EvValidate: payee is valid and risk and limits passed.
	EvValidate Event = iota + 1
	// EvDecline: risk, limits or the payee VPA check said no, before any money moved.
	EvDecline
	// EvDebitHeld: the remitter bank placed the hold.
	EvDebitHeld
	// EvDebitRejected: the remitter bank refused the debit.
	EvDebitRejected
	// EvCreditSent: the credit request went to the beneficiary bank.
	EvCreditSent
	// EvCreditConfirmed: the beneficiary bank posted the credit.
	EvCreditConfirmed
	// EvCaptureDone: the remitter bank captured the hold.
	EvCaptureDone
	// EvTimeout: a bank leg did not answer in time. An outcome, not an error.
	EvTimeout
	// EvCreditFailed: the beneficiary bank refused or failed the credit.
	EvCreditFailed
	// EvCheckCredited: CheckTxn shows the credit was posted.
	EvCheckCredited
	// EvCheckNotCredited: CheckTxn shows the debit hold exists but no credit.
	EvCheckNotCredited
	// EvCheckNoDebit: CheckTxn shows the remitter bank never placed a hold.
	EvCheckNoDebit
	// EvReversalStarted: ReqReversal was sent to the remitter bank.
	EvReversalStarted
	// EvReversalDone: the remitter bank acknowledged the reversal.
	EvReversalDone
)

var eventNames = map[Event]string{
	EvValidate:         "VALIDATE",
	EvDecline:          "DECLINE",
	EvDebitHeld:        "DEBIT_HELD",
	EvDebitRejected:    "DEBIT_REJECTED",
	EvCreditSent:       "CREDIT_SENT",
	EvCreditConfirmed:  "CREDIT_CONFIRMED",
	EvCaptureDone:      "CAPTURE_DONE",
	EvTimeout:          "TIMEOUT",
	EvCreditFailed:     "CREDIT_FAILED",
	EvCheckCredited:    "CHECK_CREDITED",
	EvCheckNotCredited: "CHECK_NOT_CREDITED",
	EvCheckNoDebit:     "CHECK_NO_DEBIT",
	EvReversalStarted:  "REVERSAL_STARTED",
	EvReversalDone:     "REVERSAL_DONE",
}

func (e Event) String() string {
	if n, ok := eventNames[e]; ok {
		return n
	}
	return fmt.Sprintf("Event(%d)", uint8(e))
}

// ErrInvalidTransition is returned when an event is not legal in a state.
var ErrInvalidTransition = errors.New("txnstate: invalid transition")

// transitions is the whole state machine.
var transitions = map[State]map[Event]State{
	Initiated: {
		EvValidate: Validated,
		EvDecline:  Declined,
	},
	Validated: {
		EvDebitHeld:     DebitHeld,
		EvDebitRejected: Failed,
		EvTimeout:       Deemed, // the debit request got no answer
	},
	DebitHeld: {
		EvCreditSent: CreditSent,
		// The process that placed the hold went away before sending the credit,
		// or before recording that it had (ADR-019). Whether the credit was sent is
		// not known, so the outcome is DEEMED and CheckTxn decides.
		EvTimeout: Deemed,
	},
	CreditSent: {
		EvCreditConfirmed: Captured,
		EvCreditFailed:    ReversalPending,
		EvTimeout:         Deemed,
	},
	Captured: {
		EvCaptureDone: Success,
	},
	Deemed: {
		EvCheckCredited:    Captured,
		EvCheckNotCredited: ReversalPending,
		EvCheckNoDebit:     Failed,
	},
	ReversalPending: {
		EvReversalStarted: Reversing,
	},
	Reversing: {
		EvReversalDone: Reversed,
	},
}

// Next returns the state reached by applying e in s.
func Next(s State, e Event) (State, error) {
	if to, ok := transitions[s][e]; ok {
		return to, nil
	}
	return s, fmt.Errorf("%w: %s in %s", ErrInvalidTransition, e, s)
}

// Allowed returns the events legal in s, in declaration order.
func Allowed(s State) []Event {
	var out []Event
	for e := EvValidate; e <= EvReversalDone; e++ {
		if _, ok := transitions[s][e]; ok {
			out = append(out, e)
		}
	}
	return out
}
