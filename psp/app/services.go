package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/core/static"
)

// Services: bills, recharges, FASTag, scheduled payments and reward points (ADR-037). Every rupee
// still moves through App.Pay (or, for a scheduled payment, a mandate the payer approved with a
// PIN), so PIN checking, DEEMED handling, retry and receipts are exactly those of any payment. The
// PSP stores no balance: reward points are a count of what the PSP has recorded, not money.

type svcRecord struct {
	Category   string
	Biller     string
	Identifier string
	From       string
	Amount     int64
}

// RewardEntry is points earned for one successful service payment.
type RewardEntry struct {
	TxnID    string    `json:"txnId"`
	User     string    `json:"user"`
	Points   int64     `json:"points"`
	Category string    `json:"category"`
	Biller   string    `json:"biller"`
	Amount   int64     `json:"amount"`
	EarnedAt time.Time `json:"earnedAt"`
}

// Scheduled is a payment to be made once, on a date the payer chose, that the payer authorised now.
type Scheduled struct {
	ID           string    `json:"id"`
	From         string    `json:"from"`
	To           string    `json:"to"`
	Amount       int64     `json:"amount"` // minor units
	Note         string    `json:"note,omitempty"`
	DueAt        time.Time `json:"dueAt"`
	State        string    `json:"state"` // SCHEDULED, RUNNING, PAID, PENDING, FAILED, CANCELLED
	Message      string    `json:"message"`
	Error        string    `json:"error,omitempty"`
	PaymentTxnID string    `json:"paymentTxnId,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`

	stored string // SCHEDULED, EXECUTING, EXECUTED, FAILED, CANCELLED
	outKey string // the mandate, as the payee side this PSP acts for
	inKey  string // the mandate, as the payer side the payer approved
	failed string // why it failed, for FAILED
	note   string // a problem to show alongside any state, such as a mandate that could not be revoked
	ended  bool   // the mandate's end was asked for
	loaded bool   // read from the store after a restart
}

type servicesState struct {
	mu      sync.Mutex
	records map[string]svcRecord
	rewards map[string]RewardEntry
	sched   map[string]*Scheduled
}

func newServicesState() *servicesState {
	return &servicesState{records: map[string]svcRecord{}, rewards: map[string]RewardEntry{}, sched: map[string]*Scheduled{}}
}

func minorText(m int64) string { return fmt.Sprintf("%d.%02d", m/100, m%100) }

// ServicePayInput is a bill, recharge, card bill or FASTag payment.
type ServicePayInput struct {
	From       string `json:"from"`
	PIN        string `json:"pin"`
	BillerID   string `json:"billerId"`
	Identifier string `json:"identifier"`
	PlanID     string `json:"planId"`
	Amount     string `json:"amount"` // rupees; optional for a bill (the amount due), required for a top-up
}

// PayService validates a service payment and makes it through the ordinary payment path.
func (a *App) PayService(ctx context.Context, in ServicePayInput) (Payment, error) {
	b, c, id, err := LookupBiller(in.BillerID, in.Identifier)
	if err != nil {
		return Payment{}, err
	}
	var amt int64
	note := c.Name + " " + id + " - " + b.Name
	switch c.Kind {
	case "bill":
		bill, err := FetchBill(b.ID, id)
		if err != nil {
			return Payment{}, err
		}
		amt = bill.Amount
		if strings.TrimSpace(in.Amount) != "" { // a part payment, never more than is due
			if amt, err = ParseAmount(in.Amount); err != nil {
				return Payment{}, err
			}
			if amt > bill.Amount {
				return Payment{}, fmt.Errorf("%w: that is more than the %s due", ErrInvalid, rupeesText(bill.Amount))
			}
		}
	case "plan":
		var plan *Plan
		for i := range b.Plans {
			if b.Plans[i].ID == in.PlanID {
				plan = &b.Plans[i]
			}
		}
		if plan == nil {
			return Payment{}, fmt.Errorf("%w: choose one of this biller's plans", ErrInvalid)
		}
		amt = plan.Amount
		note += " (" + plan.Name + ")"
	case "topup":
		if amt, err = ParseAmount(in.Amount); err != nil {
			return Payment{}, err
		}
		if amt < TopupMin || amt > TopupMax {
			return Payment{}, fmt.Errorf("%w: a top-up is between %s and %s", ErrInvalid, rupeesText(TopupMin), rupeesText(TopupMax))
		}
	}
	p, err := a.Pay(ctx, Input{From: in.From, To: b.VPA, Amount: minorText(amt), PIN: in.PIN, Note: note})
	if err != nil {
		return Payment{}, err
	}
	a.svc.mu.Lock()
	rec := svcRecord{Category: c.ID, Biller: b.Name, Identifier: id, From: in.From, Amount: amt}
	a.svc.records[p.TxnID] = rec
	a.svc.mu.Unlock()
	_ = a.persist(docSvcRec, p.TxnID, time.Time{}, func() any { return storedSvcRecord{p.TxnID, rec} })
	a.syncRewards()
	return p, nil
}

