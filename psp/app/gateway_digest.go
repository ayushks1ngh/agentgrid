package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// The daily summary and drafted follow-ups (ADR-073). The summary is a day's money in and
// out, compared with the day before, and what is waiting on a person. Follow-ups are messages
// drafted for customers whose payment failed and for overdue invoices; a person reads each,
// then sends it themselves (WhatsApp share, or the invoice reminder) or dismisses it. Nothing
// here sends a message or moves money by itself.

const docFollowups = "followups"

// shopZone is the day boundary for summaries: India by default.
var shopZone = func() *time.Location {
	if l, err := time.LoadLocation("Asia/Kolkata"); err == nil {
		return l
	}
	return time.FixedZone("IST", 5*3600+1800)
}()

type dismissed struct {
	mu sync.Mutex
	by map[string]map[string]bool // shop -> follow-up key
}

func (d *dismissed) has(shop, key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.by[shop][key]
}

// Digest is one day at a shop.
type Digest struct {
	Day       string           `json:"day"` // YYYY-MM-DD in the shop's zone
	Taken     map[string]int64 `json:"takenMinor"`
	TakenText string           `json:"taken"`
	Paid      int              `json:"paid"`
	Failed    int              `json:"failed"`
	Pending   int              `json:"pending"`
	Refunded  map[string]int64 `json:"refundedMinor"`
	// Change is INR taken against the day before, in percent; nil when the day before took nothing.
	Change    *int     `json:"changePercent,omitempty"`
	Attention string   `json:"attention"`
	FollowUps int      `json:"followUps"`
	Lines     []string `json:"lines"` // the summary in sentences, for a screen or a message
}

func moneyText(m map[string]int64) string {
	var parts []string
	for _, cur := range sortedKeys(m) {
		if m[cur] != 0 {
			parts = append(parts, FormatMoney(cur, m[cur])+" "+cur)
		}
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, " and ")
}

// DigestFor is the summary of one day (in the shop's zone) for a shop in one mode.
func (a *App) DigestFor(m Merchant, day time.Time) Digest {
	t := &shopTools{a: a, m: m}
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, shopZone)
	prevStart, end := start.AddDate(0, 0, -1), start.AddDate(0, 0, 1)
	d := Digest{Day: start.Format("2006-01-02"), Taken: map[string]int64{}, Refunded: map[string]int64{}}
	var prevINR int64
	for _, o := range t.orders() {
		at := o.paidAt()
		if o.Status == "PAID" && !at.Before(prevStart) && at.Before(start) && currencyOf(o.Currency) == "INR" {
			prevINR += o.Amount
		}
		if o.CreatedAt.Before(start) && !(o.Status == "PAID" && !at.Before(start)) || !o.CreatedAt.Before(end) {
			continue
		}
		switch o.Status {
		case "PAID":
			if at.Before(end) {
				d.Paid++
				d.Taken[currencyOf(o.Currency)] += o.Amount
			}
		case "FAILED":
			d.Failed++
		case "PROCESSING":
			d.Pending++
		}
		for _, r := range o.Refunds {
			if r.status() == RefundProcessed {
				d.Refunded[currencyOf(o.Currency)] += r.Amount
			}
		}
	}
	if prevINR > 0 {
		c := int((d.Taken["INR"] - prevINR) * 100 / prevINR)
		d.Change = &c
	}
	d.TakenText = moneyText(d.Taken)
	d.Attention = t.attention()
	d.FollowUps = len(a.FollowUps(m, ""))
	d.Lines = append(d.Lines, fmt.Sprintf("On %s you took %s from %d paid order(s).", start.Format("Mon 2 Jan"), d.TakenText, d.Paid))
	if d.Change != nil {
		dir := "more"
		if *d.Change < 0 {
			dir = "less"
		}
		d.Lines = append(d.Lines, fmt.Sprintf("That is %d%% %s than the day before (in rupees).", abs(*d.Change), dir))
	}
	if d.Failed+d.Pending > 0 {
		d.Lines = append(d.Lines, fmt.Sprintf("%d payment(s) failed and %d are still being confirmed by the banks (not failed; do not ask for them again).", d.Failed, d.Pending))
	}
	if r := moneyText(d.Refunded); r != "nothing" {
		d.Lines = append(d.Lines, "Refunded "+r+".")
	}
	if d.FollowUps > 0 {
		d.Lines = append(d.Lines, fmt.Sprintf("%d follow-up(s) are drafted for you to review.", d.FollowUps))
	}
	if d.Attention != "Nothing is waiting on a person." {
		d.Lines = append(d.Lines, d.Attention)
	}
	return d
}

