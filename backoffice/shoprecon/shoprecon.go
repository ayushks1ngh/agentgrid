// Package shoprecon reconciles the merchant gateway's orders with what the switch and settlement say
// happened (ADR-032, ADR-035). For every payment a PSP made for an order it asks three questions: does
// the switch agree it happened, for the same amount; has it been settled between the banks; and does a
// refund's outcome agree. Every disagreement becomes an exception, with the same life as the exceptions
// the bank reconciliation raises, which a person (or the triage agent's proposal, approved by a person)
// then looks at. It changes nothing itself: it reads the PSP, the switch's projection and the
// settlement store, and writes only exceptions. Money is never moved by this package.
package shoprecon

import (
	"context"
	"fmt"
	"strings"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/gatewayops"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
)

// The kinds this package raises. They share a prefix so a re-run can tell its own exceptions from the
// bank reconciliation's.
const (
	// The PSP says an order was paid and the switch has no record of the payment.
	KindPaidUnknownToSwitch reconciliation.Kind = "SHOP_PAID_UNKNOWN_TO_SWITCH"
	// The PSP says paid; the switch says something other than SUCCESS.
	KindPaidSwitchDisagrees reconciliation.Kind = "SHOP_PAID_SWITCH_DISAGREES"
	// The amounts differ between the order and the switch's payment.
	KindAmountMismatch reconciliation.Kind = "SHOP_AMOUNT_MISMATCH"
	// The switch says a payment succeeded and the PSP's order does not show it paid: the customer was
	// charged and the shop has not been told.
	KindMoneyMovedOrderUnpaid reconciliation.Kind = "SHOP_MONEY_MOVED_ORDER_UNPAID"
	// The switch says SUCCESS and the payment is not in any settlement cycle after the grace.
	KindNotSettled reconciliation.Kind = "SHOP_NOT_SETTLED"
	// The settled amount differs from the order's.
	KindSettledAmountMismatch reconciliation.Kind = "SHOP_SETTLED_AMOUNT_MISMATCH"
	// A refund's outcome differs between the PSP and the switch.
	KindRefundDisagrees reconciliation.Kind = "SHOP_REFUND_DISAGREES"
)

const prefix = "SHOP_"

// Orders reads the PSPs' orders.
type Orders interface {
	Orders(ctx context.Context, since time.Time) []gatewayops.PSPOrders
}

// Switch is the switch's view of a payment (the back office's projection of txn.events).
type Switch interface {
	Get(txnID string) (reconciliation.View, bool)
}

// Settled looks a payment up in settlement.
type Settled interface {
	Lookup(ctx context.Context, txnID string) (settlement.Entry, bool, error)
}

// Reconciler compares the three.
type Reconciler struct {
	Orders Orders
	Switch Switch
	Settle Settled
	Store  reconciliation.ExceptionStore
	Now    func() time.Time
	// Window is how far back orders are looked at (default 7 days).
	Window time.Duration
	// Grace is how long a difference may last before it is raised: callbacks and events arrive a moment
	// apart, and a finding that heals itself in a minute is noise (default 10 minutes).
	Grace time.Duration
	// SettleGrace is how long after a payment succeeded it must be in settlement (default 3 hours: a
	// cycle plus its close).
	SettleGrace time.Duration
}

// Summary is what one run did.
type Summary struct {
	Orders     int
	Raised     int
	Cleared    int
	Unreadable []string // PSPs that could not be read; nothing was cleared in that case
}