// syncRewards turns the service payments the switch has confirmed into points. It is safe to run any
// number of times: an entry is keyed by transaction id, so a payment earns once. A payment that is
// pending, declined, failed or reversed earns nothing; if one later succeeds the next run credits it.
func (a *App) syncRewards() {
	a.svc.mu.Lock()
	todo := map[string]svcRecord{}
	for txn, r := range a.svc.records {
		if _, done := a.svc.rewards[txn]; !done {
			todo[txn] = r
		}
	}
	a.svc.mu.Unlock()
	if len(todo) == 0 {
		return
	}
	paid := map[string]bool{}
	a.mu.Lock()
	for txn := range todo {
		if p := a.payments[txn]; p != nil && p.State == "SUCCESS" {
			paid[txn] = true
		}
	}
	a.mu.Unlock()
	var earned []RewardEntry
	defer func() {
		for _, e := range earned {
			_ = a.persist(docReward, e.TxnID, time.Time{}, func() any { return e })
		}
	}()
	a.svc.mu.Lock()
	defer a.svc.mu.Unlock()
	for txn := range paid {
		r := todo[txn]
		if _, done := a.svc.rewards[txn]; done {
			continue
		}
		pts := r.Amount * catByID[r.Category].perHundred / 10000
		if pts < 1 && catByID[r.Category].perHundred > 0 {
			pts = 1
		}
		if pts == 0 {
			continue
		}
		a.svc.rewards[txn] = RewardEntry{TxnID: txn, User: r.From, Points: pts, Category: r.Category, Biller: r.Biller, Amount: r.Amount, EarnedAt: a.now()}
		earned = append(earned, a.svc.rewards[txn])
	}
}

// Rewards is a customer's points.
type Rewards struct {
	User    string        `json:"user"`
	Balance int64         `json:"balance"`
	History []RewardEntry `json:"history"`
	Rules   []RewardRule  `json:"rules"`
	Note    string        `json:"note"`
}

// RewardRule says how many points a category earns.
type RewardRule struct {
	Category     string `json:"category"`
	Name         string `json:"name"`
	PointsPer100 int64  `json:"pointsPer100"`
}

// RewardsFor returns a customer's points, newest first.
func (a *App) RewardsFor(user string) Rewards {
	a.syncRewards()
	r := Rewards{User: user, History: []RewardEntry{}, Note: "Points are a loyalty count kept by this app. They are not money, are not held at any bank, and cannot be spent here."}
	a.svc.mu.Lock()
	for _, e := range a.svc.rewards {
		if e.User == user {
			r.History = append(r.History, e)
			r.Balance += e.Points
		}
	}
	a.svc.mu.Unlock()
	sort.Slice(r.History, func(i, j int) bool {
		if !r.History[i].EarnedAt.Equal(r.History[j].EarnedAt) {
			return r.History[i].EarnedAt.After(r.History[j].EarnedAt)
		}
		return r.History[i].TxnID > r.History[j].TxnID
	})
	for _, c := range categories {
		r.Rules = append(r.Rules, RewardRule{Category: c.ID, Name: c.Name, PointsPer100: c.perHundred})
	}
	return r
}

// ScheduleInput is a payment the customer wants made once, later.
type ScheduleInput struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	PIN    string `json:"pin"`
	Note   string `json:"note"`
	DueAt  string `json:"dueAt"` // RFC 3339
}

