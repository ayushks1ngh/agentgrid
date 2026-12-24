package app

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Statements (ADR-052). A shop's money arrives in its bank account with each
// UPI payment (the network keeps no balance), so its "settlement report" is a
// statement of what was paid and refunded, per day, and what is still waiting
// for a bank's answer. The statement is built from the gateway's orders and
// their payments' states; it moves nothing.

var ist = time.FixedZone("IST", 5*3600+1800)

// StatementRow is one payment or refund.
type StatementRow struct {
	At      time.Time `json:"at"`
	Day     string    `json:"day"`     // in India time
	Kind    string    `json:"kind"`    // PAYMENT, REFUND
	Status  string    `json:"status"`  // SETTLED, IN_DOUBT
	OrderID string    `json:"orderId"` // the shop's own order id
	Gateway string    `json:"gatewayId"`
	TxnID   string    `json:"txnId"`
	Payer   string    `json:"payer,omitempty"`
	Amount  int64     `json:"amountPaise"` // refunds negative
}

// Statement is the rows and their totals.
type Statement struct {
	From        string           `json:"from"`
	To          string           `json:"to"`
	Rows        []StatementRow   `json:"rows"`
	Paid        int64            `json:"paidPaise"`
	Refunded    int64            `json:"refundedPaise"`
	Net         int64            `json:"netPaise"`
	InDoubt     int64            `json:"inDoubtPaise"` // not in the net until a bank answers
	Payments    int              `json:"payments"`
	Refunds     int              `json:"refunds"`
	Days        map[string]int64 `json:"days"` // net per day
	GeneratedAt time.Time        `json:"generatedAt"`
}

// BuildStatement covers days from..to (inclusive, India time, YYYY-MM-DD).
func (a *App) BuildStatement(m Merchant, from, to string) (Statement, error) {
	f, err1 := time.ParseInLocation("2006-01-02", from, ist)
	t, err2 := time.ParseInLocation("2006-01-02", to, ist)
	if err1 != nil || err2 != nil || t.Before(f) || t.Sub(f) > 366*24*time.Hour {
		return Statement{}, fmt.Errorf("%w: from and to are dates like 2026-10-01, at most a year apart", ErrInvalid)
	}
	end := t.Add(24 * time.Hour)
	st := Statement{From: from, To: to, Rows: []StatementRow{}, Days: map[string]int64{}, GeneratedAt: a.now()}
	a.gmu.Lock()
	var mine []*Order
	for _, o := range a.orders {
		if owns(m, o) {
			mine = append(mine, o)
		}
	}
	a.gmu.Unlock()
	for _, o := range mine {
		a.syncOrder(o)
	}
	a.gmu.Lock()
	for _, o := range mine {
		add := func(kind, status, txn, payer string, at time.Time, amt int64) {
			if at.Before(f) || !at.Before(end) {
				return
			}
			st.Rows = append(st.Rows, StatementRow{At: at, Day: at.In(ist).Format("2006-01-02"), Kind: kind, Status: status, OrderID: o.OrderID, Gateway: o.ID, TxnID: txn, Payer: payer, Amount: amt})
		}
		for _, at := range o.Attempts {
			switch {
			case at.State == "SUCCESS":
				add("PAYMENT", "SETTLED", at.TxnID, at.Payer, at.At, o.Amount)
			case at.State != stateAbandoned && !isFinal(at.State):
				add("PAYMENT", "IN_DOUBT", at.TxnID, at.Payer, at.At, o.Amount)
			}
		}
		for _, r := range o.Refunds {
			switch r.status() {
			case RefundProcessed:
				add("REFUND", "SETTLED", r.TxnID, r.Payer, r.At, -r.Amount)
			case RefundPending:
				add("REFUND", "IN_DOUBT", r.TxnID, r.Payer, r.At, -r.Amount)
			}
		}
	}
	a.gmu.Unlock()
	sort.Slice(st.Rows, func(i, j int) bool { return st.Rows[i].At.Before(st.Rows[j].At) })
	for _, r := range st.Rows {
		if r.Status == "IN_DOUBT" {
			if r.Amount > 0 {
				st.InDoubt += r.Amount
			} else {
				st.InDoubt -= r.Amount
			}
			continue
		}
		if r.Kind == "PAYMENT" {
			st.Paid += r.Amount
			st.Payments++
		} else {
			st.Refunded += -r.Amount
			st.Refunds++
		}
		st.Days[r.Day] += r.Amount
	}
	st.Net = st.Paid - st.Refunded
	return st, nil
}

// cell keeps a spreadsheet from running text as a formula (CSV injection).
func cell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

var statementHeader = []string{"Date (IST)", "Time (IST)", "Type", "Status", "Order", "Gateway id", "Transaction", "Payer", "Amount (Rs)"}

func (st Statement) table() [][]any {
	rows := make([][]any, 0, len(st.Rows)+4)
	for _, r := range st.Rows {
		rows = append(rows, []any{r.Day, r.At.In(ist).Format("15:04:05"), r.Kind, r.Status, cell(r.OrderID), r.Gateway, r.TxnID, cell(r.Payer), float64(r.Amount) / 100})
	}
	rows = append(rows, []any{}, []any{"Paid", "", "", "", "", "", "", "", float64(st.Paid) / 100},
		[]any{"Refunded", "", "", "", "", "", "", "", -float64(st.Refunded) / 100}, []any{"Net", "", "", "", "", "", "", "", float64(st.Net) / 100},
		[]any{"Waiting for a bank (not in net)", "", "", "", "", "", "", "", float64(st.InDoubt) / 100})
	return rows
}

func (st Statement) csv() []byte {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	w.Write(statementHeader)
	for _, r := range st.table() {
		rec := make([]string, len(statementHeader))
		for i := range r {
			switch v := r[i].(type) {
			case float64:
				rec[i] = fmt.Sprintf("%.2f", v)
			default:
				rec[i] = fmt.Sprint(v)
			}
		}
		w.Write(rec)
	}
	w.Flush()
	return b.Bytes()
}

func (a *App) reportRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/reports/statement", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		today := a.now().In(ist).Format("2006-01-02")
		from, to := q.Get("from"), q.Get("to")
		if to == "" {
			to = today
		}
		if from == "" {
			from = a.now().In(ist).AddDate(0, 0, -29).Format("2006-01-02")
		}
		st, err := a.BuildStatement(m, from, to)
		if err != nil {
			gwErr(w, err)
			return
		}
		name := fmt.Sprintf("statement-%s-%s-to-%s", m.ID, from, to)
		w.Header().Set("Cache-Control", "no-store")
		switch q.Get("format") {
		case "csv":
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
			w.Write(st.csv())
		case "xlsx":
			b, err := xlsxSheet("Statement", statementHeader, st.table())
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": "could not make the file"})
				return
			}
			w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.xlsx"`)
			w.Write(b)
		default:
			writeJSON(w, 200, map[string]any{"from": st.From, "to": st.To, "rows": st.Rows, "paidPaise": st.Paid, "refundedPaise": st.Refunded,
				"netPaise": st.Net, "inDoubtPaise": st.InDoubt, "payments": st.Payments, "refunds": st.Refunds, "days": st.Days, "generatedAt": st.GeneratedAt})
		}
	})
}
