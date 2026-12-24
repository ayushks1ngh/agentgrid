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

	"github.com/ayushks1ngh/npci/core/txnid"
)

// A refund is a payment from the shop's VPA back to the payer, through the switch like any
// other: the switch has no refund call, and moving money back needs the shop's own
// authorisation, its UPI PIN. The PIN is typed with the request, used for that one payment
// and wiped from memory afterwards; it is never saved, logged or put on a webhook. A shop's
// server should not hold it: refunds are meant to be started from the shop's console, and
// the API accepts them only so that console can use it.

// Refund states.
const (
	RefundPending   = "PENDING"
	RefundProcessed = "PROCESSED"
	RefundFailed    = "FAILED"
)

// Refund is one refund of an order. Attempt carries the payment's transaction id and its
// last known state, saved before the payment is sent, exactly as for a customer's payment.
type Refund struct {
	Attempt
	ID     string `json:"id"` // the shop's refund id; the same id repeated is the same refund
	Amount int64  `json:"amount"`
	Reason string `json:"reason,omitempty"`
	Payer  string `json:"payer"`
	Hooked string `json:"hooked,omitempty"` // the state already announced to the shop
}

// RefundView is a refund as the shop sees it.
type RefundView struct {
	ID          string    `json:"refundId"`
	Amount      string    `json:"amount"`
	AmountPaise int64     `json:"amountPaise"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
	PaymentID   string    `json:"paymentId"`
	CreatedAt   time.Time `json:"createdAt"`
}

func (r *Refund) status() string {
	switch {
	case r.State == "SUCCESS":
		return RefundProcessed
	case r.State == stateAbandoned || isFinal(r.State):
		return RefundFailed
	}
	return RefundPending
}

func (r *Refund) view() RefundView {
	return RefundView{ID: r.ID, Amount: rupees(r.Amount), AmountPaise: r.Amount, Status: r.status(), Reason: r.Reason, PaymentID: r.TxnID, CreatedAt: r.At}
}

// allAttempts is every payment this order has made, customer's and refunds', as pointers into
// the order. Caller holds gmu.
func (o *Order) allAttempts() []*Attempt {
	out := make([]*Attempt, 0, len(o.Attempts)+len(o.Refunds))
	for i := range o.Attempts {
		out = append(out, &o.Attempts[i])
	}
	for i := range o.Refunds {
		out = append(out, &o.Refunds[i].Attempt)
	}
	return out
}

func (o *Order) refundPending() bool {
	for i := range o.Refunds {
		if o.Refunds[i].status() == RefundPending {
			return true
		}
	}
	return false
}

// refunded is what refunds that are pending or processed take from the payment; a failed
// one gives its share back. Counting pending ones is what stops two refunds in flight
// from together returning more than was paid.
func (o *Order) refunded() int64 {
	var n int64
	for i := range o.Refunds {
		if o.Refunds[i].status() != RefundFailed {
			n += o.Refunds[i].Amount
		}
	}
	return n
}

// syncRefunds announces refunds whose outcome is now known. Caller holds gmu.
func (a *App) syncRefunds(o *Order) (changed bool) {
	for i := range o.Refunds {
		r := &o.Refunds[i]
		st := r.status()
		if st == RefundPending || r.Hooked == st {
			continue
		}
		r.Hooked, changed = st, true
		a.queueRefundHook(o, r)
	}
	return changed
}

func (a *App) queueRefundHook(o *Order, r *Refund) {
	m, ok := a.merchant(o.MerchantID)
	if !ok || (m.WebhookURL == "" && !o.Test) {
		return
	}
	event := "refund.processed"
	if r.status() == RefundFailed {
		event = "refund.failed"
	}
	now := a.now()
	id := o.ID + ":" + event + ":" + r.ID
	body, _ := json.Marshal(map[string]any{
		"event": event, "livemode": !o.Test, "id": o.ID, "orderId": o.OrderID, "refundId": r.ID, "amount": FormatMoney(o.Currency, r.Amount), "amountPaise": r.Amount, "currency": currencyOf(o.Currency),
		"status": r.status(), "paymentId": r.TxnID, "deliveryId": id, "timestamp": now.UTC().Format(time.RFC3339),
	})
	a.streamHook(o, event, id, body)
	if m.WebhookURL == "" {
		return
	}
	o.hooks = append(o.hooks, &delivery{id: id, event: event, body: body, made: now, created: now, next: now})
}

// RefundInput is a shop's request to return money.
type RefundInput struct {
	RefundID string `json:"refundId"`
	Amount   string `json:"amount"` // rupees; empty means everything not yet refunded
	Reason   string `json:"reason"`
	PIN      string `json:"pin"`
}

var (
	// ErrRefundMismatch: the refund id exists with another amount.
	ErrRefundMismatch = errors.New("REFUND_AMOUNT_MISMATCH: this refundId already exists with a different amount")
	// ErrRefundTooMuch: the refund would return more than was paid.
	ErrRefundTooMuch = errors.New("REFUND_EXCEEDS_PAYMENT: this would refund more than was paid")
)

// Refund returns money for a paid order. The same refundId again returns the same refund. The
// refund's transaction id is saved before the payment is sent, as for a customer's payment, so
// a crash leaves something the switch can be asked about, not money gone with no record.
func (a *App) Refund(ctx context.Context, m Merchant, orderID string, in RefundInput) (RefundView, error) {
	if !refRE.MatchString(in.RefundID) {
		return RefundView{}, fmt.Errorf("%w: refundId must be 1 to 64 letters, digits or . _ : -", ErrInvalid)
	}
	if len(in.Reason) > 100 {
		return RefundView{}, fmt.Errorf("%w: reason is too long", ErrInvalid)
	}
	if c := a.orderCurrency(orderID); c != "" && c != "INR" {
		return RefundView{}, fmt.Errorf("%w: refunds go back over UPI, and this order was paid on another rail; return it from that rail", ErrInvalid)
	}
	if in.PIN == "" || len(in.PIN) > 12 {
		return RefundView{}, fmt.Errorf("%w: the shop's UPI PIN is needed to return money", ErrInvalid)
	}
	var amt int64
	if strings.TrimSpace(in.Amount) != "" {
		var err error
		if amt, err = ParseAmount(in.Amount); err != nil {
			return RefundView{}, err
		}
	}

	a.gmu.Lock()
	o, ok := a.orders[orderID]
	if !ok || !owns(m, o) {
		a.gmu.Unlock()
		return RefundView{}, ErrNotFound
	}
	for i := range o.Refunds {
		if r := &o.Refunds[i]; r.ID == in.RefundID {
			defer a.gmu.Unlock()
			if amt != 0 && amt != r.Amount {
				return RefundView{}, ErrRefundMismatch
			}
			return r.view(), nil
		}
	}
	a.gmu.Unlock()

	a.syncOrder(o) // the order's own status first: only a paid order can be refunded
	a.gmu.Lock()
	var payer string
	for _, at := range o.Attempts {
		if at.State == "SUCCESS" {
			payer = at.Payer
		}
	}
	if o.Status != "PAID" || payer == "" {
		a.gmu.Unlock()
		return RefundView{}, fmt.Errorf("%w: only a paid order can be refunded", ErrConflict)
	}
	room := o.Amount - o.refunded()
	if amt == 0 {
		amt = room
	}
	if amt <= 0 || amt > room {
		a.gmu.Unlock()
		return RefundView{}, ErrRefundTooMuch
	}
	id, err := a.newTxnID(m.VPA)
	if err != nil {
		a.gmu.Unlock()
		return RefundView{}, err
	}
	o.Refunds = append(o.Refunds, Refund{Attempt: Attempt{TxnID: id.String(), State: "SENDING", At: a.now(), Logged: a.state() != nil && !o.Test}, ID: in.RefundID, Amount: amt, Reason: in.Reason, Payer: payer})
	if err := a.save(o); err != nil {
		o.Refunds = o.Refunds[:len(o.Refunds)-1]
		a.gmu.Unlock()
		return RefundView{}, fmt.Errorf("could not save the refund: %w", err)
	}
	test := o.Test
	a.gmu.Unlock()

	if test {
		ctx = inSandbox(ctx) // a test order's refund goes to the simulated switch too
	}
	_, perr := a.payOnce(ctx, Input{From: m.VPA, To: payer, Amount: rupees(amt), PIN: in.PIN, Note: "Refund " + o.OrderID}, id)

	a.gmu.Lock()
	defer a.gmu.Unlock()
	var r *Refund
	for i := range o.Refunds {
		if o.Refunds[i].ID == in.RefundID {
			r = &o.Refunds[i]
		}
	}
	if perr != nil { // refused before anything was sent
		r.State = stateAbandoned
	}
	a.mu.Lock()
	if p, ok := a.payments[r.TxnID]; ok {
		r.State = p.State
	}
	a.mu.Unlock()
	a.syncRefunds(o)
	a.saveLater(o)
	if perr != nil {
		return RefundView{}, perr
	}
	return r.view(), nil
}

// payOnce is payWith for a PIN that is used for this one payment and wiped afterwards. A payment
// in doubt is settled by asking the switch, never by sending the PIN again, so nothing needs it.
func (a *App) payOnce(ctx context.Context, in Input, id txnid.ID) (Payment, error) {
	p, err := a.payWith(ctx, in, id)
	a.wipePIN(id.String())
	return p, err
}

func (a *App) wipePIN(txn string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p, ok := a.payments[txn]; ok {
		for i := range p.pin {
			p.pin[i] = 0
		}
		p.pin = nil
	}
}

// ListOrders is a shop's orders, newest first, optionally only those in one status.
func (a *App) ListOrders(m Merchant, status string, limit int) []map[string]any {
	a.gmu.Lock()
	var mine []*Order
	for _, o := range a.orders {
		if owns(m, o) && (status == "" || o.Status == status) {
			mine = append(mine, o)
		}
	}
	sort.Slice(mine, func(i, j int) bool {
		if !mine[i].CreatedAt.Equal(mine[j].CreatedAt) {
			return mine[i].CreatedAt.After(mine[j].CreatedAt)
		}
		return mine[i].ID > mine[j].ID
	})
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	if len(mine) > limit {
		mine = mine[:limit]
	}
	a.gmu.Unlock()
	out := make([]map[string]any, 0, len(mine))
	for _, o := range mine {
		if v, ok := a.GetOrder(o.ID); ok { // brings each status up to date
			out = append(out, a.merchantView(v))
		}
	}
	return out
}

// Ping sends a signed test webhook to the shop's address and says what happened, so a shop
// can check its endpoint and its signature code without making a payment. Nothing is queued
// or retried.
func (a *App) Ping(ctx context.Context, m Merchant) (delivered bool, detail string, err error) {
	if m.WebhookURL == "" {
		return false, "", fmt.Errorf("%w: this shop has no webhook address", ErrInvalid)
	}
	now := a.now()
	id := fmt.Sprintf("ping:%s:%d", m.ID, now.UnixNano())
	body, _ := json.Marshal(map[string]any{"event": "ping", "deliveryId": id, "timestamp": now.UTC().Format(time.RFC3339)})
	ok, detail := a.post(ctx, m, delivery{id: id, event: "ping", body: body})
	if ok {
		detail = "HTTP 2xx"
	}
	return ok, detail, nil
}

func (a *App) refundRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("POST /gw/v1/orders/{id}/refunds", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in RefundInput
		if !readBody(w, r, &in) {
			return
		}
		// Above the shop's limit, a person's refund waits for a second person (ADR-047).
		if who, isPerson := a.person(r); isPerson {
			amt, second, err := a.needsSecond(m, r.PathValue("id"), in)
			if err != nil {
				gwErr(w, err)
				return
			}
			if second {
				req, err := a.RequestRefund(m, r.PathValue("id"), in, amt, who.Email)
				if err != nil {
					gwErr(w, err)
					return
				}
				writeJSON(w, 202, map[string]any{"request": req, "note": "Above the shop's limit: another person with a refund role has to approve it."})
				return
			}
		}
		v, err := a.Refund(r.Context(), m, r.PathValue("id"), in)
		switch {
		case errors.Is(err, ErrRefundMismatch):
			writeJSON(w, 409, map[string]string{"error": err.Error(), "code": "REFUND_AMOUNT_MISMATCH"})
		case errors.Is(err, ErrRefundTooMuch):
			writeJSON(w, 400, map[string]string{"error": err.Error(), "code": "REFUND_EXCEEDS_PAYMENT"})
		case err != nil:
			gwErr(w, err)
		default:
			writeJSON(w, 200, v)
		}
	})
	mux.HandleFunc("GET /gw/v1/orders", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		st := strings.ToUpper(r.URL.Query().Get("status"))
		switch st {
		case "", "CREATED", "PROCESSING", "PAID", "FAILED", "EXPIRED", "REVERSED", "CANCELLED":
		default:
			writeJSON(w, 400, map[string]string{"error": "status must be CREATED, PROCESSING, PAID, FAILED, EXPIRED, REVERSED or CANCELLED"})
			return
		}
		limit := 0
		fmt.Sscanf(r.URL.Query().Get("limit"), "%d", &limit)
		writeJSON(w, 200, map[string]any{"orders": a.ListOrders(m, st, limit)})
	})
	mux.HandleFunc("POST /gw/v1/webhooks/test", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		ok, detail, err := a.Ping(r.Context(), m)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"delivered": ok, "detail": detail})
	})
}
