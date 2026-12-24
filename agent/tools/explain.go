package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/ayushks1ngh/npci/agent/policy"
)

// meaning says, for each state, what it means and what a person may safely do.
// It encodes the project's rules: a timeout is DEEMED, never failed; a payment
// that might have moved money is never paid again, only checked.
var meaning = map[string][2]string{
	"INITIATED":        {"The switch accepted the request and has not yet checked it.", "Wait; it moves on by itself."},
	"VALIDATED":        {"Both addresses resolved and risk passed. No money has moved.", "Wait; it moves on by itself."},
	"DEBIT_HELD":       {"The payer's bank has put a hold on the amount. The money is reserved, not yet paid.", "Wait. If it stays here, the switch recovers it; do not ask the payer to pay again."},
	"CREDIT_SENT":      {"The payee's bank has been asked to credit. The answer has not been settled yet.", "Wait. If it stays here, the switch recovers it; do not ask the payer to pay again."},
	"CAPTURED":         {"The credit is done and the payer's hold is being turned into a debit.", "Wait; it is about to finish."},
	"SUCCESS":          {"The payment is complete: debited and credited.", "Nothing to do."},
	"DECLINED":         {"The payment was refused before any money moved.", "The payer may try again as a new payment."},
	"FAILED":           {"The payment ended without money moving.", "The payer may try again as a new payment."},
	"DEEMED":           {"No bank answer arrived in time, so the outcome is not known yet. This is not a failure and the money may have moved.", "Do not pay again. Check the status again later; the switch is resolving it."},
	"REVERSAL_PENDING": {"The payment is being undone and the reversal has not started.", "Wait; the money is returned to the payer when it completes."},
	"REVERSING":        {"A reversal is in progress.", "Wait; the money is returned to the payer when it completes."},
	"REVERSED":         {"The payment was undone and the payer has the money back.", "Nothing to do."},
}

// Explanation is the result of explain_transaction. Everything in it comes
// from records; none of it is generated.
type Explanation struct {
	Transaction  TxnOut         `json:"transaction"`
	Meaning      string         `json:"meaning"`
	SafeNextStep string         `json:"safeNextStep"`
	Final        bool           `json:"final"`
	Exceptions   []ExceptionOut `json:"exceptions"`
	Disputes     []DisputeOut   `json:"disputes"`
	Attention    []string       `json:"attention"`
	Timeline     []StepOut      `json:"timeline"`
}

var final = map[string]bool{"SUCCESS": true, "DECLINED": true, "FAILED": true, "REVERSED": true}

func explainTool(c Console, getTxn func(context.Context, string) (txnView, error)) Tool {
	return Tool{
		Name: "explain_transaction", Effect: policy.Read, Schema: json.RawMessage(idSchema),
		Description: "Explain a payment: its state in plain words, what is safe to do next, and any open exceptions or disputes about it. Built from records only.",
		Run: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				ID string `json:"id"`
			}
			if err := decode(args, &in); err != nil || in.ID == "" {
				return nil, ErrBadArgs
			}
			v, err := getTxn(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			state := shortState(v.State)
			m, ok := meaning[state]
			if !ok {
				m = [2]string{"The state " + state + " is not one this tool knows.", "Ask a person."}
			}
			ex := Explanation{Transaction: txnOut(v), Meaning: m[0], SafeNextStep: m[1], Final: final[state],
				Exceptions: []ExceptionOut{}, Disputes: []DisputeOut{}, Attention: []string{}, Timeline: []StepOut{}}

			if tl, err := timeline(ctx, c, v.TxnID); err == nil {
				ex.Timeline = tl
			} else if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			var es []exceptionView
			if err := c.Get(ctx, "/api/exceptions", nil, &es); err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			for _, e := range es {
				if e.TxnID != v.TxnID {
					continue
				}
				ex.Exceptions = append(ex.Exceptions, excOut(e))
				if e.Status == "OPEN" {
					ex.Attention = append(ex.Attention, "Open exception "+e.Kind+" ("+e.Detail+"); a person may need to act.")
				}
			}
			var ds []disputeView
			if err := c.Get(ctx, "/api/disputes", url.Values{}, &ds); err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			for _, d := range ds {
				if d.TxnID != v.TxnID {
					continue
				}
				ex.Disputes = append(ex.Disputes, disputeOut(d, false))
				if d.Status != "REFUNDED" && d.Status != "REJECTED" && d.Escalated {
					ex.Attention = append(ex.Attention, "Dispute "+d.ID+" is past its due time and escalated.")
				}
			}
			if !ex.Final && state != "DEEMED" && len(ex.Exceptions) == 0 {
				ex.Attention = append(ex.Attention, "Not final yet; check again shortly.")
			}
			return ex, nil
		},
	}
}
