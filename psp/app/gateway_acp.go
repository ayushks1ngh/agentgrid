package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ACP checkout (ADR-099): the merchant side of the Agentic Commerce Protocol's checkout
// (OpenAI and Stripe, "Agentic Checkout Spec"), so an agent platform can buy from a shop's catalogue:
//
//	POST /gw/v1/acp/checkout_sessions                 create, from {items:[{id, quantity}], buyer?}
//	GET  /gw/v1/acp/checkout_sessions/{id}            read
//	POST /gw/v1/acp/checkout_sessions/{id}            update items or buyer
//	POST /gw/v1/acp/checkout_sessions/{id}/complete   pay with payment_data {token, provider}
//	POST /gw/v1/acp/checkout_sessions/{id}/cancel     cancel
//
// The platform calls with a key the shop gave it (a restricted key with orders:write is enough).
// Items are the shop's products; tax is each product's GST. Amounts are integers in paise, the
// currency is "inr". Payment is ACP's delegated-token step done the Agentgrid way: payment_data.token
// is a one-time agent token (apt_…, ADR-088) for exactly the shop and the total, so completing
// spends it and pays from the agent's reserve, which the payer's bank checks. Sessions are kept in
// this process's memory for now, as agent tokens are.

const acpProvider = "agentgrid"

type acpItem struct {
	ID       string `json:"id"`
	Quantity int    `json:"quantity"`
}

type acpLine struct {
	ID         string  `json:"id"`
	Item       acpItem `json:"item"`
	BaseAmount int64   `json:"base_amount"`
	Discount   int64   `json:"discount"`
	Subtotal   int64   `json:"subtotal"`
	Tax        int64   `json:"tax"`
	Total      int64   `json:"total"`
}

type acpTotal struct {
	Type        string `json:"type"`
	DisplayText string `json:"display_text"`
	Amount      int64  `json:"amount"`
}

type acpMessage struct {
	Type        string `json:"type"` // info or error
	Code        string `json:"code,omitempty"`
	ContentType string `json:"content_type"`
	Content     string `json:"content"`
}

// ACPSession is a checkout session as ACP describes it.
type ACPSession struct {
	ID              string            `json:"id"`
	Buyer           map[string]any    `json:"buyer,omitempty"`
	PaymentProvider map[string]any    `json:"payment_provider"`
	Status          string            `json:"status"` // not_ready_for_payment, ready_for_payment, completed, canceled
	Currency        string            `json:"currency"`
	LineItems       []acpLine         `json:"line_items"`
	FulfillmentOpts []map[string]any  `json:"fulfillment_options"`
	Totals          []acpTotal        `json:"totals"`
	Messages        []acpMessage      `json:"messages"`
	Links           []map[string]any  `json:"links"`
	Order           map[string]string `json:"order,omitempty"`
	merchant        string
	created         time.Time
	idem            string // the Idempotency-Key it was made with
}

type acpStore struct {
	mu   sync.Mutex
	m    map[string]*ACPSession
	idem map[string]string // shop + Idempotency-Key -> session id
}

func (s *acpStore) init() {
	if s.m == nil {
		s.m, s.idem = map[string]*ACPSession{}, map[string]string{}
	}
}

// acpError is ACP's error shape.
type acpError struct {
	status  int
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param,omitempty"`
}

func (e acpError) Error() string { return e.Message }

func acpBad(code, msg, param string) error {
	return acpError{status: 400, Type: "invalid_request", Code: code, Message: msg, Param: param}
}

// price fills a session's lines and totals from the shop's products.
func (a *App) acpPrice(m Merchant, s *ACPSession, items []acpItem) error {
	if len(items) == 0 || len(items) > 50 {
		return acpBad("invalid", "send 1 to 50 items", "$.items")
	}
	var lines []acpLine
	var base, tax int64
	for i, it := range items {
		p, ok := a.product(m, it.ID)
		if !ok || !p.Active {
			return acpBad("out_of_stock", fmt.Sprintf("no product %q in this shop's catalogue", it.ID), fmt.Sprintf("$.items[%d].id", i))
		}
		if it.Quantity < 1 || it.Quantity > 1000 {
			return acpBad("invalid", "quantity is 1 to 1000", fmt.Sprintf("$.items[%d].quantity", i))
		}
		b := p.Price * int64(it.Quantity)
		t := (b*int64(p.GSTRate) + 50) / 100
		lines = append(lines, acpLine{ID: fmt.Sprintf("li_%d", i+1), Item: it, BaseAmount: b, Subtotal: b, Tax: t, Total: b + t})
		base, tax = base+b, tax+t
	}
	s.LineItems = lines
	s.Totals = []acpTotal{
		{Type: "items_base_amount", DisplayText: "Items", Amount: base},
		{Type: "subtotal", DisplayText: "Subtotal", Amount: base},
		{Type: "tax", DisplayText: "GST", Amount: tax},
		{Type: "total", DisplayText: "Total", Amount: base + tax},
	}
	s.Status = "ready_for_payment"
	return nil
}