const maxScheduleDays = 360

// Schedule has the payer approve, with their PIN now, a mandate worth exactly this payment, and
// remembers it. The PIN goes to the switch in that one approval and is not kept.
func (a *App) Schedule(ctx context.Context, in ScheduleInput) (Scheduled, error) {
	amt, err := ParseAmount(in.Amount)
	if err != nil {
		return Scheduled{}, err
	}
	if !strings.Contains(in.From, "@") || !strings.Contains(in.To, "@") || in.From == in.To {
		return Scheduled{}, fmt.Errorf("%w: pay someone else, using their name@bank address", ErrInvalid)
	}
	if in.PIN == "" {
		return Scheduled{}, fmt.Errorf("%w: enter your PIN to authorise it", ErrInvalid)
	}
	due, err := time.Parse(time.RFC3339, in.DueAt)
	if err != nil {
		return Scheduled{}, fmt.Errorf("%w: choose a date and time", ErrInvalid)
	}
	if !due.After(a.now()) || due.After(a.now().Add(maxScheduleDays*24*time.Hour)) {
		return Scheduled{}, fmt.Errorf("%w: choose a time from now to %d days ahead", ErrInvalid, maxScheduleDays)
	}
	days := int(due.Sub(a.now())/(24*time.Hour)) + 2 // the mandate outlives the due time by a day or more
	m, err := a.RequestMandate(ctx, MandateInput{Payee: in.To, Payer: in.From, Max: minorText(amt), Frequency: "DAILY", Days: days, Note: "Scheduled payment (single use)"})
	if err != nil {
		return Scheduled{}, err
	}
	if m.State == "REJECTED" {
		return Scheduled{}, fmt.Errorf("%w: %s", ErrInvalid, m.Message)
	}
	// The switch tells this PSP about the request by callback; make sure the payer's side exists
	// without waiting (the callback is idempotent and finds it).
	inKey := "in:" + m.ID
	a.mu.Lock()
	if _, seen := a.mandates[inKey]; !seen {
		item := &MandateItem{ID: m.ID, Key: inKey, Direction: "incoming", Payer: m.Payer, Payee: m.Payee, Max: m.Max, Frequency: m.Frequency,
			ValidUntil: m.ValidUntil, Note: m.Note, State: "PENDING", CreatedAt: a.now()}
		item.Message = mandateMessage(item)
		a.mandates[inKey] = item
	}
	a.mu.Unlock()
	if err := a.keepMandate(inKey); err != nil {
		return Scheduled{}, err
	}
	resp, err := a.RespondToMandate(ctx, inKey, true, in.PIN)
	if err != nil {
		return Scheduled{}, err
	}
	if resp.State != "ACTIVE" {
		msg := resp.Message
		if resp.Error != "" {
			msg = "No answer from the switch, so nothing was scheduled."
		}
		a.RespondToMandate(ctx, inKey, false, "") // do not leave an unapproved request hanging
		return Scheduled{}, fmt.Errorf("%w: %s", ErrInvalid, msg)
	}
	var raw [6]byte
	rand.Read(raw[:])
	s := &Scheduled{ID: "sch-" + hex.EncodeToString(raw[:]), From: in.From, To: in.To, Amount: amt, Note: strings.TrimSpace(in.Note), DueAt: due,
		CreatedAt: a.now(), stored: "SCHEDULED", outKey: m.Key, inKey: inKey}
	a.svc.mu.Lock()
	a.svc.sched[s.ID] = s
	a.svc.mu.Unlock()
	if err := a.keepSched(s); err != nil { // do not promise a payment that a restart would forget
		a.svc.mu.Lock()
		delete(a.svc.sched, s.ID)
		a.svc.mu.Unlock()
		a.endMandate(ctx, s)
		return Scheduled{}, err
	}
	return a.scheduledView(s), nil
}