// requestBase is the address a request came to, for links when no public address is configured.
func requestBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// FollowUp is a message drafted for a person to review and send.
type FollowUp struct {
	Key      string    `json:"key"`  // stable: dismissing it keeps it gone
	Kind     string    `json:"kind"` // payment_failed, invoice_overdue
	Title    string    `json:"title"`
	To       string    `json:"to,omitempty"` // who it is for, as known (a UPI address, a customer name)
	Text     string    `json:"text"`
	WhatsApp string    `json:"whatsapp"`         // a share link with the text; the person picks the chat
	Action   string    `json:"action,omitempty"` // remind_invoice: the invoice reminder route sends it (email when set up)
	Target   string    `json:"target,omitempty"` // the invoice or order id
	At       time.Time `json:"at"`
}

// FollowUps drafts messages for failed payments on open orders (last 7 days) and overdue invoices.
// fallback is the address to put in links when the gateway has no public address configured.
func (a *App) FollowUps(m Merchant, fallback string) []FollowUp {
	t := &shopTools{a: a, m: m}
	now := a.now()
	name := m.Name
	if m.BrandName != "" {
		name = m.BrandName
	}
	base := a.publicBase(m.ID)
	if base == "" {
		base = fallback
	}
	page := func(path string) string { return base + path }
	var out []FollowUp
	for _, o := range t.orders() {
		tried := o.Status == "FAILED" || o.Status == "EXPIRED" && len(o.Attempts) > 0 // tried, failed, and maybe ran out of time
		if !tried || now.Sub(o.CreatedAt) > 7*24*time.Hour {
			continue
		}
		key := "failed:" + o.ID
		if a.followDismissed.has(m.ID, key) {
			continue
		}
		amt := FormatMoney(o.Currency, o.Amount) + " " + currencyOf(o.Currency)
		var text string
		if now.Before(o.ExpiresAt) {
			text = fmt.Sprintf("Hi, your payment of %s to %s didn't go through, and nothing was taken. You can try again here: %s", amt, name, page("/checkout/"+o.ID))
		} else {
			text = fmt.Sprintf("Hi, your payment of %s to %s didn't go through, and nothing was taken. Reply here and we'll send you a new payment link.", amt, name)
		}
		out = append(out, FollowUp{Key: key, Kind: "payment_failed", Title: "Payment failed: " + o.OrderID + " (" + amt + ")", To: payerOf(&o), Text: text,
			WhatsApp: "https://wa.me/?text=" + url.QueryEscape(text), Target: o.ID, At: o.CreatedAt})
	}
	a.gmu.Lock()
	var due []Invoice
	for _, inv := range a.invoices {
		if inv.MerchantID == m.ID && inv.Status == "ISSUED" && !inv.DueAt.IsZero() && now.After(inv.DueAt) {
			due = append(due, *inv)
		}
	}
	a.gmu.Unlock()
	for _, inv := range due {
		key := "invoice:" + inv.ID
		if a.followDismissed.has(m.ID, key) {
			continue
		}
		// Chasing (ADR-092): the tone rises with lateness, and the title says which step this is.
		late := int(now.Sub(inv.DueAt).Hours() / 24)
		step, text := "first reminder", fmt.Sprintf("Hi %s, a gentle reminder: invoice %s from %s for %s was due on %s. You can view and pay it here: %s", inv.To.Name, inv.Number, inv.From.Name, rupeeText(inv.Total), inv.DueAt.In(shopZone).Format("2 Jan"), page("/invoice/"+inv.ID))
		switch {
		case late >= 14:
			step, text = "final reminder", fmt.Sprintf("Hi %s, invoice %s from %s for %s is now %d days overdue. Please pay it this week, or reply to tell us when you can: %s", inv.To.Name, inv.Number, inv.From.Name, rupeeText(inv.Total), late, page("/invoice/"+inv.ID))
		case late >= 7:
			step, text = "second reminder", fmt.Sprintf("Hi %s, invoice %s from %s for %s was due on %s and is still open. Could you pay it in the next few days? %s", inv.To.Name, inv.Number, inv.From.Name, rupeeText(inv.Total), inv.DueAt.In(shopZone).Format("2 Jan"), page("/invoice/"+inv.ID))
		}
		out = append(out, FollowUp{Key: key, Kind: "invoice_overdue", Title: "Invoice overdue, " + step + ": " + inv.Number + " (" + rupeeText(inv.Total) + ")", To: inv.To.Name, Text: text,
			WhatsApp: "https://wa.me/?text=" + url.QueryEscape(text), Action: "remind_invoice", Target: inv.ID, At: inv.DueAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// DismissFollowUp hides a follow-up for good.
func (a *App) DismissFollowUp(m Merchant, key string) error {
	if !strings.HasPrefix(key, "failed:") && !strings.HasPrefix(key, "invoice:") || len(key) > 80 {
		return fmt.Errorf("%w: unknown follow-up", ErrInvalid)
	}
	d := &a.followDismissed
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.by == nil {
		d.by = map[string]map[string]bool{}
	}
	set := map[string]bool{}
	for k := range d.by[m.ID] {
		set[k] = true
	}
	set[key] = true
	if err := a.putDoc(docFollowups, m.ID, set); err != nil {
		return err
	}
	d.by[m.ID] = set
	return nil
}

func (a *App) loadFollowupDocs(ctx context.Context, d DocStore) error {
	docs, err := d.LoadDocs(ctx, docFollowups)
	if err != nil {
		return err
	}
	fd := &a.followDismissed
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if fd.by == nil {
		fd.by = map[string]map[string]bool{}
	}
	for shop, raw := range docs {
		set := map[string]bool{}
		if err := json.Unmarshal(raw, &set); err != nil {
			return fmt.Errorf("stored follow-ups cannot be read: %w", err)
		}
		fd.by[shop] = set
	}
	return nil
}

func (a *App) digestRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/digest", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		day := a.now().In(shopZone).AddDate(0, 0, -1) // yesterday, by default
		if v := r.URL.Query().Get("day"); v != "" {
			t, err := time.ParseInLocation("2006-01-02", v, shopZone)
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": "day looks like 2026-10-31"})
				return
			}
			day = t
		}
		writeJSON(w, 200, a.DigestFor(m, day))
	})
	// What the console's bell shows (ADR-098): each kind of thing waiting on a person, with where
	// in the console it is dealt with. Empty when nothing waits.
	mux.HandleFunc("GET /gw/v1/notifications", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		type item struct {
			Kind  string `json:"kind"`
			Count int    `json:"count"`
			Text  string `json:"text"`
			Tab   string `json:"tab"`
		}
		n := (&shopTools{a: a, m: m}).waiting()
		items := []item{}
		add := func(kind string, c int, text, tab string) {
			if c > 0 {
				items = append(items, item{kind, c, fmt.Sprintf(text, c), tab})
			}
		}
		add("refunds", n.Refunds, "%d refund(s) waiting for a second person to approve", "orders")
		add("held", n.Held, "%d order(s) held by a rule", "splits")
		add("overdue", n.Overdue, "%d invoice(s) past their due date", "invoices")
		add("webhooks", n.Undelivered, "%d webhook(s) your server never accepted", "hooks")
		writeJSON(w, 200, map[string]any{"items": items})
	})
	mux.HandleFunc("GET /gw/v1/followups", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		f := a.FollowUps(m, requestBase(r))
		if f == nil {
			f = []FollowUp{}
		}
		writeJSON(w, 200, map[string]any{"followUps": f, "note": "Drafts only: nothing is sent until a person sends it."})
	})
	mux.HandleFunc("POST /gw/v1/followups/dismiss", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			Key string `json:"key"`
		}
		if !readBody(w, r, &in) {
			return
		}
		if err := a.DismissFollowUp(m, in.Key); err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"dismissed": true})
	})
}