func (s *ACPSession) total() int64 {
	for _, t := range s.Totals {
		if t.Type == "total" {
			return t.Amount
		}
	}
	return 0
}

type acpIn struct {
	Items       []acpItem      `json:"items"`
	Buyer       map[string]any `json:"buyer"`
	Fulfillment map[string]any `json:"fulfillment_address"`
	PaymentData *struct {
		Token    string `json:"token"`
		Provider string `json:"provider"`
	} `json:"payment_data"`
}

// ACPCreate starts a session. The same Idempotency-Key returns the same session.
func (a *App) ACPCreate(m Merchant, in acpIn, idem string) (ACPSession, error) {
	return a.acpKept(a.acpCreate(m, in, idem))
}

// acpKept stores the session a change returned; a change that is not stored is not confirmed.
func (a *App) acpKept(s ACPSession, err error) (ACPSession, error) {
	if err != nil {
		return s, err
	}
	if err := a.keepACP(s.ID); err != nil {
		return ACPSession{}, acpError{status: 503, Type: "processing_error", Code: "not_saved", Message: err.Error()}
	}
	return s, nil
}

func (a *App) acpCreate(m Merchant, in acpIn, idem string) (ACPSession, error) {
	st := &a.acp
	st.mu.Lock()
	defer st.mu.Unlock()
	st.init()
	if idem != "" {
		if s := st.m[st.idem[m.ID+"\x00"+idem]]; s != nil {
			return *s, nil
		}
	}
	s := &ACPSession{ID: randomID("cs_"), Buyer: in.Buyer, Currency: "inr", merchant: m.ID, created: a.now(), idem: idem,
		PaymentProvider: map[string]any{"provider": acpProvider, "supported_payment_methods": []string{"upi"}},
		FulfillmentOpts: []map[string]any{}, Messages: []acpMessage{}, Links: []map[string]any{}}
	if err := a.acpPrice(m, s, in.Items); err != nil {
		return ACPSession{}, err
	}
	for id, old := range st.m { // sessions last a day
		if a.now().Sub(old.created) > 24*time.Hour {
			delete(st.m, id)
			delete(st.idem, old.merchant+"\x00"+old.idem)
		}
	}
	st.m[s.ID] = s
	if idem != "" {
		st.idem[m.ID+"\x00"+idem] = s.ID
	}
	return *s, nil
}

func (a *App) acpGet(m Merchant, id string) (*ACPSession, error) {
	st := &a.acp
	st.init()
	s, ok := st.m[id]
	if !ok || s.merchant != m.ID {
		return nil, acpError{status: 404, Type: "invalid_request", Code: "not_found", Message: "no such checkout session"}
	}
	return s, nil
}

// ACPUpdate changes the items or the buyer of an open session.
func (a *App) ACPUpdate(m Merchant, id string, in acpIn) (ACPSession, error) {
	return a.acpKept(a.acpUpdate(m, id, in))
}

func (a *App) acpUpdate(m Merchant, id string, in acpIn) (ACPSession, error) {
	st := &a.acp
	st.mu.Lock()
	defer st.mu.Unlock()
	s, err := a.acpGet(m, id)
	if err != nil {
		return ACPSession{}, err
	}
	if s.Status == "completed" || s.Status == "canceled" {
		return ACPSession{}, acpBad("invalid", "this session is "+s.Status, "")
	}
	if in.Buyer != nil {
		s.Buyer = in.Buyer
	}
	if in.Items != nil {
		if err := a.acpPrice(m, s, in.Items); err != nil {
			return ACPSession{}, err
		}
	}
	return *s, nil
}

// ACPCancel cancels an open session.
func (a *App) ACPCancel(m Merchant, id string) (ACPSession, error) {
	return a.acpKept(a.acpCancel(m, id))
}

func (a *App) acpCancel(m Merchant, id string) (ACPSession, error) {
	st := &a.acp
	st.mu.Lock()
	defer st.mu.Unlock()
	s, err := a.acpGet(m, id)
	if err != nil {
		return ACPSession{}, err
	}
	if s.Status == "completed" {
		return ACPSession{}, acpError{status: 405, Type: "invalid_request", Code: "invalid", Message: "a completed session cannot be canceled; refund the order instead"}
	}
	s.Status = "canceled"
	return *s, nil
}

