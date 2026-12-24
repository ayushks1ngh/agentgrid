package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/psp/authn"
)

// Two-person refunds (ADR-047). A shop may set an amount above which a refund
// asked for by a person on the console is only a request; a different person
// with a refund role approves it with the shop's UPI PIN, and only then does
// money move. The request id is the refund id, so approving twice is one refund.
// A server with the API key is the shop, not a person, and is not held back.

const (
	docSettings = "settings"
	docRefReq   = "refundreq"
)

// ShopSettings are a shop's own choices.
type ShopSettings struct {
	MerchantID         string `json:"merchantId"`
	RefundApprovalOver int64  `json:"refundApprovalOver"` // paise; 0: no second person needed
	// The shop's billing profile for invoices (ADR-050).
	LegalName     string         `json:"legalName,omitempty"`
	GSTIN         string         `json:"gstin,omitempty"`
	State         string         `json:"state,omitempty"`
	Address       string         `json:"address,omitempty"`
	InvoicePrefix string         `json:"invoicePrefix,omitempty"`
	InvoiceSeq    map[string]int `json:"invoiceSeq,omitempty"` // last number given, by financial year
}

// RefundRequest is a refund waiting for a second person.
type RefundRequest struct {
	ID          string    `json:"id"`
	MerchantID  string    `json:"merchantId"`
	OrderID     string    `json:"orderId"`
	Amount      int64     `json:"amountPaise"`
	Reason      string    `json:"reason,omitempty"`
	RequestedBy string    `json:"requestedBy"`
	At          time.Time `json:"at"`
	Status      string    `json:"status"` // PENDING, APPROVED, REJECTED
	DecidedBy   string    `json:"decidedBy,omitempty"`
	DecidedAt   time.Time `json:"decidedAt,omitempty"`
}

var ErrSamePerson = errors.New("a second person has to approve this refund: you asked for it")

// person returns the signed-in person for a request without an API key.
func (a *App) person(r *http.Request) (authn.Session, bool) {
	au := a.cfg.Gateway.Auth
	if au == nil || strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		return authn.Session{}, false
	}
	return au.FromRequest(r)
}

func (a *App) settingsFor(mid string) ShopSettings {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if s, ok := a.shopSettings[mid]; ok {
		return *s
	}
	return ShopSettings{MerchantID: mid}
}

