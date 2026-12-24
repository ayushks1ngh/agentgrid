package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/core/upiqr"
)

// Marketplace splits (ADR-053). The network holds no balance, so a split is not
// money kept back: the customer pays the marketplace, and the marketplace pays
// each seller their part onward from its own account, approved with its UPI
// PIN, once the order is paid. Each split has its own id, so paying out twice is
// one payment; a payout the bank has not answered is waited on, never repeated.

const docSeller = "seller"

// Seller is a sub-merchant a marketplace pays onward.
type Seller struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"-"`
	Name       string    `json:"name"`
	VPA        string    `json:"vpa"`
	GSTIN      string    `json:"gstin,omitempty"`
	Active     bool      `json:"active"`
	CreatedAt  time.Time `json:"createdAt"`
}

type storedSeller struct {
	Seller
	Shop string `json:"shop"`
}

// Split is a seller's part of an order.
type Split struct {
	ID       string    `json:"id"` // order id + "/" + index: stable, so a payout is never made twice
	SellerID string    `json:"sellerId"`
	VPA      string    `json:"vpa"`
	Amount   int64     `json:"amountPaise"`
	TxnID    string    `json:"txnId,omitempty"`
	State    string    `json:"state"` // DUE (once paid), WAITING (order not paid), PAYING, PAID, FAILED
	At       time.Time `json:"at,omitempty"`
}

type splitIn struct {
	Seller string `json:"seller"`
	Amount string `json:"amount"`
}

// SaveSeller adds a seller.
func (a *App) SaveSeller(m Merchant, name, vpa, gstin string) (Seller, error) {
	name, vpa, gstin = strings.TrimSpace(name), strings.TrimSpace(vpa), strings.ToUpper(strings.TrimSpace(gstin))
	switch {
	case name == "" || len(name) > 100:
		return Seller{}, fmt.Errorf("%w: a seller has a name of up to 100 characters", ErrInvalid)
	case !upiqr.ValidVPA(vpa):
		return Seller{}, fmt.Errorf("%w: the seller's UPI address must look like name@bank", ErrInvalid)
	case strings.EqualFold(vpa, m.VPA):
		return Seller{}, fmt.Errorf("%w: a seller cannot be the shop itself", ErrInvalid)
	case gstin != "" && !gstinRE.MatchString(gstin):
		return Seller{}, fmt.Errorf("%w: gstin is not a GSTIN", ErrInvalid)
	}
	s := Seller{ID: randID("sel_"), MerchantID: m.ID, Name: name, VPA: vpa, GSTIN: gstin, Active: true, CreatedAt: a.now()}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if err := a.putDoc(docSeller, s.ID, storedSeller{s, m.ID}); err != nil {
		return Seller{}, err
	}
	a.sellers[s.ID] = &s
	return s, nil
}

// splitsFor checks an order's splits: sellers of this shop, each at least a rupee, together no more than the order.
func (a *App) splitsFor(m Merchant, orderID string, total int64, in []splitIn) ([]Split, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > 20 {
		return nil, fmt.Errorf("%w: an order has at most 20 splits", ErrInvalid)
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	var sum int64
	out := make([]Split, 0, len(in))
	for i, s := range in {
		sel, ok := a.sellers[s.Seller]
		if !ok || sel.MerchantID != m.ID || !sel.Active {
			return nil, fmt.Errorf("%w: split %d: no such seller", ErrInvalid, i+1)
		}
		amt, err := ParseAmount(s.Amount)
		if err != nil || amt < 100 {
			return nil, fmt.Errorf("%w: split %d: an amount of at least 1.00", ErrInvalid, i+1)
		}
		sum += amt
		out = append(out, Split{SellerID: sel.ID, VPA: sel.VPA, Amount: amt, State: "WAITING"})
	}
	if sum > total {
		return nil, fmt.Errorf("%w: the splits add up to more than the order", ErrInvalid)
	}
	return out, nil
}

// DueSplits lists the splits of paid orders that are not paid out yet (or failed), oldest first.
func (a *App) DueSplits(m Merchant) []map[string]any {
	a.gmu.Lock()
	var mine []*Order
	for _, o := range a.orders {
		if owns(m, o) && len(o.Splits) > 0 {
			mine = append(mine, o)
		}
	}
	a.gmu.Unlock()
	out := []map[string]any{}
	for _, o := range mine {
		a.syncOrder(o)
		a.refreshSplits(context.Background(), o)
		a.gmu.Lock()
		for _, s := range o.Splits {
			state := s.State
			if state == "WAITING" && o.Status == "PAID" {
				state = "DUE"
				if o.Hold {
					state = "HELD"
				}
			}
			out = append(out, map[string]any{"id": s.ID, "orderId": o.OrderID, "gatewayId": o.ID, "sellerId": s.SellerID, "vpa": s.VPA,
				"amountPaise": s.Amount, "state": state, "orderStatus": o.Status, "txnId": s.TxnID, "paidAt": o.CreatedAt})
		}
		a.gmu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
	return out
}

// refreshSplits asks about payouts the bank has not answered.
func (a *App) refreshSplits(ctx context.Context, o *Order) {
	a.gmu.Lock()
	var pending []string
	for _, s := range o.Splits {
		if s.State == "PAYING" && s.TxnID != "" {
			pending = append(pending, s.TxnID)
		}
	}
	a.gmu.Unlock()
	for _, txn := range pending {
		p, err := a.Refresh(ctx, txn)
		if err != nil {
			continue
		}
		a.gmu.Lock()
		for i := range o.Splits {
			if o.Splits[i].TxnID == txn {
				o.Splits[i].State = splitState(p.State)
			}
		}
		a.saveLater(o)
		a.gmu.Unlock()
	}
}

func splitState(payment string) string {
	switch {
	case payment == "SUCCESS":
		return "PAID"
	case isFinal(payment):
		return "FAILED"
	}
	return "PAYING" // no answer is not a failure
}

// PayOutSplits pays every due split (or the ones named) from the shop's account, with its PIN.
// A split already paying or paid is skipped, so a repeat never pays twice.
func (a *App) PayOutSplits(ctx context.Context, m Merchant, ids []string, pin string) ([]map[string]any, error) {
	if pin == "" || len(pin) > 12 {
		return nil, fmt.Errorf("%w: the shop's UPI PIN is needed to pay sellers", ErrInvalid)
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	type job struct {
		o   *Order
		idx int
	}
	var jobs []job
	a.gmu.Lock()
	for _, o := range a.orders {
		if !owns(m, o) || o.Status != "PAID" || o.Hold { // a rule's hold waits for a person (ADR-070)
			continue
		}
		for i, s := range o.Splits {
			if (s.State == "WAITING" || s.State == "FAILED") && (len(want) == 0 || want[s.ID]) {
				jobs = append(jobs, job{o, i})
			}
		}
	}
	a.gmu.Unlock()
	results := []map[string]any{}
	for _, j := range jobs {
		a.gmu.Lock()
		s := &j.o.Splits[j.idx]
		if s.State != "WAITING" && s.State != "FAILED" { // someone else started it meanwhile
			a.gmu.Unlock()
			continue
		}
		id, err := a.newTxnID(m.VPA)
		if err != nil {
			a.gmu.Unlock()
			return results, err
		}
		s.TxnID, s.State, s.At = id.String(), "PAYING", a.now()
		if err := a.save(j.o); err != nil { // the payout is written down before it is sent
			s.State = "FAILED"
			a.gmu.Unlock()
			return results, err
		}
		test, vpa, amt, sid, ref := j.o.Test, s.VPA, s.Amount, s.ID, j.o.OrderID
		a.gmu.Unlock()
		pctx := ctx
		if test {
			pctx = inSandbox(ctx)
		}
		p, _ := a.payOnce(pctx, Input{From: m.VPA, To: vpa, Amount: rupees(amt), PIN: pin, Note: "Split " + ref}, id)
		a.gmu.Lock()
		s.State = splitState(p.State)
		a.saveLater(j.o)
		a.gmu.Unlock()
		results = append(results, map[string]any{"id": sid, "state": s.State, "txnId": p.TxnID})
	}
	return results, nil
}

func (a *App) loadSellerDocsLocked(ctx context.Context, d DocStore) error {
	if err := a.loadOfferDocsLocked(ctx, d); err != nil {
		return err
	}
	docs, err := d.LoadDocs(ctx, docSeller)
	if err != nil {
		return err
	}
	for _, raw := range docs {
		var s storedSeller
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("a stored seller cannot be read: %w", err)
		}
		sel := s.Seller
		sel.MerchantID = s.Shop
		a.sellers[sel.ID] = &sel
	}
	return nil
}

func (a *App) splitRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/sellers", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			a.gmu.Lock()
			out := []Seller{}
			for _, s := range a.sellers {
				if s.MerchantID == m.ID {
					out = append(out, *s)
				}
			}
			a.gmu.Unlock()
			sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
			writeJSON(w, 200, map[string]any{"sellers": out})
		}
	})
	mux.HandleFunc("POST /gw/v1/sellers", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct{ Name, VPA, GSTIN string }
		if !readBody(w, r, &in) {
			return
		}
		s, err := a.SaveSeller(m, in.Name, in.VPA, in.GSTIN)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, s)
	})
	mux.HandleFunc("GET /gw/v1/splits", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			writeJSON(w, 200, map[string]any{"splits": a.DueSplits(m)})
		}
	})
	mux.HandleFunc("POST /gw/v1/splits/payout", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			IDs []string `json:"ids"`
			PIN string   `json:"pin"`
		}
		if !readBody(w, r, &in) {
			return
		}
		res, err := a.PayOutSplits(r.Context(), m, in.IDs, in.PIN)
		if err != nil && len(res) == 0 {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"payouts": res})
	})
}