// RunDueScheduled executes every scheduled payment that is due, once each, and returns how many it ran.
// A payment is claimed (SCHEDULED to EXECUTING) before it is sent, under the lock, so a second run or
// a second caller can never send it again. The claim is stored with the payment's id before the
// payment is sent, so after a crash it is looked up rather than paid again.
func (a *App) RunDueScheduled(ctx context.Context) int {
	var claimed, unended []*Scheduled
	a.svc.mu.Lock()
	for _, s := range a.svc.sched {
		if s.loaded && !s.ended && s.stored != "SCHEDULED" && s.stored != "EXECUTING" { // stopped before its mandate was ended
			unended = append(unended, s)
		}
		if s.stored == "SCHEDULED" && !s.DueAt.After(a.now()) {
			s.stored = "EXECUTING"
			claimed = append(claimed, s)
		}
	}
	a.svc.mu.Unlock()
	for _, s := range unended {
		a.endMandate(ctx, s)
	}
	ran := 0
	for _, s := range claimed {
		unclaim := func() {
			a.svc.mu.Lock()
			s.stored, s.PaymentTxnID = "SCHEDULED", ""
			a.svc.mu.Unlock()
		}
		id, err := a.chargeID(s.outKey)
		if err == nil {
			a.svc.mu.Lock()
			s.PaymentTxnID = id.String()
			a.svc.mu.Unlock()
			if a.keepSched(s) != nil {
				unclaim() // nothing was sent; the next run tries again
				continue
			}
		}
		note := s.Note
		if note == "" {
			note = "Scheduled payment"
		}
		if err == nil {
			_, err = a.chargeWith(ctx, s.outKey, minorText(s.Amount), note, id)
		}
		if errors.Is(err, errNotStored) {
			unclaim()
			continue
		}
		ran++
		a.svc.mu.Lock()
		if err != nil {
			s.stored, s.failed, s.PaymentTxnID = "FAILED", err.Error(), ""
		} else {
			s.stored = "EXECUTED"
		}
		a.svc.mu.Unlock()
		_ = a.keepSched(s)
		a.endMandate(ctx, s) // single use: whatever happened, no second payment can be taken
	}
	return ran
}

// endMandate revokes the scheduled payment's mandate and records it if that did not work.
func (a *App) endMandate(ctx context.Context, s *Scheduled) {
	m, err := a.RevokeMandate(ctx, s.inKey)
	problem := ""
	switch {
	case err != nil:
		problem = err.Error()
	case m.State != "REVOKED":
		problem = "the switch did not confirm it"
		if m.Error != "" {
			problem = m.Error
		}
	}
	a.svc.mu.Lock()
	s.ended = true
	if problem != "" {
		s.note = "The authorisation could not be ended (" + problem + "); it expires on its own and only this app can use it."
	}
	a.svc.mu.Unlock()
	_ = a.keepSched(s)
}

// CancelScheduled stops a payment that has not started.
func (a *App) CancelScheduled(ctx context.Context, id string) (Scheduled, error) {
	a.svc.mu.Lock()
	s, ok := a.svc.sched[id]
	if !ok {
		a.svc.mu.Unlock()
		return Scheduled{}, ErrNotFound
	}
	if s.stored != "SCHEDULED" {
		a.svc.mu.Unlock()
		return a.scheduledView(s), fmt.Errorf("%w: this payment has already started or finished and cannot be cancelled", ErrInvalid)
	}
	s.stored = "CANCELLED"
	a.svc.mu.Unlock()
	if err := a.keepSched(s); err != nil { // a cancellation that a restart would forget is not one
		a.svc.mu.Lock()
		s.stored = "SCHEDULED"
		a.svc.mu.Unlock()
		return a.scheduledView(s), err
	}
	a.endMandate(ctx, s)
	return a.scheduledView(s), nil
}

