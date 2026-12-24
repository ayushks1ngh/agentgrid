package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Subscriptions on UPI Autopay (ADR-051). A shop defines plans; a customer
// approves one standing mandate from the shop with their PIN; the PSP then
// charges each period under it, with no PIN. Charges follow the network's
// rules: a charge in doubt is waited on, never repeated, and a declined one
// is retried after 1, 3 and 5 days before the subscription is ended as unpaid.

const (
	docPlan = "plan"
	docSub  = "subscription"
)

// dunning is how long to wait after the 1st, 2nd and 3rd declined charge; a 4th ends it.
var dunning = []time.Duration{24 * time.Hour, 3 * 24 * time.Hour, 5 * 24 * time.Hour}

// SubPlan is a price per period.
type SubPlan struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"-"`
	Name       string    `json:"name"`
	Amount     int64     `json:"amountPaise"`
	Interval   string    `json:"interval"` // WEEKLY or MONTHLY
	TrialDays  int       `json:"trialDays"`
	Active     bool      `json:"active"`
	CreatedAt  time.Time `json:"createdAt"`
}

// SubCharge is one charge under a subscription's mandate.
type SubCharge struct {
	TxnID  string    `json:"txnId"`
	Amount int64     `json:"amountPaise"`
	At     time.Time `json:"at"`
	State  string    `json:"state"`
	For    string    `json:"for"` // the period, like 2026-10-31 to 2026-11-30
}

// Subscription is a customer on a plan.
type Subscription struct {
	ID                string      `json:"id"`
	MerchantID        string      `json:"-"`
	PlanID            string      `json:"planId"`
	CustomerID        string      `json:"customerId,omitempty"`
	Payer             string      `json:"payer"`
	MandateKey        string      `json:"mandateKey"`
	MandateMax        int64       `json:"mandateMaxPaise"`
	Amount            int64       `json:"amountPaise"`
	Interval          string      `json:"interval"`
	Status            string      `json:"status"` // PENDING_APPROVAL, TRIALING, ACTIVE, PAST_DUE, PAUSED, CANCELLED, ENDED
	Note              string      `json:"note,omitempty"`
	TrialEnd          time.Time   `json:"trialEnd,omitempty"`
	PeriodStart       time.Time   `json:"periodStart,omitempty"`
	PeriodEnd         time.Time   `json:"periodEnd,omitempty"`
	NextChargeAt      time.Time   `json:"nextChargeAt,omitempty"`
	Adjust            int64       `json:"adjustPaise"` // proration carried into the next charge (+ owed, - credit)
	Failures          int         `json:"failures"`
	CancelAtPeriodEnd bool        `json:"cancelAtPeriodEnd,omitempty"`
	Charges           []SubCharge `json:"charges"`
	CreatedAt         time.Time   `json:"createdAt"`
}

type storedPlan struct {
	SubPlan
	Shop string `json:"shop"`
}

type storedSub struct {
	Subscription
	Shop string `json:"shop"`
}

func nextPeriod(t time.Time, interval string) time.Time {
	if interval == "WEEKLY" {
		return t.AddDate(0, 0, 7)
	}
	return t.AddDate(0, 1, 0)
}

// SavePlan creates a plan or archives one (a plan's price never changes: customers agreed to it).
func (a *App) SavePlan(m Merchant, name, amount, interval string, trialDays int) (SubPlan, error) {
	name, interval = strings.TrimSpace(name), strings.ToUpper(strings.TrimSpace(interval))
	amt, err := ParseAmount(amount)
	switch {
	case err != nil:
		return SubPlan{}, err
	case name == "" || len(name) > 80:
		return SubPlan{}, fmt.Errorf("%w: a plan has a name of up to 80 characters", ErrInvalid)
	case interval != "WEEKLY" && interval != "MONTHLY":
		return SubPlan{}, fmt.Errorf("%w: interval is WEEKLY or MONTHLY", ErrInvalid)
	case trialDays < 0 || trialDays > 90:
		return SubPlan{}, fmt.Errorf("%w: trialDays is 0 to 90", ErrInvalid)
	}
	p := SubPlan{ID: randID("plan_"), MerchantID: m.ID, Name: name, Amount: amt, Interval: interval, TrialDays: trialDays, Active: true, CreatedAt: a.now()}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if err := a.putDoc(docPlan, p.ID, storedPlan{p, m.ID}); err != nil {
		return SubPlan{}, err
	}
	a.plans[p.ID] = &p
	return p, nil
}

func (a *App) plan(m Merchant, id string) (SubPlan, bool) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	p, ok := a.plans[id]
	if !ok || p.MerchantID != m.ID {
		return SubPlan{}, false
	}
	return *p, true
}

// Subscribe asks the payer for a mandate from the shop. The mandate's limit per
// charge is twice the plan's price, so a change of plan within that can be
// prorated without a new approval; it runs for a year (the network's longest).
func (a *App) Subscribe(ctx context.Context, m Merchant, planID, customerID, payer string) (Subscription, error) {
	if m.Mode == "test" {
		return Subscription{}, fmt.Errorf("%w: subscriptions use real mandates and are not in test mode yet", ErrInvalid)
	}
	p, ok := a.plan(m, planID)
	if !ok || !p.Active {
		return Subscription{}, fmt.Errorf("%w: choose an active plan of this shop", ErrInvalid)
	}
	if customerID != "" {
		c, ok := a.customer(m, customerID)
		if !ok {
			return Subscription{}, fmt.Errorf("%w: no such customer", ErrInvalid)
		}
		if payer == "" {
			payer = c.VPA
		}
	}
	if !strings.Contains(payer, "@") {
		return Subscription{}, fmt.Errorf("%w: the payer's UPI address is needed", ErrInvalid)
	}
	mi, err := a.RequestMandate(ctx, MandateInput{Payee: m.VPA, Payer: payer, Max: rupees(2 * p.Amount), Frequency: "DAILY", Days: 365, Note: "Subscription: " + p.Name})
	if err != nil {
		return Subscription{}, err
	}
	s := &Subscription{ID: randID("sub_"), MerchantID: m.ID, PlanID: p.ID, CustomerID: customerID, Payer: payer, MandateKey: mi.Key, MandateMax: mi.Max,
		Amount: p.Amount, Interval: p.Interval, Status: "PENDING_APPROVAL", Charges: []SubCharge{}, CreatedAt: a.now()}
	if mi.State == "REJECTED" {
		s.Status, s.Note = "CANCELLED", "The mandate request was refused: "+mi.Message
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if err := a.putDoc(docSub, s.ID, storedSub{*s, m.ID}); err != nil {
		return Subscription{}, err
	}
	a.subs[s.ID] = s
	return *s, nil
}

func (a *App) saveSubLocked(s *Subscription) { _ = a.putDoc(docSub, s.ID, storedSub{*s, s.MerchantID}) }

// SubscriptionsTick moves every subscription on: approvals, trials ending, charges due,
// charges in doubt, retries. It is run with the gateway's tick.
func (a *App) SubscriptionsTick(ctx context.Context) {
	a.gmu.Lock()
	ids := make([]string, 0, len(a.subs))
	for id, s := range a.subs {
		switch s.Status {
		case "PENDING_APPROVAL", "TRIALING", "ACTIVE", "PAST_DUE":
			ids = append(ids, id)
		}
	}
	a.gmu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		a.stepSub(ctx, id)
	}
}

func (a *App) stepSub(ctx context.Context, id string) {
	a.gmu.Lock()
	s := a.subs[id]
	snap := *s
	a.gmu.Unlock()
	now := a.now()

	// A charge in doubt is asked about, never sent again.
	if n := len(snap.Charges); n > 0 && !isFinal(snap.Charges[n-1].State) {
		last := snap.Charges[n-1]
		p, err := a.Refresh(ctx, last.TxnID)
		if errors.Is(err, ErrNotFound) && a.state() != nil && now.Sub(last.At) > a.attemptGrace() {
			// The charge was written down but its payment never was, and a payment is stored before
			// it is sent: the process died in between and nothing was taken. The next step charges.
			a.gmu.Lock()
			if len(s.Charges) == n && s.Charges[n-1].TxnID == last.TxnID {
				s.Charges = s.Charges[:n-1]
				a.saveSubLocked(s)
			}
			a.gmu.Unlock()
			return
		}
		if err != nil {
			return
		}
		a.settleCharge(id, p.State)
		return
	}
	switch snap.Status {
	case "PENDING_APPROVAL":
		mi, err := a.RefreshMandate(ctx, snap.MandateKey)
		if err != nil {
			return
		}
		a.gmu.Lock()
		chargeNow := false
		switch mi.State {
		case "ACTIVE":
			s.PeriodStart = now
			if p, ok := a.plans[s.PlanID]; ok && p.TrialDays > 0 {
				s.Status, s.TrialEnd, s.NextChargeAt = "TRIALING", now.AddDate(0, 0, p.TrialDays), now.AddDate(0, 0, p.TrialDays)
				s.PeriodEnd = s.TrialEnd
			} else {
				s.Status, s.NextChargeAt, chargeNow = "ACTIVE", now, true // the first period is paid when it starts
			}
		case "DECLINED", "EXPIRED", "REJECTED", "REVOKED":
			s.Status, s.Note = "CANCELLED", "The customer did not approve the mandate ("+strings.ToLower(mi.State)+")."
		}
		a.saveSubLocked(s)
		a.gmu.Unlock()
		if chargeNow {
			a.chargeSub(ctx, id)
		}
	case "TRIALING", "ACTIVE", "PAST_DUE":
		if now.Before(snap.NextChargeAt) {
			return
		}
		if snap.CancelAtPeriodEnd {
			a.endSub(ctx, id, "ENDED", "Ended at the end of the period, as asked.")
			return
		}
		a.chargeSub(ctx, id)
	}
}

func (a *App) chargeSub(ctx context.Context, id string) {
	a.gmu.Lock()
	s := a.subs[id]
	amount := s.Amount + s.Adjust
	if amount < 0 {
		amount = 0
	}
	start := s.NextChargeAt
	if s.Status == "PAST_DUE" {
		start = s.PeriodStart // a retry is for the period that was not paid
	}
	period := start.Format("2006-01-02") + " to " + nextPeriod(start, s.Interval).Format("2006-01-02")
	key := s.MandateKey
	a.gmu.Unlock()
	if amount == 0 { // a credit covered the period
		a.gmu.Lock()
		s.Charges = append(s.Charges, SubCharge{Amount: 0, At: a.now(), State: "SUCCESS", For: period})
		a.advanceLocked(s, start)
		a.saveSubLocked(s)
		a.gmu.Unlock()
		return
	}
	// The charge is written down, with the id its payment will have, before it is taken.
	txn, err := a.chargeID(key)
	if err == nil {
		a.gmu.Lock()
		s.Charges = append(s.Charges, SubCharge{TxnID: txn.String(), Amount: amount, At: a.now(), State: "SENDING", For: period})
		if err = a.putDoc(docSub, s.ID, storedSub{*s, s.MerchantID}); err != nil {
			s.Charges = s.Charges[:len(s.Charges)-1]
		}
		a.gmu.Unlock()
	}
	var p Payment
	if err == nil {
		if p, err = a.chargeWith(ctx, key, rupees(amount), "Subscription "+period, txn); err != nil {
			a.gmu.Lock()
			s.Charges = s.Charges[:len(s.Charges)-1] // nothing was sent
			a.gmu.Unlock()
		}
	}
	a.gmu.Lock()
	if err != nil {
		s.Note = "Could not charge: " + err.Error()
		a.saveSubLocked(s)
		a.gmu.Unlock()
		return
	}
	s.Charges[len(s.Charges)-1].State = p.State
	if s.Status != "PAST_DUE" {
		s.PeriodStart = start
	}
	a.saveSubLocked(s)
	a.gmu.Unlock()
	if isFinal(p.State) {
		a.settleCharge(id, p.State)
	}
}

// settleCharge applies the final (or still unknown) state of the latest charge.
func (a *App) settleCharge(id, state string) {
	a.gmu.Lock()
	s := a.subs[id]
	n := len(s.Charges)
	if n == 0 {
		a.gmu.Unlock()
		return
	}
	s.Charges[n-1].State = state
	end := false
	switch {
	case state == "SUCCESS":
		a.advanceLocked(s, s.PeriodStart)
	case isFinal(state): // declined or failed
		s.Failures++
		if s.Failures > len(dunning) {
			end = true
		} else {
			s.Status = "PAST_DUE"
			s.NextChargeAt = a.now().Add(dunning[s.Failures-1])
			s.Note = fmt.Sprintf("Payment %d of %d did not go through; trying again on %s.", s.Failures, len(dunning)+1, s.NextChargeAt.Format("2 Jan"))
		}
	}
	a.saveSubLocked(s)
	a.gmu.Unlock()
	if end {
		a.endSub(context.Background(), id, "CANCELLED", "Ended unpaid after four tries.")
	}
}

// advanceLocked starts the next period after a paid one. Caller holds gmu.
func (a *App) advanceLocked(s *Subscription, start time.Time) {
	s.Status, s.Failures, s.Adjust, s.Note = "ACTIVE", 0, 0, ""
	s.PeriodStart = start
	s.PeriodEnd = nextPeriod(start, s.Interval)
	s.NextChargeAt = s.PeriodEnd
}

// endSub stops a subscription. The PSP never charges an ended subscription again. The mandate
// itself can only be revoked by the payer in this protocol (the shop's side has no revoke), so
// it stays approved until the customer removes it in their app or it expires; the note says so.
func (a *App) endSub(_ context.Context, id, status, note string) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	s := a.subs[id]
	s.Status = status
	s.Note = note + " No more charges will be taken; the customer can also remove the autopay in their UPI app."
	a.saveSubLocked(s)
}

// SubAction pauses, resumes or cancels (now or at the period's end).
func (a *App) SubAction(ctx context.Context, m Merchant, id, action string) (Subscription, error) {
	a.gmu.Lock()
	s, ok := a.subs[id]
	if !ok || s.MerchantID != m.ID {
		a.gmu.Unlock()
		return Subscription{}, ErrNotFound
	}
	if s.Status == "CANCELLED" || s.Status == "ENDED" {
		cp := *s
		a.gmu.Unlock()
		return cp, fmt.Errorf("%w: this subscription has ended", ErrConflict)
	}
	switch action {
	case "pause":
		if s.Status != "ACTIVE" && s.Status != "TRIALING" {
			a.gmu.Unlock()
			return *s, fmt.Errorf("%w: only an active subscription is paused", ErrConflict)
		}
		s.Status, s.Note = "PAUSED", "Paused: no charges until it is resumed."
	case "resume":
		if s.Status != "PAUSED" {
			a.gmu.Unlock()
			return *s, fmt.Errorf("%w: only a paused subscription is resumed", ErrConflict)
		}
		s.Status, s.Note = "ACTIVE", ""
		if s.NextChargeAt.Before(a.now()) {
			s.NextChargeAt = a.now()
		}
	case "cancel_at_period_end":
		s.CancelAtPeriodEnd, s.Note = true, "Ends when the current period ends; no further charge."
	case "cancel":
		s.Status = "CANCELLED"
		s.Note = "Cancelled by the shop. No more charges will be taken; the customer can also remove the autopay in their UPI app."
	default:
		a.gmu.Unlock()
		return Subscription{}, fmt.Errorf("%w: action is pause, resume, cancel or cancel_at_period_end", ErrInvalid)
	}
	a.saveSubLocked(s)
	cp := *s
	a.gmu.Unlock()
	return cp, nil
}

// ChangePlan moves a subscription to another plan with the same interval. The unused part of
// the current period is credited and the same part of the new price is owed, both on the next
// charge; a change that would need more than the mandate allows is refused.
func (a *App) ChangePlan(m Merchant, id, planID string) (Subscription, error) {
	np, ok := a.plan(m, planID)
	if !ok || !np.Active {
		return Subscription{}, fmt.Errorf("%w: choose an active plan of this shop", ErrInvalid)
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	s, ok := a.subs[id]
	if !ok || s.MerchantID != m.ID {
		return Subscription{}, ErrNotFound
	}
	if s.Status != "ACTIVE" {
		return *s, fmt.Errorf("%w: only an active subscription changes plan", ErrConflict)
	}
	if np.Interval != s.Interval {
		return *s, fmt.Errorf("%w: the new plan must have the same interval", ErrInvalid)
	}
	now := a.now()
	total, left := s.PeriodEnd.Sub(s.PeriodStart), s.PeriodEnd.Sub(now)
	if total <= 0 || left < 0 {
		left = 0
	}
	adj := int64(0)
	if total > 0 {
		adj = (np.Amount - s.Amount) * int64(left) / int64(total) // the price difference for the time left
	}
	if np.Amount+s.Adjust+adj > s.MandateMax {
		return *s, fmt.Errorf("%w: the next charge would be more than the customer approved; start a new subscription for this plan", ErrInvalid)
	}
	s.PlanID, s.Amount, s.Adjust = np.ID, np.Amount, s.Adjust+adj
	a.saveSubLocked(s)
	return *s, nil
}

// Subscriptions lists a shop's subscriptions, newest first.
func (a *App) Subscriptions(m Merchant) []Subscription {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	out := []Subscription{}
	for _, s := range a.subs {
		if s.MerchantID == m.ID {
			out = append(out, *s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (a *App) loadSubDocsLocked(ctx context.Context, d DocStore) error {
	if err := a.loadSellerDocsLocked(ctx, d); err != nil {
		return err
	}
	ps, err := d.LoadDocs(ctx, docPlan)
	if err != nil {
		return err
	}
	for _, raw := range ps {
		var s storedPlan
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("a stored plan cannot be read: %w", err)
		}
		p := s.SubPlan
		p.MerchantID = s.Shop
		a.plans[p.ID] = &p
	}
	ss, err := d.LoadDocs(ctx, docSub)
	if err != nil {
		return err
	}
	for _, raw := range ss {
		var s storedSub
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("a stored subscription cannot be read: %w", err)
		}
		sub := s.Subscription
		sub.MerchantID = s.Shop
		a.subs[sub.ID] = &sub
	}
	return nil
}

func (a *App) subscriptionRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/plans", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			a.gmu.Lock()
			out := []SubPlan{}
			for _, p := range a.plans {
				if p.MerchantID == m.ID {
					out = append(out, *p)
				}
			}
			a.gmu.Unlock()
			sort.Slice(out, func(i, j int) bool { return out[i].Amount < out[j].Amount })
			writeJSON(w, 200, map[string]any{"plans": out})
		}
	})
	mux.HandleFunc("POST /gw/v1/plans", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			Name      string `json:"name"`
			Amount    string `json:"amount"`
			Interval  string `json:"interval"`
			TrialDays int    `json:"trialDays"`
		}
		if !readBody(w, r, &in) {
			return
		}
		p, err := a.SavePlan(m, in.Name, in.Amount, in.Interval, in.TrialDays)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, p)
	})
	mux.HandleFunc("GET /gw/v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			writeJSON(w, 200, map[string]any{"subscriptions": a.Subscriptions(m)})
		}
	})
	mux.HandleFunc("POST /gw/v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			PlanID     string `json:"planId"`
			CustomerID string `json:"customerId"`
			Payer      string `json:"payer"`
		}
		if !readBody(w, r, &in) {
			return
		}
		s, err := a.Subscribe(r.Context(), m, in.PlanID, in.CustomerID, strings.TrimSpace(in.Payer))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, s)
	})
	mux.HandleFunc("POST /gw/v1/subscriptions/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var s Subscription
		var err error
		if r.PathValue("action") == "plan" {
			var in struct {
				PlanID string `json:"planId"`
			}
			if !readBody(w, r, &in) {
				return
			}
			s, err = a.ChangePlan(m, r.PathValue("id"), in.PlanID)
		} else {
			s, err = a.SubAction(r.Context(), m, r.PathValue("id"), r.PathValue("action"))
		}
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, s)
	})
}
