package app_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

// ADR-102: saved vendors, recurring bills that become ordinary bills a week ahead (once each, even
// across a restart), and a balance the forecast runs forward and flags.
func TestRecurringBillsVendorsAndTheBalanceInTheForecast(t *testing.T) {
	g, _ := newDurable(t, false, paidReply)
	m := g.m()
	// Keys cannot change where money goes.
	if c, _ := g.do(t, "POST", "/gw/v1/vendors", key, `{"name":"Sharma Dairy","payTo":"sharma@bank"}`); c != 403 {
		t.Fatalf("a key saved a vendor: %d", c)
	}
	if c, _ := g.do(t, "POST", "/gw/v1/balance", key, `{"amount":"100.00"}`); c != 403 {
		t.Fatalf("a key set the balance: %d", c)
	}
	v, err := g.a.SaveVendor(m, "", "Sharma Dairy", "Sharma@Bank", "Milk", "asha@shop")
	if err != nil || v.PayTo != "sharma@bank" {
		t.Fatalf("vendor: %v %+v", err, v)
	}
	if _, err := g.a.SaveVendor(m, "", "sharma dairy", "other@bank", "", "asha@shop"); err == nil {
		t.Fatal("a second vendor with the same name was saved")
	}
	if _, err := g.a.SaveVendor(m, "", "Me", m.VPA, "", "asha@shop"); err == nil {
		t.Fatal("the shop was saved as its own vendor")
	}

	g.mu.Lock()
	today := g.now.In(time.FixedZone("IST", 5*3600+1800))
	g.mu.Unlock()
	first := today.AddDate(0, 0, 3).Format("2006-01-02")
	rb, err := g.a.AddRecurring(m, v.ID, "2500.00", "weekly", first, "Milk", "asha@shop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.a.AddRecurring(m, v.ID, "10", "daily", first, "", "asha@shop"); err == nil {
		t.Fatal("a daily schedule was taken")
	}
	countRecurring := func() int {
		n := 0
		for _, b := range g.a.Bills(m) {
			if strings.HasPrefix(b.AddedBy, "recurring:") {
				n++
				if b.Status != "OPEN" || b.Amount != 250000 || b.PayTo != "sharma@bank" {
					t.Fatalf("a recurring bill must be an ordinary open bill: %+v", b)
				}
			}
		}
		return n
	}
	if n := countRecurring(); n != 1 {
		t.Fatalf("the first week's bill: %d bills", n)
	}
	g.a.RecurringBillsTick()
	g.restart(t)
	g.a.RecurringBillsTick()
	if n := countRecurring(); n != 1 {
		t.Fatalf("a second pass or a restart added the bill again: %d", n)
	}
	g.advance(7 * 24 * time.Hour)
	g.a.RecurringBillsTick()
	if n := countRecurring(); n != 2 {
		t.Fatalf("the next week's bill: %d", n)
	}

	// The forecast counts the schedule's later weeks and runs the balance forward.
	f := g.a.ForecastFor(m)
	if f.Balance != nil || f.Days[0].Balance != nil {
		t.Fatal("a balance appeared before one was entered")
	}
	if _, err := g.a.SetBalance(m, "1000.00", "", "asha@shop"); err != nil {
		t.Fatal(err)
	}
	f = g.a.ForecastFor(m)
	var out int64
	for _, d := range f.Days {
		out += d.Out
	}
	if out < 2*250000 || f.Balance == nil || f.Days[13].Balance == nil {
		t.Fatalf("forecast: out %d, balance %+v", out, f.Balance)
	}
	low := false
	for _, fl := range f.Flags {
		low = low || fl.Kind == "balance_low"
	}
	if !low {
		t.Fatalf("₹1,000 against ₹2,500 a week should go below zero: %+v", f.Flags)
	}
	if _, err := g.a.StopRecurring(m, rb.ID); err != nil {
		t.Fatal(err)
	}
	g.advance(14 * 24 * time.Hour)
	g.a.RecurringBillsTick()
	if n := countRecurring(); n != 2 {
		t.Fatalf("a stopped schedule made another bill: %d", n)
	}
	if c, b := g.do(t, "GET", "/gw/v1/vendors", key, ""); c != 200 || !strings.Contains(b, "Sharma Dairy") {
		t.Fatalf("vendors: %d %s", c, b)
	}
	_ = app.Vendor{}
}