// scheduledView is the customer's picture of one scheduled payment, with the state of the payment it
// made taken from the payment itself, so a pending one settles when the switch says so.
func (a *App) scheduledView(s *Scheduled) Scheduled {
	a.svc.mu.Lock()
	v := *s
	stored, failed, note := s.stored, s.failed, s.note
	a.svc.mu.Unlock()
	var pay *Payment
	if v.PaymentTxnID != "" {
		_, _ = a.recall(v.PaymentTxnID)
		a.mu.Lock()
		if p := a.payments[v.PaymentTxnID]; p != nil {
			c := *p
			pay = &c
		}
		a.mu.Unlock()
	}
	switch stored {
	case "SCHEDULED":
		v.State, v.Message = "SCHEDULED", "Will be paid at the time you chose. You approved it with your PIN; it cannot be used for anything else."
	case "EXECUTING":
		v.State, v.Message = "RUNNING", "Being paid now."
	case "CANCELLED":
		v.State, v.Message = "CANCELLED", "Cancelled. Nothing was taken."
	case "FAILED":
		v.State, v.Message, v.Error = "FAILED", "Could not be paid: "+failed, failed
	case "EXECUTED":
		switch {
		case pay == nil:
			v.State, v.Message = "PENDING", "Sent. The result is not known yet."
		case pay.State == "SUCCESS":
			v.State, v.Message = "PAID", "Paid."
		case pay.State == "DECLINED" || pay.State == "FAILED":
			v.State, v.Message, v.Error = "FAILED", "Not paid: "+pay.Message, pay.Message
		case pay.State == "REVERSED":
			v.State, v.Message, v.Error = "FAILED", pay.Message, pay.Message
		default:
			v.State, v.Message = "PENDING", pay.Message
		}
	}
	if note != "" {
		v.Message += " " + note
	}
	return v
}

// ListScheduled returns a customer's scheduled payments, soonest first among those waiting, then recent ones.
func (a *App) ListScheduled(user string) []Scheduled {
	a.svc.mu.Lock()
	var items []*Scheduled
	for _, s := range a.svc.sched {
		if user == "" || s.From == user {
			items = append(items, s)
		}
	}
	a.svc.mu.Unlock()
	out := make([]Scheduled, 0, len(items))
	for _, s := range items {
		out = append(out, a.scheduledView(s))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].DueAt.Equal(out[j].DueAt) {
			return out[i].DueAt.After(out[j].DueAt)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// RunServices runs due scheduled payments and credits points on a timer until ctx ends.
func (a *App) RunServices(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.settleRestored(ctx)
			a.RunDueScheduled(ctx)
			a.syncRewards()
		}
	}
}

func svcReply(w http.ResponseWriter, v any, err error) {
	switch {
	case err == nil:
		writeJSON(w, 200, v)
	case errors.Is(err, ErrInvalid):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, ErrNotFound):
		writeJSON(w, 404, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 502, map[string]string{"error": err.Error()})
	}
}

// servicesRoutes is the one hook Handler calls.
func (a *App) servicesRoutes(mux *http.ServeMux, sub *static.Files) {
	mux.HandleFunc("GET /services", func(w http.ResponseWriter, r *http.Request) { sub.Serve(w, r, "services.html") })
	mux.HandleFunc("GET /api/services/billers", func(w http.ResponseWriter, _ *http.Request) {
		cats, bills := Catalogue()
		writeJSON(w, 200, map[string]any{"categories": cats, "billers": bills, "topupMin": TopupMin, "topupMax": TopupMax})
	})
	mux.HandleFunc("GET /api/services/bill", func(w http.ResponseWriter, r *http.Request) {
		bill, err := FetchBill(r.URL.Query().Get("biller"), r.URL.Query().Get("identifier"))
		svcReply(w, bill, err)
	})
	mux.HandleFunc("POST /api/services/pay", func(w http.ResponseWriter, r *http.Request) {
		var in ServicePayInput
		if !readBody(w, r, &in) {
			return
		}
		p, err := a.PayService(r.Context(), in)
		svcReply(w, p, err)
	})
	mux.HandleFunc("GET /api/services/scheduled", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.ListScheduled(r.URL.Query().Get("user")))
	})
	mux.HandleFunc("POST /api/services/scheduled", func(w http.ResponseWriter, r *http.Request) {
		var in ScheduleInput
		if !readBody(w, r, &in) {
			return
		}
		s, err := a.Schedule(r.Context(), in)
		svcReply(w, s, err)
	})
	mux.HandleFunc("POST /api/services/scheduled/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		s, err := a.CancelScheduled(r.Context(), r.PathValue("id"))
		svcReply(w, s, err)
	})
	mux.HandleFunc("GET /api/services/rewards", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.RewardsFor(r.URL.Query().Get("user")))
	})
}
