package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Shop rules (ADR-070): "when this happens to an order, then do that", set by a shop
// without code. A rule runs after an order event, never in the payment's authorisation
// (ADR-007): it can tag an order, hold it (onward payments to sellers wait for a
// person), tell the shop's server (a rule.matched webhook) or propose a refund that a
// person approves with the PIN. No rule declines a payment or moves money by itself.
// A backtest replays a rule over the shop's past orders and changes nothing.

const (
	docRule       = "rule"
	maxShopRules  = 20
	maxBacktested = 20 // orders listed in a backtest report
)

// RuleWhen is what a rule waits for. Event is required; every other field narrows it.
type RuleWhen struct {
	Event      string        `json:"event"`                // order.paid, order.failed, order.expired, order.reversed
	AmountOver string        `json:"amountOver,omitempty"` // in the order's own currency
	PayerLike  string        `json:"payerLike,omitempty"`  // a pattern like "*@newbank"
	MetaKey    string        `json:"metaKey,omitempty"`
	MetaValue  string        `json:"metaValue,omitempty"`
	Repeat     *RuleVelocity `json:"repeat,omitempty"` // the same payer's Nth paid order within a window
}

// RuleVelocity matches when the payer has paid this shop at least Count times within
// Window, counting this order.
type RuleVelocity struct {
	Count  int    `json:"count"`
	Window string `json:"window"` // like "24h" or "30m"
}

// RuleThen is what a rule does. At least one.
type RuleThen struct {
	Tag           string `json:"tag,omitempty"`
	Hold          bool   `json:"hold,omitempty"`
	Notify        bool   `json:"notify,omitempty"`
	ProposeRefund bool   `json:"proposeRefund,omitempty"` // order.paid only; a person approves it
}

// ShopRule is one rule.
type ShopRule struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"-"`
	Name       string    `json:"name"`
	When       RuleWhen  `json:"when"`
	Then       RuleThen  `json:"then"`
	Enabled    bool      `json:"enabled"`
	Deleted    bool      `json:"deleted,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	Matched    int       `json:"matched"` // since the PSP started
	Seq        int       `json:"seq"`     // creation order: rules run, and are listed, in this order
}

type storedRule struct {
	ShopRule
	Merchant string `json:"merchantId"`
}

type ruleStore struct {
	mu sync.Mutex // taken after gmu, never before it
	by map[string]*ShopRule
}

