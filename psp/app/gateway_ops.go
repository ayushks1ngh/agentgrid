package app

import (
	"crypto/subtle"
	"fmt"
	"github.com/ayushks1ngh/npci/psp/authn"
	"net/http"
	"sort"
	"strings"
	"time"
)

// The operator summary is what the back office console shows about the shops this PSP serves:
// counts, money in and out, webhooks that are stuck, and the latest orders with the payer masked.
// It is read-only and carries no key, PIN, phone number, webhook secret or payment link. It is
// served on the protocol port only (never the people-facing one) and needs the operator's token
// as well, so a stolen client certificate alone does not read it. With no token configured the
// route does not exist.

// OpsSummary is the body of GET /gw/ops/summary.
type OpsSummary struct {
	GeneratedAt time.Time      `json:"generatedAt"`
	Merchants   []OpsMerchant  `json:"merchants"`
	Recent      []OpsOrder     `json:"recentOrders"`
	Totals      map[string]int `json:"orderTotals"`
	// SignIns is the latest console sign-in activity across shops (ADR-039 to ADR-042):
	// account, step, factor, result, address and browser; never a secret.
	SignIns []authn.Event `json:"signIns,omitempty"`
}

// OpsMerchant is one shop's numbers.
type OpsMerchant struct {
	ID                string         `json:"id"`
	Name              string         `json:"name"`
	Orders            map[string]int `json:"orders"` // by status
	Last24h           int            `json:"ordersLast24h"`
	PaidLast24hPaise  int64          `json:"paidLast24hPaise"`
	RefundedPaise     int64          `json:"refundedPaise"`
	Webhooks          map[string]int `json:"webhooks"` // PENDING DELIVERED ABANDONED
	OldestPendingSecs int64          `json:"oldestPendingWebhookSeconds"`
	ActiveLinks       int            `json:"activeLinks"`
}