// SetRefundApproval sets the amount above which a refund needs a second person.
func (a *App) SetRefundApproval(m Merchant, over int64) (ShopSettings, error) {
	if over < 0 {
		return ShopSettings{}, fmt.Errorf("%w: the amount cannot be negative", ErrInvalid)
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	s := &ShopSettings{MerchantID: m.ID}
	if cur, ok := a.shopSettings[m.ID]; ok {
		cp := *cur
		s = &cp
	}
	s.RefundApprovalOver = over
	if err := a.putDoc(docSettings, m.ID, s); err != nil {
		return ShopSettings{}, err
	}
	a.shopSettings[m.ID] = s
	return *s, nil
}

// SetBilling sets the shop's name, GSTIN, state and address for its invoices, and the prefix of its numbers.
func (a *App) SetBilling(m Merchant, legal, gstin, state, address, prefix string) (ShopSettings, error) {
	legal, gstin, state, address, prefix = strings.TrimSpace(legal), strings.ToUpper(strings.TrimSpace(gstin)), strings.TrimSpace(state), strings.TrimSpace(address), strings.ToUpper(strings.TrimSpace(prefix))
	switch {
	case len(legal) > 100 || strings.ContainsAny(legal, "\r\n"):
		return ShopSettings{}, fmt.Errorf("%w: legal name is at most 100 characters on one line", ErrInvalid)
	case gstin != "" && !gstinRE.MatchString(gstin):
		return ShopSettings{}, fmt.Errorf("%w: gstin is not a GSTIN", ErrInvalid)
	case state != "" && !stateRE.MatchString(state):
		return ShopSettings{}, fmt.Errorf("%w: state is a two-digit GST state code", ErrInvalid)
	case len(address) > 200:
		return ShopSettings{}, fmt.Errorf("%w: address is at most 200 characters", ErrInvalid)
	case prefix != "" && !prefixRE.MatchString(prefix):
		return ShopSettings{}, fmt.Errorf("%w: invoice prefix is 1 to 8 letters or digits", ErrInvalid)
	}
	if gstin != "" && state == "" {
		state = gstin[:2]
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	s := &ShopSettings{MerchantID: m.ID}
	if cur, ok := a.shopSettings[m.ID]; ok {
		cp := *cur
		s = &cp
	}
	s.LegalName, s.GSTIN, s.State, s.Address, s.InvoicePrefix = legal, gstin, state, address, prefix
	if err := a.putDoc(docSettings, m.ID, s); err != nil {
		return ShopSettings{}, err
	}
	a.shopSettings[m.ID] = s
	return *s, nil
}

var prefixRE = regexp.MustCompile(`^[A-Z0-9]{1,8}$`)

// needsSecond says how much a refund would return and whether it needs a second person.
func (a *App) needsSecond(m Merchant, orderID string, in RefundInput) (int64, bool, error) {
	limit := a.settingsFor(m.ID).RefundApprovalOver
	if limit <= 0 {
		return 0, false, nil
	}
	a.gmu.Lock()
	o, ok := a.orders[orderID]
	if !ok || !owns(m, o) {
		a.gmu.Unlock()
		return 0, false, ErrNotFound
	}
	for _, r := range o.Refunds {
		if r.ID == in.RefundID { // a repeat of a refund already made: not a new request
			a.gmu.Unlock()
			return 0, false, nil
		}
	}
	amt := o.Amount - o.refunded()
	a.gmu.Unlock()
	if strings.TrimSpace(in.Amount) != "" {
		v, err := ParseAmount(in.Amount)
		if err != nil {
			return 0, false, err
		}
		amt = v
	}
	return amt, amt > limit, nil
}

// RequestRefund records a refund for a second person to approve. The PIN is not taken.
func (a *App) RequestRefund(m Merchant, orderID string, in RefundInput, amount int64, by string) (RefundRequest, error) {
	if !refRE.MatchString(in.RefundID) {
		return RefundRequest{}, fmt.Errorf("%w: refundId must be 1 to 64 letters, digits or . _ : -", ErrInvalid)
	}
	if len(in.Reason) > 100 {
		return RefundRequest{}, fmt.Errorf("%w: reason is too long", ErrInvalid)
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if old, ok := a.refundReqs[in.RefundID]; ok {
		if old.MerchantID != m.ID || old.OrderID != orderID || old.Amount != amount {
			return RefundRequest{}, ErrRefundMismatch
		}
		return *old, nil
	}
	req := &RefundRequest{ID: in.RefundID, MerchantID: m.ID, OrderID: orderID, Amount: amount, Reason: in.Reason, RequestedBy: by, At: a.now(), Status: "PENDING"}
	if err := a.putDoc(docRefReq, req.ID, req); err != nil {
		return RefundRequest{}, err
	}
	a.refundReqs[req.ID] = req
	return *req, nil
}

// DecideRefund approves (with the shop's PIN) or rejects a request. Approval
// needs someone other than the requester; the refund is made with the
// request's id, amount and reason.
func (a *App) DecideRefund(ctx context.Context, m Merchant, id, by string, approve bool, pin string) (RefundRequest, *RefundView, error) {
	a.gmu.Lock()
	req, ok := a.refundReqs[id]
	if !ok || req.MerchantID != m.ID {
		a.gmu.Unlock()
		return RefundRequest{}, nil, ErrNotFound
	}
	if req.Status != "PENDING" {
		cp := *req
		a.gmu.Unlock()
		return cp, nil, fmt.Errorf("%w: this request was already %s", ErrConflict, strings.ToLower(cp.Status))
	}
	if approve && strings.EqualFold(req.RequestedBy, by) {
		a.gmu.Unlock()
		return RefundRequest{}, nil, fmt.Errorf("%w: %v", ErrInvalid, ErrSamePerson)
	}
	cp := *req
	a.gmu.Unlock()
	var view *RefundView
	if approve {
		v, err := a.Refund(ctx, m, cp.OrderID, RefundInput{RefundID: cp.ID, Amount: rupees(cp.Amount), Reason: cp.Reason, PIN: pin})
		if err != nil {
			return cp, nil, err // the request stays pending: a wrong PIN can be tried again
		}
		view = &v
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if approve {
		req.Status = "APPROVED"
	} else {
		req.Status = "REJECTED"
	}
	req.DecidedBy, req.DecidedAt = by, a.now()
	_ = a.putDoc(docRefReq, req.ID, req)
	return *req, view, nil
}

// RefundRequests lists a shop's requests, waiting ones first, newest first.
func (a *App) RefundRequests(m Merchant) []RefundRequest {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	out := []RefundRequest{}
	for _, r := range a.refundReqs {
		if r.MerchantID == m.ID {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Status == "PENDING") != (out[j].Status == "PENDING") {
			return out[i].Status == "PENDING"
		}
		return out[i].At.After(out[j].At)
	})
	return out
}

func (a *App) loadApprovalDocsLocked(ctx context.Context, d DocStore) error {
	if err := a.loadBrandDocs(ctx, d); err != nil {
		return err
	}
	if err := a.loadDomainDocs(ctx, d); err != nil {
		return err
	}
	if err := a.loadRuleDocs(ctx, d); err != nil {
		return err
	}
	if err := a.loadAppDocs(ctx, d); err != nil {
		return err
	}
	if err := a.loadAgentDocs(ctx, d); err != nil {
		return err
	}
	if err := a.loadBooksMoreDocs(ctx, d); err != nil {
		return err
	}
	if err := a.loadBillDocs(ctx, d); err != nil {
		return err
	}
	if err := a.loadFollowupDocs(ctx, d); err != nil {
		return err
	}
	set, err := d.LoadDocs(ctx, docSettings)
	if err != nil {
		return err
	}
	for _, raw := range set {
		var s ShopSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("stored shop settings cannot be read: %w", err)
		}
		a.shopSettings[s.MerchantID] = &s
	}
	reqs, err := d.LoadDocs(ctx, docRefReq)
	if err != nil {
		return err
	}
	for _, raw := range reqs {
		var r RefundRequest
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("a stored refund request cannot be read: %w", err)
		}
		a.refundReqs[r.ID] = &r
	}
	if err := a.loadCatalogDocsLocked(ctx, d); err != nil {
		return err
	}
	return a.loadInvoiceDocsLocked(ctx, d)
}

func (a *App) approvalRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/settings", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		s := a.settingsFor(m.ID)
		writeJSON(w, 200, map[string]any{"refundApprovalOverPaise": s.RefundApprovalOver, "refundApprovalOver": rupees(s.RefundApprovalOver),
			"billing": map[string]string{"legalName": s.LegalName, "gstin": s.GSTIN, "state": s.State, "address": s.Address, "invoicePrefix": s.InvoicePrefix}})
	})
	mux.HandleFunc("POST /gw/v1/billing", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			LegalName     string `json:"legalName"`
			GSTIN         string `json:"gstin"`
			State         string `json:"state"`
			Address       string `json:"address"`
			InvoicePrefix string `json:"invoicePrefix"`
		}
		if !readBody(w, r, &in) {
			return
		}
		s, err := a.SetBilling(m, in.LegalName, in.GSTIN, in.State, in.Address, in.InvoicePrefix)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]string{"legalName": s.LegalName, "gstin": s.GSTIN, "state": s.State, "address": s.Address, "invoicePrefix": s.InvoicePrefix})
	})
	mux.HandleFunc("POST /gw/v1/settings", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			RefundApprovalOver string `json:"refundApprovalOver"` // rupees; "" or "0" turns it off
		}
		if !readBody(w, r, &in) {
			return
		}
		var over int64
		if v := strings.TrimSpace(in.RefundApprovalOver); v != "" && v != "0" {
			p, err := ParseAmount(v)
			if err != nil {
				gwErr(w, err)
				return
			}
			over = p
		}
		s, err := a.SetRefundApproval(m, over)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"refundApprovalOverPaise": s.RefundApprovalOver, "refundApprovalOver": rupees(s.RefundApprovalOver)})
	})
	mux.HandleFunc("GET /gw/v1/refund-requests", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		writeJSON(w, 200, map[string]any{"requests": a.RefundRequests(m)})
	})
	decide := func(approve bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			m, ok := auth(w, r)
			if !ok {
				return
			}
			who, isPerson := a.person(r)
			if !isPerson {
				writeJSON(w, 403, map[string]string{"error": "a person decides a refund request, from the console"})
				return
			}
			var in struct {
				PIN string `json:"pin"`
			}
			if approve && !readBody(w, r, &in) {
				return
			}
			req, v, err := a.DecideRefund(r.Context(), m, r.PathValue("id"), who.Email, approve, in.PIN)
			if err != nil {
				gwErr(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"request": req, "refund": v})
		}
	}
	mux.HandleFunc("POST /gw/v1/refund-requests/{id}/approve", decide(true))
	mux.HandleFunc("POST /gw/v1/refund-requests/{id}/reject", decide(false))
}
