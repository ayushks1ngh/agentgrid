package app

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// MandateItem is a standing authorisation as the customer sees it: one this
// PSP's customer asked for (outgoing: the customer is the payee) or one asked
// of this PSP's customer (incoming: the customer is the payer).
type MandateItem struct {
	ID         string    `json:"id"`
	Key        string    `json:"key"` // "in:" or "out:" plus the id; one PSP can hold both sides
	Direction  string    `json:"direction"`
	Payer      string    `json:"payer"`
	Payee      string    `json:"payee"`
	Max        int64     `json:"max"` // minor units, per payment
	Frequency  string    `json:"frequency"`
	ValidUntil time.Time `json:"validUntil"`
	Note       string    `json:"note,omitempty"`
	State      string    `json:"state"` // PENDING, ACTIVE, DECLINED, EXPIRED, REVOKED, REJECTED
	Message    string    `json:"message"`
	Error      string    `json:"error,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// MandateInput is a customer asking another for a standing authorisation.
type MandateInput struct {
	Payee     string `json:"payee"` // the customer asking, who will be paid
	Payer     string `json:"payer"`
	Max       string `json:"max"`       // rupees, per payment
	Frequency string `json:"frequency"` // DAILY, WEEKLY or MONTHLY
	Days      int    `json:"days"`      // how long it runs
	Note      string `json:"note"`
}

func frequencyOf(s string) (openupiv1.MandateFrequency, bool) {
	switch strings.ToUpper(s) {
	case "DAILY":
		return openupiv1.MandateFrequency_MANDATE_FREQUENCY_DAILY, true
	case "WEEKLY":
		return openupiv1.MandateFrequency_MANDATE_FREQUENCY_WEEKLY, true
	case "MONTHLY":
		return openupiv1.MandateFrequency_MANDATE_FREQUENCY_MONTHLY, true
	}
	return 0, false
}

// RequestMandate asks another customer for a standing authorisation.
func (a *App) RequestMandate(ctx context.Context, in MandateInput) (MandateItem, error) {
	max, err := ParseAmount(in.Max)
	if err != nil {
		return MandateItem{}, err
	}
	freq, ok := frequencyOf(in.Frequency)
	if !ok {
		return MandateItem{}, fmt.Errorf("%w: choose daily, weekly or monthly", ErrInvalid)
	}
	if in.Days <= 0 || in.Days > 365 {
		return MandateItem{}, fmt.Errorf("%w: a mandate can run for 1 to 365 days", ErrInvalid)
	}
	if !strings.Contains(in.Payee, "@") || !strings.Contains(in.Payer, "@") || in.Payee == in.Payer {
		return MandateItem{}, fmt.Errorf("%w: ask someone else, using their name@bank address", ErrInvalid)
	}
	id, err := a.newTxnID(in.Payer) // the payer is debited, so their cell holds the mandate
	if err != nil {
		return MandateItem{}, err
	}
	until := a.now().Add(time.Duration(in.Days) * 24 * time.Hour)
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	item := MandateItem{ID: id.String(), Key: "out:" + id.String(), Direction: "outgoing", Payer: in.Payer, Payee: in.Payee, Max: max,
		Frequency: strings.ToUpper(in.Frequency), ValidUntil: until, Note: in.Note, State: "PENDING", CreatedAt: a.now()}
	resp, err := a.switchc.CreateMandate(ctx, connect.NewRequest(&openupiv1.CreateMandateRequest{
		Header:   &openupiv1.Header{ApiVersion: "v1", TxnId: item.ID, MsgId: "c1", ParticipantId: a.cfg.ID, SentAt: timestamppb.New(a.now())},
		PayerVpa: in.Payer, PayeeVpa: in.Payee, MaxAmount: &openupiv1.Amount{MinorUnits: max, Currency: "INR"},
		Frequency: freq, ValidUntil: timestamppb.New(until), Note: in.Note,
	}))
	if err != nil {
		return MandateItem{}, fmt.Errorf("the request did not reach the switch: %w", err)
	}
	if resp.Msg.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		item.State, item.Message = "REJECTED", codeText(short(resp.Msg.Code.String(), "RESPONSE_CODE_"))
	} else {
		item.Message = mandateMessage(&item)
	}
	a.mu.Lock()
	a.mandates[item.Key] = &item
	a.mu.Unlock()
	if err := a.keepMandate(item.Key); err != nil {
		return MandateItem{}, err
	}
	return item, nil
}

// NotifyMandate implements PspCallbackService: a payee is asking one of this
// PSP's customers for a standing authorisation. A repeat changes nothing.
func (a *App) NotifyMandate(_ context.Context, req *connect.Request[openupiv1.NotifyMandateRequest]) (*connect.Response[openupiv1.NotifyMandateResponse], error) {
	n := req.Msg
	id := n.GetHeader().GetTxnId()
	key := "in:" + id
	a.mu.Lock()
	if _, seen := a.mandates[key]; !seen {
		item := &MandateItem{ID: id, Key: key, Direction: "incoming", Payer: n.PayerVpa, Payee: n.PayeeVpa, Max: n.GetMaxAmount().GetMinorUnits(),
			Frequency: short(n.Frequency.String(), "MANDATE_FREQUENCY_"), ValidUntil: n.GetValidUntil().AsTime(), Note: n.Note,
			State: "PENDING", CreatedAt: a.now()}
		item.Message = mandateMessage(item)
		a.mandates[key] = item
	}
	a.mu.Unlock()
	if err := a.keepMandate(key); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err) // the switch delivers it again
	}
	return connect.NewResponse(&openupiv1.NotifyMandateResponse{Header: &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: n.GetHeader().GetMsgId(), ParticipantId: a.cfg.ID}}), nil
}

// RespondToMandate approves (with the PIN, once) or declines an incoming request.
func (a *App) RespondToMandate(ctx context.Context, key string, approve bool, pin string) (MandateItem, error) {
	a.mu.Lock()
	it, ok := a.mandates[key]
	a.mu.Unlock()
	if !ok || it.Direction != "incoming" {
		return MandateItem{}, ErrNotFound
	}
	if approve && pin == "" {
		return MandateItem{}, fmt.Errorf("%w: enter your PIN to approve", ErrInvalid)
	}
	if approve {
		if err := a.checkDevice(ctx, it.Payer); err != nil {
			return MandateItem{}, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchc.RespondMandate(ctx, connect.NewRequest(&openupiv1.RespondMandateRequest{
		Header:  &openupiv1.Header{ApiVersion: "v1", TxnId: it.ID, MsgId: fmt.Sprintf("r%d", a.now().UnixNano()), ParticipantId: a.cfg.ID, SentAt: timestamppb.New(a.now())},
		Approve: approve, EncryptedPinBlock: []byte(pin),
	}))
	defer a.keepMandate(key) // after the unlock below
	a.mu.Lock()
	defer a.mu.Unlock()
	it.Error = ""
	if err != nil {
		it.Error = err.Error()
		return *it, nil
	}
	it.State = short(resp.Msg.State.String(), "MANDATE_STATE_")
	it.Message = mandateMessage(it)
	if it.State == "PENDING" && resp.Msg.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		it.Message = codeText(short(resp.Msg.Code.String(), "RESPONSE_CODE_")) + " You can try again."
	}
	return *it, nil
}

// RevokeMandate ends a mandate the customer gave. Only the payer can.
func (a *App) RevokeMandate(ctx context.Context, key string) (MandateItem, error) {
	a.mu.Lock()
	it, ok := a.mandates[key]
	a.mu.Unlock()
	if !ok || it.Direction != "incoming" {
		return MandateItem{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchc.RevokeMandate(ctx, connect.NewRequest(&openupiv1.RevokeMandateRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: it.ID, MsgId: fmt.Sprintf("v%d", a.now().UnixNano()), ParticipantId: a.cfg.ID},
	}))
	defer a.keepMandate(key)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		it.Error = err.Error()
		return *it, nil
	}
	it.Error = ""
	if resp.Msg.Code == openupiv1.ResponseCode_RESPONSE_CODE_OK {
		it.State = "REVOKED"
		it.Message = mandateMessage(it)
	} else {
		it.Message = codeText(short(resp.Msg.Code.String(), "RESPONSE_CODE_")) + " It is still active."
	}
	return *it, nil
}

// RefreshMandate asks the switch for the latest state of a mandate.
func (a *App) RefreshMandate(ctx context.Context, key string) (MandateItem, error) {
	a.mu.Lock()
	it, ok := a.mandates[key]
	a.mu.Unlock()
	if !ok {
		return MandateItem{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchc.GetMandate(ctx, connect.NewRequest(&openupiv1.GetMandateRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: it.ID, MsgId: fmt.Sprintf("s%d", a.now().UnixNano()), ParticipantId: a.cfg.ID},
	}))
	changed := false
	defer func() {
		if changed {
			_ = a.keepMandate(key)
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		it.Error = err.Error()
		return *it, nil
	}
	it.Error = ""
	if resp.Msg.Code == openupiv1.ResponseCode_RESPONSE_CODE_OK {
		st := short(resp.Msg.State.String(), "MANDATE_STATE_")
		changed = st != it.State
		it.State = st
		it.Message = mandateMessage(it)
	}
	return *it, nil
}

// Charge takes one payment under a mandate the customer was given (outgoing).
// It needs no PIN: the payer approved once. The payment is recorded in the
// payments list like any other.
func (a *App) Charge(ctx context.Context, key, amount, note string) (Payment, error) {
	id, err := a.chargeID(key)
	if err != nil {
		return Payment{}, err
	}
	return a.chargeWith(ctx, key, amount, note, id)
}

// chargeWith is Charge with a payment id from chargeID that the caller has stored first, so that a
// crash leaves a charge to look up and never one taken twice. An error means nothing was sent.
func (a *App) chargeWith(ctx context.Context, key, amount, note string, id txnid.ID) (Payment, error) {
	a.mu.Lock()
	it, ok := a.mandates[key]
	a.mu.Unlock()
	if !ok || it.Direction != "outgoing" {
		return Payment{}, ErrNotFound
	}
	minor, err := ParseAmount(amount)
	if err != nil {
		return Payment{}, err
	}
	p := &Payment{TxnID: id.String(), MsgID: "e1", From: it.Payer, To: it.Payee, Amount: minor, Note: note,
		State: "SENDING", CreatedAt: a.now(), UpdatedAt: a.now(), sends: 1, sentAt: a.now()}
	p.Message = explain(p)
	a.mu.Lock()
	a.payments[p.TxnID] = p
	a.trim()
	a.mu.Unlock()
	if err := a.keepPayment(p.TxnID); err != nil {
		a.mu.Lock()
		delete(a.payments, p.TxnID)
		a.mu.Unlock()
		return Payment{}, err
	}
	defer a.keepPayment(p.TxnID)

	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchc.ExecuteMandate(ctx, connect.NewRequest(&openupiv1.ExecuteMandateRequest{
		Header:    &openupiv1.Header{ApiVersion: "v1", TxnId: p.TxnID, MsgId: p.MsgID, ParticipantId: a.cfg.ID, SentAt: timestamppb.New(a.now())},
		MandateId: it.ID, Amount: &openupiv1.Amount{MinorUnits: minor, Currency: "INR"}, Note: note,
	}))
	a.mu.Lock()
	defer a.mu.Unlock()
	p.UpdatedAt = a.now()
	if switchBusy(err) && p.sends == 1 {
		neverStarted(p, "SWITCH_BUSY")
	} else if err != nil {
		p.Error = err.Error()
		p.State = "UNKNOWN"
	} else {
		p.answered = true
		p.Code = short(resp.Msg.Code.String(), "RESPONSE_CODE_")
		if resp.Msg.State != openupiv1.TxnState_TXN_STATE_UNSPECIFIED {
			p.State = short(resp.Msg.State.String(), "TXN_STATE_")
		} else {
			p.State = "DECLINED" // refused before a payment started
		}
	}
	p.Message = explain(p)
	return *p, nil
}

func mandateMessage(it *MandateItem) string {
	who := it.Payer
	if it.Direction == "incoming" {
		who = it.Payee
	}
	terms := fmt.Sprintf("up to %s %s until %s", rupeesText(it.Max), strings.ToLower(it.Frequency), it.ValidUntil.Format("2 Jan 2006"))
	switch it.State {
	case "PENDING":
		if it.Direction == "incoming" {
			return who + " asks to take payments " + terms + ". Approve once with your PIN or decline."
		}
		return "Waiting for " + it.Payer + " to approve payments " + terms + "."
	case "ACTIVE":
		if it.Direction == "incoming" {
			return "Active: " + who + " can take payments " + terms + ". You can revoke it at any time."
		}
		return "Active: you can take payments " + terms + " without asking again."
	case "DECLINED":
		return "Declined."
	case "EXPIRED":
		return "Expired."
	case "REVOKED":
		return "Revoked. No more payments can be taken."
	}
	return ""
}

func rupeesText(minor int64) string { return fmt.Sprintf("₹%d.%02d", minor/100, minor%100) }

// ListMandates returns mandates, newest first.
func (a *App) ListMandates() []MandateItem {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]MandateItem, 0, len(a.mandates))
	for _, it := range a.mandates {
		out = append(out, *it)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Key > out[j].Key
	})
	return out
}

func (a *App) mandateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/mandates", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, a.ListMandates()) })
	mux.HandleFunc("POST /api/mandates", func(w http.ResponseWriter, r *http.Request) {
		var in MandateInput
		if !readBody(w, r, &in) {
			return
		}
		it, err := a.RequestMandate(r.Context(), in)
		replyMandate(w, it, err)
	})
	mux.HandleFunc("POST /api/mandates/{key}/respond", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Approve bool   `json:"approve"`
			PIN     string `json:"pin"`
		}
		if !readBody(w, r, &in) {
			return
		}
		it, err := a.RespondToMandate(r.Context(), r.PathValue("key"), in.Approve, in.PIN)
		replyMandate(w, it, err)
	})
	mux.HandleFunc("POST /api/mandates/{key}/revoke", func(w http.ResponseWriter, r *http.Request) {
		it, err := a.RevokeMandate(r.Context(), r.PathValue("key"))
		replyMandate(w, it, err)
	})
	mux.HandleFunc("POST /api/mandates/{key}/refresh", func(w http.ResponseWriter, r *http.Request) {
		it, err := a.RefreshMandate(r.Context(), r.PathValue("key"))
		replyMandate(w, it, err)
	})
	mux.HandleFunc("POST /api/mandates/{key}/charge", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Amount string `json:"amount"`
			Note   string `json:"note"`
		}
		if !readBody(w, r, &in) {
			return
		}
		p, err := a.Charge(r.Context(), r.PathValue("key"), in.Amount, in.Note)
		reply(w, p, err)
	})
}

func replyMandate(w http.ResponseWriter, it MandateItem, err error) {
	switch {
	case err == nil:
		writeJSON(w, 200, it)
	case isInvalid(err):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case err == ErrNotFound:
		writeJSON(w, 404, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 502, map[string]string{"error": err.Error()})
	}
}