// OpsOrder is one recent order, with who paid it masked.
type OpsOrder struct {
	ID        string    `json:"id"`
	Merchant  string    `json:"merchant"`
	OrderRef  string    `json:"orderRef"`
	Amount    int64     `json:"amountPaise"`
	Status    string    `json:"status"`
	Payer     string    `json:"payer,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// maskVPA keeps the first character and the handle: enough to tell two payers apart in an
// investigation, not enough to read who someone is.
func maskVPA(v string) string {
	name, handle, ok := strings.Cut(v, "@")
	if !ok || name == "" {
		return "***"
	}
	return name[:1] + "***@" + handle
}

// OpsSummary builds the summary. It brings every open order's status up to date first, so what
// the operator sees is not staler than what a shop would see.
func (a *App) OpsSummary() OpsSummary {
	a.gmu.Lock()
	ids := make([]string, 0, len(a.orders))
	for id := range a.orders {
		ids = append(ids, id)
	}
	a.gmu.Unlock()
	for _, id := range ids {
		a.GetOrder(id)
	}

	now := a.now()
	a.gmu.Lock()
	defer a.gmu.Unlock()
	out := OpsSummary{GeneratedAt: now, Totals: map[string]int{}}
	per := map[string]*OpsMerchant{}
	shops := a.merchantList()
	for _, m := range shops {
		per[m.ID] = &OpsMerchant{ID: m.ID, Name: m.Name, Orders: map[string]int{}, Webhooks: map[string]int{}}
	}
	var recent []*Order
	for _, o := range a.orders {
		m := per[o.MerchantID]
		if m == nil {
			continue
		}
		m.Orders[o.Status]++
		out.Totals[o.Status]++
		if now.Sub(o.CreatedAt) < 24*time.Hour {
			m.Last24h++
			if o.Status == "PAID" {
				m.PaidLast24hPaise += o.Amount
			}
		}
		for _, r := range o.Refunds {
			if r.status() == RefundProcessed {
				m.RefundedPaise += r.Amount
			}
		}
		for _, d := range o.hooks {
			if d.app != "" {
				continue
			}
			v := d.view()
			m.Webhooks[v.Status]++
			if v.Status == "PENDING" {
				if age := int64(now.Sub(d.created).Seconds()); age > m.OldestPendingSecs {
					m.OldestPendingSecs = age
				}
			}
		}
		recent = append(recent, o)
	}
	for _, l := range a.links {
		if m := per[l.MerchantID]; m != nil && !l.Cancelled && now.Before(l.ExpiresAt) {
			m.ActiveLinks++
		}
	}
	for _, m := range shops {
		out.Merchants = append(out.Merchants, *per[m.ID])
	}
	sort.Slice(recent, func(i, j int) bool {
		if !recent[i].CreatedAt.Equal(recent[j].CreatedAt) {
			return recent[i].CreatedAt.After(recent[j].CreatedAt)
		}
		return recent[i].ID > recent[j].ID
	})
	if len(recent) > 20 {
		recent = recent[:20]
	}
	for _, o := range recent {
		payer := ""
		for _, at := range o.Attempts {
			if at.Payer != "" {
				payer = maskVPA(at.Payer)
			}
		}
		out.Recent = append(out.Recent, OpsOrder{ID: o.ID, Merchant: o.Merchant, OrderRef: o.OrderID, Amount: o.Amount, Status: o.Status, Payer: payer, CreatedAt: o.CreatedAt})
	}
	if au := a.cfg.Gateway.Auth; au != nil {
		out.SignIns = au.RecentEvents(25)
	}
	return out
}

func (a *App) opsRoutes(mux *http.ServeMux) {
	tok := a.cfg.Gateway.OpsToken
	if tok == "" {
		return
	}
	a.opsActivationRoutes(mux, tok)
	mux.HandleFunc("GET /gw/ops/summary", func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "missing or wrong operator token"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, a.OpsSummary())
	})
	// The orders and their payments, for the back office to reconcile against the switch and settlement.
	mux.HandleFunc("GET /gw/ops/payments", func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "missing or wrong operator token"})
			return
		}
		var since time.Time
		if v := r.URL.Query().Get("since"); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": "since must be an RFC 3339 time"})
				return
			}
			since = t
		}
		limit := 0
		fmt.Sscanf(r.URL.Query().Get("limit"), "%d", &limit)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, map[string]any{"orders": a.OpsPayments(since, limit)})
	})
}

// OpsPayment is one order with every payment made for it, as the back office's shop reconciliation
// reads it: the transaction ids are what it compares with the switch and with settlement. No key,
// PIN, phone number, secret or full payer address is in it.
type OpsPayment struct {
	ID          string       `json:"id"`
	MerchantID  string       `json:"merchantId"`
	Merchant    string       `json:"merchant"`
	OrderRef    string       `json:"orderRef"`
	AmountPaise int64        `json:"amountPaise"`
	Status      string       `json:"status"`
	CreatedAt   time.Time    `json:"createdAt"`
	Payments    []OpsAttempt `json:"payments"`
	Refunds     []OpsRefund  `json:"refunds,omitempty"`
}

// OpsAttempt is one payment toward an order and the last state this PSP knows.
type OpsAttempt struct {
	TxnID string `json:"txnId"`
	State string `json:"state"`
}

// OpsRefund is one refund and its payment.
type OpsRefund struct {
	RefundID    string `json:"refundId"`
	TxnID       string `json:"txnId"`
	AmountPaise int64  `json:"amountPaise"`
	Status      string `json:"status"`
}

// OpsPayments lists orders created at or after since (all when zero), oldest first, up to limit.
func (a *App) OpsPayments(since time.Time, limit int) []OpsPayment {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	var mine []*Order
	for _, o := range a.orders {
		if !o.CreatedAt.Before(since) {
			mine = append(mine, o)
		}
	}
	sort.Slice(mine, func(i, j int) bool {
		if !mine[i].CreatedAt.Equal(mine[j].CreatedAt) {
			return mine[i].CreatedAt.Before(mine[j].CreatedAt)
		}
		return mine[i].ID < mine[j].ID
	})
	if len(mine) > limit {
		mine = mine[:limit]
	}
	out := make([]OpsPayment, 0, len(mine))
	for _, o := range mine {
		p := OpsPayment{ID: o.ID, MerchantID: o.MerchantID, Merchant: o.Merchant, OrderRef: o.OrderID, AmountPaise: o.Amount, Status: o.Status, CreatedAt: o.CreatedAt}
		for _, at := range o.Attempts {
			p.Payments = append(p.Payments, OpsAttempt{TxnID: at.TxnID, State: at.State})
		}
		for i := range o.Refunds {
			r := &o.Refunds[i]
			p.Refunds = append(p.Refunds, OpsRefund{RefundID: r.ID, TxnID: r.TxnID, AmountPaise: r.Amount, Status: r.status()})
		}
		out = append(out, p)
	}
	return out
}
