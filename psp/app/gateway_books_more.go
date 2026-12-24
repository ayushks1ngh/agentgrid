package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// More of the shop's books (ADR-102):
//   - Saved vendors: a name and a UPI address kept once, so a bill names the vendor, not an
//     address typed again. Only a person (owner, admin or finance) adds or changes one: changing
//     where money goes is a person's decision.
//   - Recurring bills: rent every month, a supplier every week. Each period the schedule adds an
//     ordinary OPEN bill a week before it is due; a person still pays every one, with the PIN.
//     Nothing pays itself.
//   - The balance: the shop's own figure, entered with a date, or a bank's when one offers it
//     through the BalanceSource port. The forecast then runs that balance forward, day by day.

const (
	docVendor    = "vendor"
	docRecurring = "recurring_bill"
	docBalance   = "balance"
	recurLead    = 7 * 24 * time.Hour // a recurring bill appears this long before it is due
)

// Vendor is someone the shop pays.
type Vendor struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"-"`
	Name       string    `json:"name"`
	PayTo      string    `json:"payTo"`
	Note       string    `json:"note,omitempty"`
	AddedBy    string    `json:"addedBy"`
	Created    time.Time `json:"created"`
}

// RecurringBill makes a bill each period.
type RecurringBill struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"-"`
	VendorID   string    `json:"vendorId"`
	Vendor     string    `json:"vendor"`
	PayTo      string    `json:"payTo"`
	Amount     int64     `json:"amountPaise"`
	Every      string    `json:"every"` // weekly, monthly, quarterly
	NextDue    time.Time `json:"nextDue"`
	Note       string    `json:"note,omitempty"`
	Active     bool      `json:"active"`
	AddedBy    string    `json:"addedBy"`
	Created    time.Time `json:"created"`
}

// Balance is the shop's bank balance at a moment, and where the figure came from.
type Balance struct {
	Amount int64     `json:"amountPaise"`
	AsOf   time.Time `json:"asOf"`
	Source string    `json:"source"` // entered (by a person) or bank
	By     string    `json:"by,omitempty"`
}

// BalanceSource is a bank that tells a shop's balance, for example through an account aggregator
// with the shop's consent. A port: none is wired today, and the forecast uses an entered balance.
type BalanceSource interface {
	Balance(ctx context.Context, m Merchant) (Balance, bool)
}

type booksMore struct {
	vendors   map[string]*Vendor
	recurring map[string]*RecurringBill
	balances  map[string]Balance // by shop
}

func withDoc(v any, shop string) map[string]any {
	raw, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["merchantId"] = shop
	return m
}

// ---- vendors ----

// SaveVendor adds a vendor, or changes one when id names it.
func (a *App) SaveVendor(m Merchant, id, name, payTo, note, by string) (Vendor, error) {
	name, payTo, note = clean(name, 80), strings.ToLower(strings.TrimSpace(payTo)), clean(note, 140)
	switch {
	case name == "":
		return Vendor{}, fmt.Errorf("%w: name the vendor, up to 80 characters", ErrInvalid)
	case !strings.Contains(payTo, "@") || len(payTo) > 256:
		return Vendor{}, fmt.Errorf("%w: the vendor's UPI address looks like name@bank", ErrInvalid)
	case strings.EqualFold(payTo, m.VPA):
		return Vendor{}, fmt.Errorf("%w: a shop cannot pay itself", ErrInvalid)
	}
	a.books.mu.Lock()
	defer a.books.mu.Unlock()
	a.books.initMore()
	var v *Vendor
	if id != "" {
		old, ok := a.books.more.vendors[id]
		if !ok || old.MerchantID != m.ID {
			return Vendor{}, ErrNotFound
		}
		cp := *old
		v = &cp
	} else {
		for _, x := range a.books.more.vendors {
			if x.MerchantID == m.ID && strings.EqualFold(x.Name, name) {
				return Vendor{}, fmt.Errorf("%w: a vendor called %s is already saved", ErrInvalid, x.Name)
			}
		}
		v = &Vendor{ID: randomID("vnd_"), MerchantID: m.ID, AddedBy: by, Created: a.now()}
	}
	v.Name, v.PayTo, v.Note = name, payTo, note
	if err := a.putDoc(docVendor, v.ID, withDoc(*v, m.ID)); err != nil {
		return Vendor{}, err
	}
	a.books.more.vendors[v.ID] = v
	return *v, nil
}

