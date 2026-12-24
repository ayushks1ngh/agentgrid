package app

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Drafts for disputes and suggestions for rules (ADR-075). A dispute reply is drafted from the
// shop's own records (the order, when and by whom it was paid, refunds already made, delivery
// details the shop put in metadata, whether the payer passed the phone check) and shaped by the
// dispute's reason; a person edits it and adds it as evidence. Rule suggestions come from
// patterns in the shop's history, each with its backtest; a person makes the rule. Nothing here
// posts evidence, makes a rule or moves money.

// DisputeDraft is a reply prepared for a person to edit and send as evidence.
type DisputeDraft struct {
	DisputeID string   `json:"disputeId"`
	Facts     []string `json:"facts"` // what the shop's records say, one fact per line
	Draft     string   `json:"draft"`
	Missing   []string `json:"missing,omitempty"` // what would make the reply stronger
}

// orderForTxn finds the shop's order a payment belongs to.
func (a *App) orderForTxn(m Merchant, txn string) (Order, bool) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	for _, o := range a.orders {
		if !owns(m, o) {
			continue
		}
		for _, at := range o.Attempts {
			if at.TxnID == txn {
				cp := *o
				cp.Attempts = append([]Attempt(nil), o.Attempts...)
				cp.Refunds = append([]Refund(nil), o.Refunds...)
				cp.Metadata = copyMeta(o.Metadata)
				return cp, true
			}
		}
	}
	return Order{}, false
}

// deliveryKeys are metadata keys a shop may use for proof of delivery.
var deliveryKeys = []string{"tracking", "awb", "courier", "delivery", "delivered", "shipment", "invoice"}

// DraftDisputeReply prepares a reply to one of the shop's disputes.
func (a *App) DraftDisputeReply(ctx context.Context, m Merchant, id string) (DisputeDraft, error) {
	ds, err := a.ShopDisputes(ctx, m)
	if err != nil {
		return DisputeDraft{}, err
	}
	var d *ShopDispute
	for i := range ds {
		if ds[i].ID == id {
			d = &ds[i]
		}
	}
	if d == nil {
		return DisputeDraft{}, ErrNotFound
	}
	o, ok := a.orderForTxn(m, d.TxnID)
	if !ok {
		return DisputeDraft{}, ErrNotFound
	}
	out := DisputeDraft{DisputeID: id}
	fact := func(f string, args ...any) { out.Facts = append(out.Facts, fmt.Sprintf(f, args...)) }
	name := m.Name
	if m.BrandName != "" {
		name = m.BrandName
	}
	amt := FormatMoney(o.Currency, o.Amount) + " " + currencyOf(o.Currency)
	var paidAt time.Time
	for _, at := range o.Attempts {
		if at.TxnID == d.TxnID {
			paidAt = at.At
		}
	}
	fact("Order %s for %s, transaction %s, paid on %s.", o.OrderID, amt, d.TxnID, paidAt.In(shopZone).Format("2 Jan 2006 15:04 MST"))
	if p := payerOf(&o); p != "" {
		fact("Paid from %s.", p)
	}
	if o.Note != "" {
		fact("What was bought, as written on the order: %q.", text(o.Note, 100))
	}
	if o.otp.verified {
		fact("The payer confirmed their phone with a one-time code before paying.")
	}
	var refunded int64
	for _, r := range o.Refunds {
		if r.status() == RefundProcessed {
			refunded += r.Amount
			fact("Refund %s of %s was paid back (transaction %s).", text(r.ID, 64), FormatMoney(o.Currency, r.Amount)+" "+currencyOf(o.Currency), r.TxnID)
		}
	}
	delivery := ""
	for _, k := range deliveryKeys {
		for mk, mv := range o.Metadata {
			if strings.Contains(strings.ToLower(mk), k) && delivery == "" {
				delivery = mk + ": " + text(mv, 120)
			}
		}
	}
	if delivery != "" {
		fact("Delivery record on the order: %s.", delivery)
	}
	reason := strings.ToLower(d.Reason)
	var b strings.Builder
	fmt.Fprintf(&b, "%s responds to this dispute about transaction %s (%s, order %s).\n", name, d.TxnID, amt, o.OrderID)
	switch {
	case refunded >= o.Amount:
		fmt.Fprintf(&b, "The full amount was already refunded to the payer; the refund transactions are listed below. We ask that the dispute be closed in the payer's favour as already settled, with no second credit.\n")
	case strings.Contains(reason, "not received") || strings.Contains(reason, "goods") || strings.Contains(reason, "service") || strings.Contains(reason, "deliver"):
		if delivery != "" {
			fmt.Fprintf(&b, "The goods were delivered: %s. We ask that the dispute be decided for the shop.\n", delivery)
		} else {
			fmt.Fprintf(&b, "The order was fulfilled. [Add proof of delivery or service here: a courier tracking number, a signed delivery note, or messages with the customer.]\n")
			out.Missing = append(out.Missing, "Proof of delivery: put a tracking number in the order's metadata (for example tracking or awb), or attach it in this reply.")
		}
	case strings.Contains(reason, "duplicate") || strings.Contains(reason, "twice"):
		fmt.Fprintf(&b, "This order was paid once: the transaction above is its only successful payment. [If the payer paid for two different orders, give the second order's reference.]\n")
	case strings.Contains(reason, "unauthori") || strings.Contains(reason, "fraud") || strings.Contains(reason, "not me"):
		if o.otp.verified {
			fmt.Fprintf(&b, "The payment was made after the payer confirmed their phone with a one-time code, and with their UPI PIN.\n")
		} else {
			fmt.Fprintf(&b, "The payment was authorised with the payer's UPI PIN in their own app. [Add anything that links the payer to the order: an account, an address, messages.]\n")
			out.Missing = append(out.Missing, "Something that links the payer to the order (an account, a delivery address, messages).")
		}
	case strings.Contains(reason, "refund"):
		if refunded > 0 {
			fmt.Fprintf(&b, "A refund of %s was paid back; the transaction is listed below.\n", FormatMoney(o.Currency, refunded)+" "+currencyOf(o.Currency))
		} else {
			fmt.Fprintf(&b, "No refund has been made for this order. [Say why: no return was received, or the refund is being made now.]\n")
		}
	default:
		fmt.Fprintf(&b, "[Explain the shop's side here.]\n")
	}
	b.WriteString("Records:\n- " + strings.Join(out.Facts, "\n- "))
	out.Draft = b.String()
	return out, nil
}