type finding struct {
	kind    reconciliation.Kind
	txn     string
	merch   string
	amount  int64
	detail  string
	account string // the shop, for the exception's Bank field
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func def(d, x time.Duration) time.Duration {
	if d == 0 {
		return x
	}
	return d
}

// Run reads the orders, raises an exception for each disagreement and clears the ones it raised before
// that no longer hold. If any PSP could not be read it raises what it found and clears nothing: a gap in
// what it saw is not evidence that a problem went away.
func (r *Reconciler) Run(ctx context.Context) (Summary, error) {
	now := r.now()
	window, grace, settleGrace := def(r.Window, 7*24*time.Hour), def(r.Grace, 10*time.Minute), def(r.SettleGrace, 3*time.Hour)
	var sum Summary
	var found []finding
	seenTxn := map[string]bool{}

	for _, p := range r.Orders.Orders(ctx, now.Add(-window)) {
		if p.Error != "" {
			sum.Unreadable = append(sum.Unreadable, p.PSP)
			continue
		}
		for _, o := range p.Orders {
			sum.Orders++
			for _, at := range o.Payments {
				seenTxn[at.TxnID] = true
			}
			for _, rf := range o.Refunds {
				seenTxn[rf.TxnID] = true
			}
			if now.Sub(o.CreatedAt) < grace {
				continue // too new to judge: events and callbacks are still arriving
			}
			found = append(found, r.order(ctx, o, now, grace, settleGrace)...)
		}
	}

	for _, f := range found {
		e := reconciliation.Exception{ID: f.txn + "/" + string(f.kind) + "/" + f.account, TxnID: f.txn, Kind: f.kind, Bank: f.account, Amount: f.amount,
			Action: reconciliation.ActionInvestigate, Detail: f.detail}
		if err := r.Store.Upsert(ctx, e); err != nil {
			return sum, err
		}
		sum.Raised++
	}
	if len(sum.Unreadable) > 0 {
		return sum, nil
	}
	still := map[string]bool{}
	for _, f := range found {
		still[f.txn+"/"+string(f.kind)+"/"+f.account] = true
	}
	open, err := r.Store.List(ctx, reconciliation.StatusOpen)
	if err != nil {
		return sum, err
	}
	for _, e := range open {
		if strings.HasPrefix(string(e.Kind), prefix) && seenTxn[e.TxnID] && !still[e.ID] {
			if err := r.Store.Resolve(ctx, e.ID, "no longer present on re-run", now); err != nil {
				return sum, err
			}
			sum.Cleared++
		}
	}
	return sum, nil
}

func inr(minor int64) string { return fmt.Sprintf("%d.%02d", minor/100, minor%100) }

func (r *Reconciler) order(ctx context.Context, o gatewayops.Order, now time.Time, grace, settleGrace time.Duration) []finding {
	var out []finding
	acct := "shop:" + o.MerchantID
	where := fmt.Sprintf("order %s of %s", o.OrderRef, o.Merchant)
	add := func(k reconciliation.Kind, txn string, amount int64, detail string) {
		out = append(out, finding{kind: k, txn: txn, merch: o.Merchant, amount: amount, detail: where + ": " + detail, account: acct})
	}
	for _, at := range o.Payments {
		v, known := r.Switch.Get(at.TxnID)
		switch {
		case at.State == "SUCCESS":
			switch {
			case !known:
				add(KindPaidUnknownToSwitch, at.TxnID, o.AmountPaise, "the PSP says this payment succeeded and the switch has no record of it")
			case v.State != openupiv1.TxnState_TXN_STATE_SUCCESS:
				add(KindPaidSwitchDisagrees, at.TxnID, o.AmountPaise, fmt.Sprintf("the PSP says paid, the switch says %s", strings.TrimPrefix(v.State.String(), "TXN_STATE_")))
			case v.Amount != o.AmountPaise:
				add(KindAmountMismatch, at.TxnID, o.AmountPaise, fmt.Sprintf("the order is for %s and the switch moved %s", inr(o.AmountPaise), inr(v.Amount)))
			default:
				if now.Sub(v.UpdatedAt) >= settleGrace {
					e, ok, err := r.Settle.Lookup(ctx, at.TxnID)
					switch {
					case err != nil:
						// A settlement store that cannot answer is not a finding about the payment.
					case !ok:
						add(KindNotSettled, at.TxnID, o.AmountPaise, fmt.Sprintf("succeeded at the switch %s ago and is in no settlement cycle", now.Sub(v.UpdatedAt).Round(time.Minute)))
					case e.Amount != o.AmountPaise:
						add(KindSettledAmountMismatch, at.TxnID, o.AmountPaise, fmt.Sprintf("the order is for %s and cycle %s settled %s", inr(o.AmountPaise), e.CycleID, inr(e.Amount)))
					}
				}
			}
		case known && v.State == openupiv1.TxnState_TXN_STATE_SUCCESS && now.Sub(v.UpdatedAt) >= grace:
			// The switch moved the money; the PSP never recorded success for this attempt.
			add(KindMoneyMovedOrderUnpaid, at.TxnID, v.Amount, fmt.Sprintf("the switch says this payment of %s succeeded and the PSP has it as %s (the order is %s)", inr(v.Amount), at.State, o.Status))
		}
	}
	for _, rf := range o.Refunds {
		v, known := r.Switch.Get(rf.TxnID)
		sw := known && v.State == openupiv1.TxnState_TXN_STATE_SUCCESS
		switch {
		case rf.Status == "PROCESSED" && !sw:
			state := "has no record of it"
			if known {
				state = "says " + strings.TrimPrefix(v.State.String(), "TXN_STATE_")
			}
			add(KindRefundDisagrees, rf.TxnID, rf.AmountPaise, fmt.Sprintf("refund %s of %s is PROCESSED at the PSP and the switch %s", rf.RefundID, inr(rf.AmountPaise), state))
		case rf.Status == "FAILED" && sw && now.Sub(v.UpdatedAt) >= grace:
			add(KindRefundDisagrees, rf.TxnID, rf.AmountPaise, fmt.Sprintf("refund %s of %s is FAILED at the PSP and the switch says it succeeded: the customer was paid back and the shop's record says not", rf.RefundID, inr(rf.AmountPaise)))
		}
	}
	return out
}