// Vendors lists the shop's vendors by name.
func (a *App) Vendors(m Merchant) []Vendor {
	a.books.mu.Lock()
	defer a.books.mu.Unlock()
	a.books.initMore()
	out := []Vendor{}
	for _, v := range a.books.more.vendors {
		if v.MerchantID == m.ID {
			out = append(out, *v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func (a *App) vendor(m Merchant, id string) (Vendor, bool) {
	a.books.mu.Lock()
	defer a.books.mu.Unlock()
	a.books.initMore()
	v, ok := a.books.more.vendors[id]
	if !ok || v.MerchantID != m.ID {
		return Vendor{}, false
	}
	return *v, true
}

// ---- recurring bills ----

func nextAfter(t time.Time, every string) time.Time {
	switch every {
	case "weekly":
		return t.AddDate(0, 0, 7)
	case "quarterly":
		return t.AddDate(0, 3, 0)
	default:
		return t.AddDate(0, 1, 0)
	}
}

// AddRecurring starts a schedule for a saved vendor.
func (a *App) AddRecurring(m Merchant, vendorID, amount, every, firstDue, note, by string) (RecurringBill, error) {
	v, ok := a.vendor(m, vendorID)
	if !ok {
		return RecurringBill{}, fmt.Errorf("%w: choose a saved vendor", ErrInvalid)
	}
	amt, err := ParseAmount(amount)
	if err != nil {
		return RecurringBill{}, err
	}
	if every != "weekly" && every != "monthly" && every != "quarterly" {
		return RecurringBill{}, fmt.Errorf("%w: every is weekly, monthly or quarterly", ErrInvalid)
	}
	due, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(firstDue), shopZone)
	if err != nil {
		return RecurringBill{}, fmt.Errorf("%w: the first due date looks like 2026-12-01", ErrInvalid)
	}
	today := a.now().In(shopZone).Truncate(24 * time.Hour)
	if due.Before(today.AddDate(0, 0, -1)) {
		return RecurringBill{}, fmt.Errorf("%w: the first due date is in the past", ErrInvalid)
	}
	r := &RecurringBill{ID: randomID("rbl_"), MerchantID: m.ID, VendorID: v.ID, Vendor: v.Name, PayTo: v.PayTo, Amount: amt,
		Every: every, NextDue: due, Note: clean(note, 140), Active: true, AddedBy: by, Created: a.now()}
	a.books.mu.Lock()
	a.books.initMore()
	a.books.more.recurring[r.ID] = r
	cp := *r
	a.books.mu.Unlock()
	if err := a.putDoc(docRecurring, r.ID, withDoc(cp, m.ID)); err != nil {
		return RecurringBill{}, err
	}
	a.RecurringBillsTick()
	return cp, nil
}

// StopRecurring ends a schedule; bills it already made stay.
func (a *App) StopRecurring(m Merchant, id string) (RecurringBill, error) {
	a.books.mu.Lock()
	a.books.initMore()
	r, ok := a.books.more.recurring[id]
	if !ok || r.MerchantID != m.ID {
		a.books.mu.Unlock()
		return RecurringBill{}, ErrNotFound
	}
	r.Active = false
	cp := *r
	a.books.mu.Unlock()
	return cp, a.putDoc(docRecurring, id, withDoc(cp, m.ID))
}

// RecurringBills lists the shop's schedules.
func (a *App) RecurringBills(m Merchant) []RecurringBill {
	a.books.mu.Lock()
	defer a.books.mu.Unlock()
	a.books.initMore()
	out := []RecurringBill{}
	for _, r := range a.books.more.recurring {
		if r.MerchantID == m.ID {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NextDue.Before(out[j].NextDue) })
	return out
}

// RecurringBillsTick adds the bills that fall due within a week. A bill's id comes from its
// schedule and due date, so a second pass, or a restart mid-pass, never adds it twice.
func (a *App) RecurringBillsTick() {
	horizon := a.now().Add(recurLead)
	type made struct {
		bill ShopBill
		rec  RecurringBill
	}
	var out []made
	a.books.mu.Lock()
	a.books.initMore()
	if a.books.bills == nil {
		a.books.bills = map[string]*ShopBill{}
	}
	for _, r := range a.books.more.recurring {
		for r.Active && !r.NextDue.After(horizon) {
			id := "bill_" + r.ID + "_" + r.NextDue.In(shopZone).Format("20060102")
			if _, exists := a.books.bills[id]; !exists {
				b := &ShopBill{ID: id, MerchantID: r.MerchantID, Vendor: r.Vendor, PayTo: r.PayTo, Amount: r.Amount, Due: r.NextDue,
					Note: strings.TrimSpace("Recurring (" + r.Every + ") " + r.Note), Status: "OPEN", AddedBy: "recurring:" + r.ID, Created: a.now()}
				a.books.bills[id] = b
				out = append(out, made{bill: *b})
			}
			r.NextDue = nextAfter(r.NextDue, r.Every)
			out = append(out, made{rec: *r})
		}
	}
	a.books.mu.Unlock()
	for _, x := range out {
		if x.bill.ID != "" {
			_ = a.putDoc(docBill, x.bill.ID, billDoc(x.bill))
		} else {
			_ = a.putDoc(docRecurring, x.rec.ID, withDoc(x.rec, x.rec.MerchantID))
		}
	}
}

// ---- the balance ----

// SetBalance records the shop's balance as a person read it from their bank.
func (a *App) SetBalance(m Merchant, amount, asOf, by string) (Balance, error) {
	amt, err := ParseAmount(strings.TrimPrefix(strings.TrimSpace(amount), "-"))
	if err != nil {
		return Balance{}, err
	}
	if strings.HasPrefix(strings.TrimSpace(amount), "-") {
		amt = -amt // an overdrawn account
	}
	when := a.now()
	if strings.TrimSpace(asOf) != "" {
		t, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(asOf), shopZone)
		if err != nil || t.After(a.now()) {
			return Balance{}, fmt.Errorf("%w: the date is today or earlier, like 2026-11-17", ErrInvalid)
		}
		when = t
	}
	b := Balance{Amount: amt, AsOf: when, Source: "entered", By: by}
	a.books.mu.Lock()
	a.books.initMore()
	a.books.more.balances[m.ID] = b
	a.books.mu.Unlock()
	return b, a.putDoc(docBalance, m.ID, withDoc(b, m.ID))
}

// balanceFor is the bank's figure when a BalanceSource gives one, else the one entered.
func (a *App) balanceFor(ctx context.Context, m Merchant) (Balance, bool) {
	if src := a.cfg.Gateway.Balances; src != nil {
		if b, ok := src.Balance(ctx, m); ok {
			b.Source = "bank"
			return b, true
		}
	}
	a.books.mu.Lock()
	defer a.books.mu.Unlock()
	a.books.initMore()
	b, ok := a.books.more.balances[m.ID]
	return b, ok
}

func (s *booksStore) initMore() {
	if s.more.vendors == nil {
		s.more = booksMore{vendors: map[string]*Vendor{}, recurring: map[string]*RecurringBill{}, balances: map[string]Balance{}}
	}
}

func (a *App) loadBooksMoreDocs(ctx context.Context, d DocStore) error {
	type shopOf struct {
		MerchantID string `json:"merchantId"`
	}
	a.books.mu.Lock()
	defer a.books.mu.Unlock()
	a.books.initMore()
	vs, err := d.LoadDocs(ctx, docVendor)
	if err != nil {
		return err
	}
	for _, raw := range vs {
		var v Vendor
		var s shopOf
		if json.Unmarshal(raw, &v) != nil || json.Unmarshal(raw, &s) != nil {
			return fmt.Errorf("a stored vendor cannot be read")
		}
		v.MerchantID = s.MerchantID
		a.books.more.vendors[v.ID] = &v
	}
	rs, err := d.LoadDocs(ctx, docRecurring)
	if err != nil {
		return err
	}
	for _, raw := range rs {
		var r RecurringBill
		var s shopOf
		if json.Unmarshal(raw, &r) != nil || json.Unmarshal(raw, &s) != nil {
			return fmt.Errorf("a stored recurring bill cannot be read")
		}
		r.MerchantID = s.MerchantID
		a.books.more.recurring[r.ID] = &r
	}
	bs, err := d.LoadDocs(ctx, docBalance)
	if err != nil {
		return err
	}
	for _, raw := range bs {
		var b Balance
		var s shopOf
		if json.Unmarshal(raw, &b) != nil || json.Unmarshal(raw, &s) != nil {
			return fmt.Errorf("a stored balance cannot be read")
		}
		a.books.more.balances[s.MerchantID] = b
	}
	return nil
}

func (a *App) booksMoreRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool), person func(http.ResponseWriter, *http.Request) (string, bool)) {
	mux.HandleFunc("GET /gw/v1/vendors", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			writeJSON(w, 200, map[string]any{"vendors": a.Vendors(m)})
		}
	})
	mux.HandleFunc("POST /gw/v1/vendors", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		who, ok := person(w, r)
		if !ok {
			return
		}
		var in struct{ ID, Name, PayTo, Note string }
		if !readBody(w, r, &in) {
			return
		}
		v, err := a.SaveVendor(m, in.ID, in.Name, in.PayTo, in.Note, who)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, v)
	})
	mux.HandleFunc("GET /gw/v1/bills/recurring", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			writeJSON(w, 200, map[string]any{"recurring": a.RecurringBills(m)})
		}
	})
	mux.HandleFunc("POST /gw/v1/bills/recurring", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		who, ok := person(w, r)
		if !ok {
			return
		}
		var in struct{ VendorID, Amount, Every, FirstDue, Note string }
		if !readBody(w, r, &in) {
			return
		}
		rb, err := a.AddRecurring(m, in.VendorID, in.Amount, in.Every, in.FirstDue, in.Note, who)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, rb)
	})
	mux.HandleFunc("POST /gw/v1/bills/recurring/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		if _, ok := person(w, r); !ok {
			return
		}
		rb, err := a.StopRecurring(m, r.PathValue("id"))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, rb)
	})
	mux.HandleFunc("GET /gw/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		b, found := a.balanceFor(r.Context(), m)
		writeJSON(w, 200, map[string]any{"known": found, "balance": b})
	})
	mux.HandleFunc("POST /gw/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		who, ok := person(w, r)
		if !ok {
			return
		}
		var in struct{ Amount, AsOf string }
		if !readBody(w, r, &in) {
			return
		}
		b, err := a.SetBalance(m, in.Amount, in.AsOf, who)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, b)
	})
}