// ACPComplete pays the session with a one-time agent token and makes the shop's order. Completing
// a completed session answers with it again.
func (a *App) ACPComplete(ctx context.Context, m Merchant, id string, in acpIn) (ACPSession, error) {
	st := &a.acp
	st.mu.Lock()
	s, err := a.acpGet(m, id)
	if err != nil {
		st.mu.Unlock()
		return ACPSession{}, err
	}
	switch {
	case s.Status == "completed":
		cp := *s
		st.mu.Unlock()
		return cp, nil
	case s.Status != "ready_for_payment":
		st.mu.Unlock()
		return ACPSession{}, acpBad("invalid", "this session is "+s.Status, "")
	case in.PaymentData == nil || !strings.HasPrefix(in.PaymentData.Token, "apt_"):
		st.mu.Unlock()
		return ACPSession{}, acpBad("invalid", "payment_data.token is a one-time Agentgrid agent token (apt_…) for this shop and the total", "$.payment_data.token")
	case in.PaymentData.Provider != "" && in.PaymentData.Provider != acpProvider:
		st.mu.Unlock()
		return ACPSession{}, acpBad("invalid", "payment_data.provider is "+acpProvider, "$.payment_data.provider")
	}
	if in.Buyer != nil {
		s.Buyer = in.Buyer
	}
	total := s.total()
	st.mu.Unlock()

	o, err := a.CreateOrder(m, OrderInput{OrderID: id, Amount: FormatMoney("INR", total), Note: "Agent checkout " + id, Metadata: map[string]string{"acp_session": id}})
	if err != nil {
		return ACPSession{}, err
	}
	paid := o
	if o.Status != "PAID" && o.Status != "PROCESSING" { // else an earlier call paid it and stopped before it could say so
		paid, err = a.RedeemAgentToken(ctx, o.ID, in.PaymentData.Token)
	}
	defer a.keepACP(id) // the order, which is stored already, says whether it was paid

	st.mu.Lock()
	defer st.mu.Unlock()
	if err != nil {
		s.Messages = append(s.Messages, acpMessage{Type: "error", Code: "payment_declined", ContentType: "plain", Content: strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")})
		return *s, acpError{status: 402, Type: "processing_error", Code: "payment_declined", Message: err.Error()}
	}
	if paid.Status != "PAID" {
		s.Messages = append(s.Messages, acpMessage{Type: "info", Code: "payment_pending", ContentType: "plain", Content: "The payment is with the payer's bank; the order is " + paid.Status + "."})
	}
	s.Status = "completed"
	s.Order = map[string]string{"id": o.ID, "checkout_session_id": id, "permalink_url": a.publicBase(m.ID) + "/checkout/" + o.ID}
	return *s, nil
}

func acpWrite(w http.ResponseWriter, s ACPSession, err error) {
	var ae acpError
	switch {
	case err == nil:
		writeJSON(w, 200, s)
	case errors.As(err, &ae):
		writeJSON(w, ae.status, ae)
	default:
		gwErr(w, err)
	}
}

func (a *App) acpRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	read := func(w http.ResponseWriter, r *http.Request) (acpIn, bool) {
		var in acpIn
		if r.ContentLength == 0 {
			return in, true
		}
		return in, readBody(w, r, &in)
	}
	echo := func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("API-Version"); v != "" {
			w.Header().Set("API-Version", v)
		}
		if v := r.Header.Get("Request-Id"); v != "" {
			w.Header().Set("Request-Id", v)
		}
	}
	mux.HandleFunc("POST /gw/v1/acp/checkout_sessions", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		echo(w, r)
		in, ok := read(w, r)
		if !ok {
			return
		}
		s, err := a.ACPCreate(m, in, r.Header.Get("Idempotency-Key"))
		if err == nil {
			writeJSON(w, 201, s)
			return
		}
		acpWrite(w, s, err)
	})
	mux.HandleFunc("GET /gw/v1/acp/checkout_sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		echo(w, r)
		a.acp.mu.Lock()
		s, err := a.acpGet(m, r.PathValue("id"))
		var cp ACPSession
		if err == nil {
			cp = *s
		}
		a.acp.mu.Unlock()
		acpWrite(w, cp, err)
	})
	mux.HandleFunc("POST /gw/v1/acp/checkout_sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		echo(w, r)
		in, ok := read(w, r)
		if !ok {
			return
		}
		s, err := a.ACPUpdate(m, r.PathValue("id"), in)
		acpWrite(w, s, err)
	})
	mux.HandleFunc("POST /gw/v1/acp/checkout_sessions/{id}/complete", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		echo(w, r)
		in, ok := read(w, r)
		if !ok {
			return
		}
		s, err := a.ACPComplete(r.Context(), m, r.PathValue("id"), in)
		acpWrite(w, s, err)
	})
	mux.HandleFunc("POST /gw/v1/acp/checkout_sessions/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		echo(w, r)
		s, err := a.ACPCancel(m, r.PathValue("id"))
		acpWrite(w, s, err)
	})
}