func (s *ruleStore) forShop(mid string) []*ShopRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*ShopRule
	for _, r := range s.by {
		if r.MerchantID == mid && !r.Deleted {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

var (
	ruleEvents = map[string]string{"order.paid": "PAID", "order.failed": "FAILED", "order.expired": "EXPIRED", "order.reversed": "REVERSED"}
	tagRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	amountRE   = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,3})?$`)
)

// ValidateRule checks a rule a shop sends.
func ValidateRule(r ShopRule) error {
	w, t := r.When, r.Then
	bad := func(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }
	switch {
	case !plainLine(r.Name, 60) || strings.TrimSpace(r.Name) == "":
		return bad("name is 1 to 60 characters on one line")
	case ruleEvents[w.Event] == "":
		return bad("when.event is order.paid, order.failed, order.expired or order.reversed")
	case w.AmountOver != "" && !amountRE.MatchString(w.AmountOver):
		return bad("when.amountOver is an amount like 5000 or 5000.50")
	case len(w.PayerLike) > 64:
		return bad("when.payerLike is at most 64 characters")
	case (w.MetaKey == "") != (w.MetaValue == "") || len(w.MetaKey) > 40 || len(w.MetaValue) > 200:
		return bad("when.metaKey and when.metaValue go together (40 and 200 characters at most)")
	case t.Tag != "" && !tagRE.MatchString(t.Tag):
		return bad("then.tag is 1 to 32 lowercase letters, digits or -")
	case t.Tag == "" && !t.Hold && !t.Notify && !t.ProposeRefund:
		return bad("then needs at least one of tag, hold, notify, proposeRefund")
	case t.ProposeRefund && w.Event != "order.paid":
		return bad("a refund can only be proposed for a paid order")
	}
	if w.PayerLike != "" {
		if _, err := path.Match(w.PayerLike, "x"); err != nil {
			return bad("when.payerLike is a pattern like *@newbank")
		}
	}
	if v := w.Repeat; v != nil {
		d, err := time.ParseDuration(v.Window)
		if err != nil || d < time.Minute || d > 31*24*time.Hour || v.Count < 2 || v.Count > 1000 {
			return bad("when.repeat is a count of 2 to 1000 within a window of 1m to 744h")
		}
	}
	return nil
}

// payerOf is who paid an order: the payer of its last attempt.
func payerOf(o *Order) string {
	if n := len(o.Attempts); n > 0 {
		return o.Attempts[n-1].Payer
	}
	return ""
}

// ruleMatches says whether r matches order o for event. history is the shop's orders,
// for the repeat condition. Caller holds gmu.
func ruleMatches(r *ShopRule, o *Order, event string, history []*Order) bool {
	w := r.When
	if w.Event != event {
		return false
	}
	if w.AmountOver != "" {
		over, err := ParseMoney(currencyOf(o.Currency), w.AmountOver)
		if err != nil || o.Amount <= over {
			return false
		}
	}
	payer := payerOf(o)
	if w.PayerLike != "" {
		if ok, _ := path.Match(strings.ToLower(w.PayerLike), strings.ToLower(payer)); !ok {
			return false
		}
	}
	if w.MetaKey != "" && o.Metadata[w.MetaKey] != w.MetaValue {
		return false
	}
	if v := w.Repeat; v != nil {
		d, _ := time.ParseDuration(v.Window)
		at := o.paidAt()
		n := 0
		for _, h := range history {
			if h.everPaid && payerOf(h) == payer && payer != "" {
				t := h.paidAt()
				if !t.After(at) && at.Sub(t) <= d {
					n++
				}
			}
		}
		if n < v.Count {
			return false
		}
	}
	return true
}

// paidAt is when an order's winning attempt was made, or when it was created.
func (o *Order) paidAt() time.Time {
	for i := len(o.Attempts) - 1; i >= 0; i-- {
		if o.Attempts[i].State == "SUCCESS" {
			return o.Attempts[i].At
		}
	}
	return o.CreatedAt
}

// applyRulesLocked runs a shop's rules for an event that just happened to o. Caller holds gmu.
func (a *App) applyRulesLocked(o *Order, event string) {
	rules := a.rules.forShop(o.MerchantID)
	if len(rules) == 0 {
		return
	}
	var history []*Order
	for _, h := range a.orders {
		if h.MerchantID == o.MerchantID && h.Test == o.Test {
			history = append(history, h)
		}
	}
	var notify []string
	for _, r := range rules {
		if !r.Enabled || !ruleMatches(r, o, event, history) {
			continue
		}
		a.rules.mu.Lock()
		r.Matched++
		a.rules.mu.Unlock()
		if t := r.Then.Tag; t != "" && !contains(o.Tags, t) {
			o.Tags = append(o.Tags, t)
		}
		if r.Then.Hold && !o.Hold {
			o.Hold, o.HoldBy = true, "rule:"+r.ID
		}
		if r.Then.Notify {
			notify = append(notify, r.ID)
		}
		if r.Then.ProposeRefund && currencyOf(o.Currency) == "INR" {
			a.proposeRefundLocked(o, r)
		}
	}
	if len(notify) > 0 {
		a.queueHookExtra(o, "rule.matched", "", map[string]any{"rules": notify, "tags": o.Tags, "hold": o.Hold})
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// proposeRefundLocked puts a full refund in the two-person queue (ADR-047). The rule is the
// one asking, so any person may approve it, with the shop's PIN. Caller holds gmu.
func (a *App) proposeRefundLocked(o *Order, r *ShopRule) {
	id := "rule_" + strings.TrimPrefix(r.ID, "rule_") + ":" + strings.TrimPrefix(o.ID, "order_")
	if _, ok := a.refundReqs[id]; ok {
		return
	}
	req := &RefundRequest{ID: id, MerchantID: o.MerchantID, OrderID: o.ID, Amount: o.Amount - o.refunded(), Reason: "Proposed by rule: " + r.Name, RequestedBy: "rule:" + r.ID, At: a.now(), Status: "PENDING"}
	if req.Amount <= 0 {
		return
	}
	if err := a.putDoc(docRefReq, req.ID, req); err != nil {
		return // a proposal that cannot be kept is not made; the rule matches again on no later event, so say so in the log
	}
	a.refundReqs[req.ID] = req
}

// BacktestRule replays a rule over the shop's past orders in one mode and reports what it
// would have done. Nothing is changed.
func (a *App) BacktestRule(m Merchant, r ShopRule) (map[string]any, error) {
	if err := ValidateRule(r); err != nil {
		return nil, err
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	var history []*Order
	for _, o := range a.orders {
		if o.MerchantID == m.ID && o.Test == (m.Mode == "test") {
			history = append(history, o)
		}
	}
	sort.Slice(history, func(i, j int) bool { return history[i].CreatedAt.Before(history[j].CreatedAt) })
	want := ruleEvents[r.When.Event]
	considered, matched := 0, 0
	acts := map[string]int{}
	var list []map[string]any
	for _, o := range history {
		happened := o.Status == want || (want == "PAID" && o.everPaid)
		if !happened {
			continue
		}
		considered++
		if !ruleMatches(&r, o, r.When.Event, history) {
			continue
		}
		matched++
		if r.Then.Tag != "" {
			acts["tag"]++
		}
		if r.Then.Hold {
			acts["hold"]++
		}
		if r.Then.Notify {
			acts["notify"]++
		}
		if r.Then.ProposeRefund && currencyOf(o.Currency) == "INR" {
			acts["proposeRefund"]++
		}
		if len(list) < maxBacktested {
			list = append(list, map[string]any{"id": o.ID, "orderId": o.OrderID, "amount": FormatMoney(o.Currency, o.Amount), "currency": currencyOf(o.Currency), "createdAt": o.CreatedAt})
		}
	}
	return map[string]any{"considered": considered, "matched": matched, "actions": acts, "orders": list}, nil
}

// SaveRule creates or replaces one of the shop's rules.
func (a *App) SaveRule(m Merchant, r ShopRule) (ShopRule, error) {
	r.Name = strings.TrimSpace(r.Name)
	r.When.PayerLike = strings.TrimSpace(r.When.PayerLike)
	if err := ValidateRule(r); err != nil {
		return ShopRule{}, err
	}
	a.rules.mu.Lock()
	defer a.rules.mu.Unlock()
	if a.rules.by == nil {
		a.rules.by = map[string]*ShopRule{}
	}
	if r.ID != "" {
		cur, ok := a.rules.by[r.ID]
		if !ok || cur.MerchantID != m.ID || cur.Deleted {
			return ShopRule{}, ErrNotFound
		}
		r.CreatedAt, r.Matched, r.Seq = cur.CreatedAt, cur.Matched, cur.Seq
	} else {
		n, top := 0, 0
		for _, x := range a.rules.by {
			if x.MerchantID == m.ID && !x.Deleted {
				n++
			}
			if x.MerchantID == m.ID && x.Seq > top {
				top = x.Seq
			}
		}
		r.Seq = top + 1
		if n >= maxShopRules {
			return ShopRule{}, fmt.Errorf("%w: a shop has at most %d rules", ErrInvalid, maxShopRules)
		}
		r.ID, r.CreatedAt = randID("rule_"), a.now()
	}
	r.MerchantID = m.ID
	if err := a.putDoc(docRule, r.ID, storedRule{r, m.ID}); err != nil {
		return ShopRule{}, err
	}
	cp := r
	a.rules.by[r.ID] = &cp
	return r, nil
}

// DeleteRule removes a rule; the store keeps a tombstone.
func (a *App) DeleteRule(m Merchant, id string) error {
	a.rules.mu.Lock()
	defer a.rules.mu.Unlock()
	cur, ok := a.rules.by[id]
	if !ok || cur.MerchantID != m.ID || cur.Deleted {
		return ErrNotFound
	}
	gone := *cur
	gone.Deleted = true
	if err := a.putDoc(docRule, id, storedRule{gone, m.ID}); err != nil {
		return err
	}
	cur.Deleted = true
	return nil
}

// ReleaseHold lets an order held by a rule go on (onward payments to sellers).
func (a *App) ReleaseHold(m Merchant, id string) (Order, error) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	o, ok := a.orders[id]
	if !ok || !owns(m, o) {
		return Order{}, ErrNotFound
	}
	o.Hold, o.HoldBy = false, ""
	o.dirty = true
	a.saveLater(o)
	return *o, nil
}

func (a *App) loadRuleDocs(ctx context.Context, d DocStore) error {
	docs, err := d.LoadDocs(ctx, docRule)
	if err != nil {
		return err
	}
	a.rules.mu.Lock()
	defer a.rules.mu.Unlock()
	if a.rules.by == nil {
		a.rules.by = map[string]*ShopRule{}
	}
	for _, raw := range docs {
		var s storedRule
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("a stored rule cannot be read: %w", err)
		}
		r := s.ShopRule
		r.MerchantID = s.Merchant
		a.rules.by[r.ID] = &r
	}
	return nil
}

func (a *App) ruleRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/rules", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		out := []ShopRule{}
		for _, x := range a.rules.forShop(m.ID) {
			a.rules.mu.Lock()
			out = append(out, *x)
			a.rules.mu.Unlock()
		}
		writeJSON(w, 200, map[string]any{"rules": out})
	})
	save := func(w http.ResponseWriter, r *http.Request, id string) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in ShopRule
		if !readBody(w, r, &in) {
			return
		}
		in.ID = id
		got, err := a.SaveRule(m, in)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, got)
	}
	mux.HandleFunc("POST /gw/v1/rules", func(w http.ResponseWriter, r *http.Request) { save(w, r, "") })
	mux.HandleFunc("POST /gw/v1/rules/{id}", func(w http.ResponseWriter, r *http.Request) { save(w, r, r.PathValue("id")) })
	mux.HandleFunc("POST /gw/v1/rules/{id}/delete", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		if err := a.DeleteRule(m, r.PathValue("id")); err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"deleted": true})
	})
	mux.HandleFunc("POST /gw/v1/rules/backtest", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in ShopRule
		if !readBody(w, r, &in) {
			return
		}
		rep, err := a.BacktestRule(m, in)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, rep)
	})
	mux.HandleFunc("POST /gw/v1/orders/{id}/release", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		o, err := a.ReleaseHold(m, r.PathValue("id"))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, a.merchantView(o))
	})
}
