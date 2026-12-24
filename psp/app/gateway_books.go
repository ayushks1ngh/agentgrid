package app

import (
	"bytes"

	"connectrpc.com/connect"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// A shop's books, kept by an agent and decided by people (ADR-092), after Blaze's "AI CFO" and
// Runtime's ops agents:
//   - Bills: vendors and bills to pay. An agent (over MCP, scope bills:write) or a person adds
//     one; only a named person with the owner or finance role pays it, in the console, with the
//     shop's UPI PIN, used for that one payment. Nothing pays itself.
//   - Forecast: the next 14 days of money expected in (issued invoices, subscription charges, the
//     usual takings) and out (bills due), and flags when something looks wrong. The PSP never sees
//     the shop's bank balance (the switch holds none), so this is a forecast of flows, not a balance.
//   - Agent log: every MCP call on the shop, exportable as CSV with personal details removed.
// Invoice chasing lives with the follow-ups (gateway_digest.go): its tone now rises with lateness.

const docBill = "bill"

// ShopBill is something the shop owes.
type ShopBill struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"-"`
	Vendor     string    `json:"vendor"`
	PayTo      string    `json:"payTo"` // the vendor's UPI address
	Amount     int64     `json:"amountPaise"`
	Due        time.Time `json:"due"`
	Note       string    `json:"note,omitempty"`
	Status     string    `json:"status"`           // OPEN, PAYING, PAID, FAILED, DECLINED
	Reason     string    `json:"reason,omitempty"` // why the last payment did not go through
	AddedBy    string    `json:"addedBy"`
	DecidedBy  string    `json:"decidedBy,omitempty"`
	TxnID      string    `json:"txnId,omitempty"`
	Created    time.Time `json:"created"`
}

type booksStore struct {
	mu    sync.Mutex
	bills map[string]*ShopBill
	more  booksMore // vendors, recurring bills and balances (ADR-102)
}

// ShopBillInput adds a bill.
type ShopBillInput struct {
	Vendor string `json:"vendor"`
	PayTo  string `json:"payTo"`
	Amount string `json:"amount"`
	Due    string `json:"due"` // YYYY-MM-DD
	Note   string `json:"note"`
}

// AddBill records a bill to pay. by says who: a person's email or "agent:<key id>".
func (a *App) AddBill(m Merchant, in ShopBillInput, by string) (ShopBill, error) {
	vendor, to := strings.TrimSpace(in.Vendor), strings.ToLower(strings.TrimSpace(in.PayTo))
	amt, err := ParseAmount(in.Amount)
	if err != nil {
		return ShopBill{}, err
	}
	due, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(in.Due), shopZone)
	switch {
	case vendor == "" || len([]rune(vendor)) > 80:
		return ShopBill{}, fmt.Errorf("%w: name the vendor, up to 80 characters", ErrInvalid)
	case !strings.Contains(to, "@") || len(to) > 256:
		return ShopBill{}, fmt.Errorf("%w: the vendor's UPI address looks like name@bank", ErrInvalid)
	case strings.EqualFold(to, m.VPA):
		return ShopBill{}, fmt.Errorf("%w: a shop cannot pay itself", ErrInvalid)
	case err != nil:
		return ShopBill{}, fmt.Errorf("%w: the due date looks like 2026-11-30", ErrInvalid)
	case len([]rune(in.Note)) > 140:
		return ShopBill{}, fmt.Errorf("%w: keep the note under 140 characters", ErrInvalid)
	}
	b := &ShopBill{ID: randomID("bill_"), MerchantID: m.ID, Vendor: vendor, PayTo: to, Amount: amt, Due: due, Note: strings.TrimSpace(in.Note),
		Status: "OPEN", AddedBy: by, Created: a.now()}
	a.books.mu.Lock()
	if a.books.bills == nil {
		a.books.bills = map[string]*ShopBill{}
	}
	a.books.bills[b.ID] = b
	cp := *b
	a.books.mu.Unlock()
	return cp, a.putDoc(docBill, b.ID, billDoc(cp))
}

// billDoc is what is stored: the bill and its shop.
func billDoc(b ShopBill) map[string]any {
	raw, _ := json.Marshal(b)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["merchantId"] = b.MerchantID
	return m
}

// Bills lists a shop's bills, the state of any payment brought up to date (and saved, so a
// restart does not leave a bill "paying").
func (a *App) Bills(m Merchant) []ShopBill {
	a.books.mu.Lock()
	out, changed, unknown := []ShopBill{}, []ShopBill{}, []string{}
	for _, b := range a.books.bills {
		if b.MerchantID != m.ID {
			continue
		}
		if b.Status == "PAYING" && b.TxnID != "" {
			a.mu.Lock()
			p := a.payments[b.TxnID]
			if p == nil { // the app restarted since: ask the switch instead (below, outside the locks)
				unknown = append(unknown, b.ID)
			}
			if p != nil {
				switch {
				case p.State == "SUCCESS":
					b.Status = "PAID"
					changed = append(changed, *b)
				case isFinal(p.State):
					b.Status, b.Reason = "FAILED", p.Message
					changed = append(changed, *b)
				}
			}
			a.mu.Unlock()
		}
		out = append(out, *b)
	}
	a.books.mu.Unlock()
	for _, id := range unknown {
		if b, ok := a.settleFromSwitch(m, id); ok {
			changed = append(changed, b)
			for i := range out {
				if out[i].ID == id {
					out[i] = b
				}
			}
		}
	}
	for _, b := range changed {
		_ = a.putDoc(docBill, b.ID, billDoc(b))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Due.Before(out[j].Due) })
	return out
}

// settleFromSwitch reads a bill's payment from the switch when this app no longer remembers it.
// A payment the switch never saw was never sent, so the bill can be paid again.
func (a *App) settleFromSwitch(m Merchant, id string) (ShopBill, bool) {
	a.books.mu.Lock()
	b, err := a.bill(m, id)
	if err != nil || b.Status != "PAYING" {
		a.books.mu.Unlock()
		return ShopBill{}, false
	}
	txn := b.TxnID
	a.books.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchc.GetTxnStatus(ctx, connect.NewRequest(&openupiv1.GetTxnStatusRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: txn, MsgId: fmt.Sprintf("s%d", a.now().UnixNano()), ParticipantId: a.cfg.ID}}))
	a.books.mu.Lock()
	defer a.books.mu.Unlock()
	switch {
	case err != nil && connect.CodeOf(err) == connect.CodeNotFound:
		b.Status, b.TxnID, b.Reason = "OPEN", "", "The payment was never sent; you can pay this bill again."
	case err != nil:
		return ShopBill{}, false // try again on the next look
	default:
		st := short(resp.Msg.GetState().String(), "TXN_STATE_")
		switch {
		case st == "SUCCESS":
			b.Status = "PAID"
		case isFinal(st):
			b.Status, b.Reason = "FAILED", "The bank said "+strings.ToLower(strings.ReplaceAll(short(resp.Msg.GetCode().String(), "RESPONSE_CODE_"), "_", " "))+"."
		default:
			return ShopBill{}, false
		}
	}
	return *b, true
}

func (a *App) bill(m Merchant, id string) (*ShopBill, error) {
	b, ok := a.books.bills[id]
	if !ok || b.MerchantID != m.ID {
		return nil, ErrNotFound
	}
	return b, nil
}

// PayBill pays a bill from the shop's account with the shop's UPI PIN, used for this one payment.
// person is the named person deciding; the caller checked their role.
func (a *App) PayBill(ctx context.Context, m Merchant, id, pin, person string) (ShopBill, error) {
	if pin == "" || len(pin) > 12 {
		return ShopBill{}, fmt.Errorf("%w: the shop's UPI PIN is needed to pay a bill", ErrInvalid)
	}
	a.books.mu.Lock()
	b, err := a.bill(m, id)
	if err != nil {
		a.books.mu.Unlock()
		return ShopBill{}, err
	}
	if b.Status != "OPEN" && b.Status != "FAILED" {
		cp := *b
		a.books.mu.Unlock()
		return cp, fmt.Errorf("%w: this bill is %s", ErrConflict, strings.ToLower(b.Status))
	}
	b.Status, b.DecidedBy = "PAYING", person // one decision at a time
	a.books.mu.Unlock()
	txn, err := a.newTxnID(m.VPA)
	if err == nil {
		b.TxnID = txn.String()
		_, err = a.payOnce(ctx, Input{From: m.VPA, To: b.PayTo, Amount: rupees(b.Amount), PIN: pin, Note: "Bill " + text(b.Vendor, 40)}, txn)
	}
	a.books.mu.Lock()
	if err != nil {
		b.Status, b.TxnID = "OPEN", ""
	}
	cp := *b
	a.books.mu.Unlock()
	_ = a.putDoc(docBill, cp.ID, billDoc(cp))
	if err != nil {
		return cp, err
	}
	for _, x := range a.Bills(m) { // the state as the payment left it
		if x.ID == id {
			cp = x
		}
	}
	return cp, nil
}

// DeclineBill marks a bill as not to be paid.
func (a *App) DeclineBill(m Merchant, id, person string) (ShopBill, error) {
	a.books.mu.Lock()
	b, err := a.bill(m, id)
	if err != nil {
		a.books.mu.Unlock()
		return ShopBill{}, err
	}
	if b.Status != "OPEN" && b.Status != "FAILED" {
		cp := *b
		a.books.mu.Unlock()
		return cp, fmt.Errorf("%w: this bill is %s", ErrConflict, strings.ToLower(b.Status))
	}
	b.Status, b.DecidedBy = "DECLINED", person
	cp := *b
	a.books.mu.Unlock()
	return cp, a.putDoc(docBill, cp.ID, billDoc(cp))
}

func (a *App) loadBillDocs(ctx context.Context, d DocStore) error {
	raw, err := d.LoadDocs(ctx, docBill)
	if err != nil {
		return err
	}
	a.books.mu.Lock()
	defer a.books.mu.Unlock()
	if a.books.bills == nil {
		a.books.bills = map[string]*ShopBill{}
	}
	for _, r := range raw {
		var b ShopBill
		var shop struct {
			MerchantID string `json:"merchantId"`
		}
		if err := json.Unmarshal(r, &b); err != nil || json.Unmarshal(r, &shop) != nil {
			return fmt.Errorf("a stored bill cannot be read: %w", err)
		}
		b.MerchantID = shop.MerchantID
		a.books.bills[b.ID] = &b
	}
	return nil
}

// ---- forecast and flags ----

// ForecastDay is one day's expected money in and out, in paise.
type ForecastDay struct {
	Day   string   `json:"day"`
	In    int64    `json:"in"`
	Out   int64    `json:"out"`
	Net   int64    `json:"net"`
	Notes []string `json:"notes,omitempty"`
	// Balance is the expected balance at the day's end, when the shop's balance is known (ADR-102).
	Balance *int64 `json:"balance,omitempty"`
}

// Flag is something a person should look at.
type Flag struct {
	Kind  string `json:"kind"`  // takings_low, takings_high, refunds_high, failures_high, bills_exceed_income
	Level string `json:"level"` // warn, alert
	Text  string `json:"text"`
}

// Forecast is the next 14 days and the flags.
type Forecast struct {
	Days        []ForecastDay `json:"days"`
	TypicalDay  int64         `json:"typicalDayPaise"` // the median day's takings over the last 28 days
	In14, Out14 int64         `json:"-"`
	Flags       []Flag        `json:"flags"`
	Basis       string        `json:"basis"`
	Balance     *Balance      `json:"balance,omitempty"` // where the running balance starts
}

func median(xs []int64) int64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]int64(nil), xs...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

// ForecastFor builds the shop's forecast and flags from what the PSP knows.
func (a *App) ForecastFor(m Merchant) Forecast {
	now := a.now().In(shopZone)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, shopZone)
	dayKey := func(t time.Time) string { return t.In(shopZone).Format("2006-01-02") }
	takings := map[string]int64{}
	var refunds7, paid7, failed1, tried1 int64
	t := &shopTools{a: a, m: m}
	for _, o := range t.orders() {
		if o.Test {
			continue
		}
		if o.Status == "PAID" || o.Status == "REVERSED" && o.refunded() > 0 {
			takings[dayKey(o.CreatedAt)] += o.Amount
			if today.Sub(o.CreatedAt) < 7*24*time.Hour {
				paid7 += o.Amount
				refunds7 += o.refunded()
			}
		}
		if now.Sub(o.CreatedAt) < 24*time.Hour && len(o.Attempts) > 0 {
			tried1++
			if o.Status == "FAILED" {
				failed1++
			}
		}
	}
	var past []int64
	for i := 1; i <= 28; i++ {
		past = append(past, takings[dayKey(today.AddDate(0, 0, -i))])
	}
	typical := median(past)
	days := make([]ForecastDay, 14)
	idx := map[string]int{}
	for i := range days {
		d := today.AddDate(0, 0, i)
		days[i] = ForecastDay{Day: dayKey(d), In: typical}
		idx[days[i].Day] = i
	}
	add := func(when time.Time, in, out int64, note string) {
		k := dayKey(when)
		if when.Before(today) { // overdue: expected today
			k = dayKey(today)
		}
		if i, ok := idx[k]; ok {
			days[i].In += in
			days[i].Out += out
			days[i].Notes = append(days[i].Notes, note)
		}
	}
	a.gmu.Lock()
	for _, inv := range a.invoices {
		if inv.MerchantID == m.ID && inv.Status == "ISSUED" && !inv.DueAt.IsZero() {
			add(inv.DueAt, inv.Total, 0, "Invoice "+inv.Number+" due")
		}
	}
	for _, s := range a.subs {
		if s.MerchantID == m.ID && (s.Status == "ACTIVE" || s.Status == "TRIALING") && !s.NextChargeAt.IsZero() {
			add(s.NextChargeAt, s.Amount+s.Adjust, 0, "Subscription charge")
		}
	}
	a.gmu.Unlock()
	var billsSoon int64
	for _, b := range a.Bills(m) {
		if b.Status == "OPEN" || b.Status == "FAILED" {
			add(b.Due, 0, b.Amount, "Bill: "+b.Vendor)
			if b.Due.Before(today.AddDate(0, 0, 7)) {
				billsSoon += b.Amount
			}
		}
	}
	end := today.AddDate(0, 0, len(days))
	for _, r := range a.RecurringBills(m) { // the periods not yet made into bills
		for due := r.NextDue; r.Active && due.Before(end); due = nextAfter(due, r.Every) {
			add(due, 0, r.Amount, "Recurring bill: "+r.Vendor)
		}
	}
	f := Forecast{Days: days, TypicalDay: typical, Flags: []Flag{},
		Basis: "Money in: issued invoices on their due date, subscription charges, and the median day's takings of the last 28 days. Money out: open bills on their due date, and recurring bills to come. Your bank balance is not known here: enter it to see it run forward."}
	bal, haveBal := a.balanceFor(context.Background(), m)
	var in7 int64
	running, lowest, lowDay := bal.Amount, int64(0), ""
	for i, d := range days {
		days[i].Net = d.In - d.Out
		if i < 7 {
			in7 += d.In
		}
		if haveBal {
			running += days[i].Net
			v := running
			days[i].Balance = &v
			if v < lowest {
				lowest, lowDay = v, d.Day
			}
		}
	}
	if haveBal {
		f.Balance = &bal
		f.Basis = strings.Replace(f.Basis, "Your bank balance is not known here: enter it to see it run forward.", "The balance runs forward from "+map[string]string{"bank": "your bank's figure", "entered": "the figure you entered"}[bal.Source]+" of "+bal.AsOf.In(shopZone).Format("2 Jan")+"; money that moved since then is not in it.", 1)
		if lowDay != "" {
			f.Flags = append(f.Flags, Flag{"balance_low", "alert", fmt.Sprintf("On these figures the balance goes below zero on %s, to %s.", lowDay, rupeeText(lowest))})
		}
	}
	// Flags. Each says what it saw, in money, so a person can judge it.
	todayTakings := takings[dayKey(today)]
	switch {
	case typical >= 50000 && now.Hour() >= 18 && todayTakings < typical*4/10:
		f.Flags = append(f.Flags, Flag{"takings_low", "warn", fmt.Sprintf("Today's takings are %s, well under a usual day (%s).", rupeeText(todayTakings), rupeeText(typical))})
	case typical >= 50000 && todayTakings > typical*5/2:
		f.Flags = append(f.Flags, Flag{"takings_high", "warn", fmt.Sprintf("Today's takings are %s, far above a usual day (%s). Worth a look if you don't know why.", rupeeText(todayTakings), rupeeText(typical))})
	}
	if paid7 > 0 && refunds7*10 > paid7 {
		f.Flags = append(f.Flags, Flag{"refunds_high", "alert", fmt.Sprintf("Refunds this week are %s of %s taken: more than one in ten.", rupeeText(refunds7), rupeeText(paid7))})
	}
	if tried1 >= 5 && failed1*10 > tried1*3 {
		f.Flags = append(f.Flags, Flag{"failures_high", "alert", fmt.Sprintf("%d of %d payments in the last day failed.", failed1, tried1)})
	}
	if billsSoon > 0 && billsSoon > in7 {
		f.Flags = append(f.Flags, Flag{"bills_exceed_income", "alert", fmt.Sprintf("Bills of %s are due this week, more than the %s expected in.", rupeeText(billsSoon), rupeeText(in7))})
	}
	return f
}

// ---- the agent log, with personal details removed ----

var piiPatterns = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), "[email]"},
	{regexp.MustCompile(`\b[A-Za-z0-9._-]{2,}@[A-Za-z]{2,}\b`), "[upi address]"},
	{regexp.MustCompile(`\b[A-Z]{5}[0-9]{4}[A-Z]\b`), "[PAN]"},
	{regexp.MustCompile(`\b[0-9]{4}\s?[0-9]{4}\s?[0-9]{4}\b`), "[12-digit number]"},
	{regexp.MustCompile(`(\+91[\s-]?)?\b[6-9][0-9]{9}\b`), "[phone]"},
}

// RedactPII removes emails, UPI addresses, PANs, 12-digit numbers (Aadhaar-like) and Indian
// mobile numbers from free text.
func RedactPII(s string) string {
	for _, p := range piiPatterns {
		s = p.re.ReplaceAllString(s, p.with)
	}
	return s
}

func (a *App) agentLogCSV(m Merchant) []byte {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"at", "agent", "tool", "outcome", "reason", "args_sha256"})
	for _, r := range a.mcpAudit.list(m.ID) {
		_ = w.Write([]string{r.At.In(shopZone).Format(time.RFC3339), RedactPII(r.Agent), r.Tool, r.Outcome, cell(RedactPII(r.Reason)), r.ArgsSHA256})
	}
	for _, b := range a.Bills(m) {
		if strings.HasPrefix(b.AddedBy, "agent:") {
			_ = w.Write([]string{b.Created.In(shopZone).Format(time.RFC3339), b.AddedBy, "propose_bill_payment", strings.ToLower(b.Status), cell(RedactPII("bill for " + b.Vendor + ", " + rupeeText(b.Amount))), ""})
		}
	}
	w.Flush()
	return buf.Bytes()
}

// ---- routes ----

func (a *App) booksRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	person := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		if au := a.cfg.Gateway.Auth; au != nil && r.Header.Get("Authorization") == "" {
			if sess, ok := au.FromRequest(r); ok {
				return sess.Email, true
			}
		}
		writeJSON(w, 403, map[string]string{"error": "A person pays or declines bills, signed in to the console; a key cannot."})
		return "", false
	}
	a.booksMoreRoutes(mux, auth, func(w http.ResponseWriter, r *http.Request) (string, bool) {
		if au := a.cfg.Gateway.Auth; au != nil && r.Header.Get("Authorization") == "" {
			if sess, ok := au.FromRequest(r); ok {
				return sess.Email, true
			}
		}
		writeJSON(w, 403, map[string]string{"error": "A person does this, signed in to the console; a key cannot."})
		return "", false
	})
	mux.HandleFunc("GET /gw/v1/bills", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		writeJSON(w, 200, map[string]any{"bills": a.Bills(m)})
	})
	mux.HandleFunc("POST /gw/v1/bills", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in ShopBillInput
		if !readBody(w, r, &in) {
			return
		}
		by := "key:" + m.KeyID
		if au := a.cfg.Gateway.Auth; au != nil && r.Header.Get("Authorization") == "" {
			if sess, ok := au.FromRequest(r); ok {
				by = sess.Email
			}
		}
		b, err := a.AddBill(m, in, by)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, b)
	})
	mux.HandleFunc("POST /gw/v1/bills/{id}/pay", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		who, ok := person(w, r)
		if !ok {
			return
		}
		var in struct{ PIN string }
		if !readBody(w, r, &in) {
			return
		}
		b, err := a.PayBill(r.Context(), m, r.PathValue("id"), in.PIN, who)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, b)
	})
	mux.HandleFunc("POST /gw/v1/bills/{id}/decline", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		who, ok := person(w, r)
		if !ok {
			return
		}
		b, err := a.DeclineBill(m, r.PathValue("id"), who)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, b)
	})
	mux.HandleFunc("GET /gw/v1/forecast", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		writeJSON(w, 200, a.ForecastFor(m))
	})
	mux.HandleFunc("GET /gw/v1/agent/audit.csv", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="agent-log.csv"`)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(a.agentLogCSV(m))
	})
}