// RuleSuggestion is a rule the shop's history suggests, with what it would have done.
type RuleSuggestion struct {
	Why      string         `json:"why"`
	Rule     ShopRule       `json:"rule"`
	Backtest map[string]any `json:"backtest"`
}

// SuggestRules looks for patterns in the shop's history worth a rule. Each suggestion is
// backtested on the same history; none is made into a rule here.
func (a *App) SuggestRules(ctx context.Context, m Merchant) ([]RuleSuggestion, error) {
	t := &shopTools{a: a, m: m}
	orders := t.orders()
	var paid []int64
	for _, o := range orders {
		if o.Status == "PAID" && currencyOf(o.Currency) == "INR" {
			paid = append(paid, o.Amount)
		}
	}
	existing := map[string]bool{}
	for _, r := range a.rules.forShop(m.ID) {
		existing[r.When.Event+"|"+r.When.AmountOver+"|"+r.When.PayerLike] = true
	}
	var out []RuleSuggestion
	add := func(why string, r ShopRule) {
		if existing[r.When.Event+"|"+r.When.AmountOver+"|"+r.When.PayerLike] {
			return
		}
		bt, err := a.BacktestRule(m, r)
		if err != nil {
			return
		}
		out = append(out, RuleSuggestion{Why: why, Rule: r, Backtest: bt})
	}
	// Unusually large payments: above the 95th percentile of at least 20 paid orders.
	if len(paid) >= 20 {
		sort.Slice(paid, func(i, j int) bool { return paid[i] < paid[j] })
		p95 := paid[len(paid)*95/100-1] // about 1 in 20 paid orders are above it
		over := FormatMoney("INR", p95)
		add(fmt.Sprintf("Only 1 in 20 of your paid orders is above ₹%s. A look at those before shipping catches most mistakes and fraud.", over),
			ShopRule{Name: "Large order: check before shipping", Enabled: true, When: RuleWhen{Event: "order.paid", AmountOver: over}, Then: RuleThen{Tag: "large", Notify: true}})
	}
	// Disputes that cluster at one payer handle.
	if a.cfg.Gateway.Disputes != nil {
		if ds, err := a.ShopDisputes(ctx, m); err == nil && len(ds) > 0 {
			byHandle := map[string]int{}
			for _, d := range ds {
				if o, ok := a.orderForTxn(m, d.TxnID); ok {
					if _, h, ok := strings.Cut(payerOf(&o), "@"); ok {
						byHandle[strings.ToLower(h)]++
					}
				}
			}
			var handles []string
			for h, n := range byHandle {
				if n >= 2 {
					handles = append(handles, h)
				}
			}
			sort.Strings(handles)
			for _, h := range handles {
				add(fmt.Sprintf("%d of your disputes are from payers at @%s. Holding payouts to sellers on their orders until you check gives you time to answer.", byHandle[h], h),
					ShopRule{Name: "Payers at @" + h + ": hold and check", Enabled: true, When: RuleWhen{Event: "order.paid", PayerLike: "*@" + h}, Then: RuleThen{Tag: "check", Hold: true}})
			}
		}
	}
	if out == nil {
		out = []RuleSuggestion{}
	}
	return out, nil
}

func (a *App) suggestRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/disputes/{id}/draft", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		d, err := a.DraftDisputeReply(r.Context(), m, r.PathValue("id"))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, d)
	})
	mux.HandleFunc("GET /gw/v1/rules/suggestions", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		s, err := a.SuggestRules(r.Context(), m)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"suggestions": s, "note": "Suggestions only: a person makes a rule."})
	})
}
