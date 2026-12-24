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
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CollectItem is a request for money as the customer sees it: one that the
// customer made (outgoing) or one aimed at the customer (incoming).
type CollectItem struct {
	ID string `json:"id"` // the collect id, shared by both sides
	// Key identifies this side's copy. One PSP can serve both the requester
	// and the payer, so the collect id alone is not unique here.
	Key          string    `json:"key"`
	Direction    string    `json:"direction"` // "incoming" or "outgoing"
	Payer        string    `json:"payer"`
	Payee        string    `json:"payee"`
	Amount       int64     `json:"amount"` // minor units
	Note         string    `json:"note,omitempty"`
	State        string    `json:"state"` // PENDING, APPROVED, DECLINED, EXPIRED, REJECTED
	PaymentTxnID string    `json:"paymentTxnId,omitempty"`
	PaymentState string    `json:"paymentState,omitempty"`
	Message      string    `json:"message"`
	Error        string    `json:"error,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt"`
	CreatedAt    time.Time `json:"createdAt"`
}

// CollectInput is a customer asking someone else for money.
type CollectInput struct {
	Payee  string `json:"payee"` // the customer asking, who receives the money
	Payer  string `json:"payer"` // who is asked
	Amount string `json:"amount"`
	Note   string `json:"note"`
	TTL    int32  `json:"ttlSeconds"`
}

// RequestMoney sends a collect request to the switch.
func (a *App) RequestMoney(ctx context.Context, in CollectInput) (CollectItem, error) {
	amt, err := ParseAmount(in.Amount)
	if err != nil {
		return CollectItem{}, err
	}
	if !strings.Contains(in.Payee, "@") || !strings.Contains(in.Payer, "@") || in.Payee == in.Payer {
		return CollectItem{}, fmt.Errorf("%w: ask someone else, using their name@bank address", ErrInvalid)
	}
	id, err := a.newTxnID(in.Payer) // the payer pays, so their cell holds the request
	if err != nil {
		return CollectItem{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	item := CollectItem{ID: id.String(), Key: "out:" + id.String(), Direction: "outgoing", Payer: in.Payer, Payee: in.Payee, Amount: amt, Note: in.Note,
		State: "PENDING", CreatedAt: a.now()}
	resp, err := a.switchc.Collect(ctx, connect.NewRequest(&openupiv1.CollectRequest{
		Header:   &openupiv1.Header{ApiVersion: "v1", TxnId: item.ID, MsgId: "c1", ParticipantId: a.cfg.ID, SentAt: timestamppb.New(a.now())},
		PayerVpa: in.Payer, PayeeVpa: in.Payee, Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"}, Note: in.Note, TtlSeconds: in.TTL,
	}))
	if err != nil {
		return CollectItem{}, fmt.Errorf("the request did not reach the switch: %w", err)
	}
	if resp.Msg.Code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		item.State, item.Message = "REJECTED", codeText(short(resp.Msg.Code.String(), "RESPONSE_CODE_"))
	} else {
		item.State = short(resp.Msg.State.String(), "COLLECT_STATE_")
		item.ExpiresAt = resp.Msg.ExpiresAt.AsTime()
		item.Message = collectMessage(&item)
	}
	a.mu.Lock()
	a.collects[item.Key] = &item
	a.mu.Unlock()
	_ = a.keepCollect(item.Key) // the switch has the request either way
	return item, nil
}

// NotifyCollect implements PspCallbackService: the switch tells this PSP that
// one of its customers has been asked for money. A repeat changes nothing.
func (a *App) NotifyCollect(_ context.Context, req *connect.Request[openupiv1.NotifyCollectRequest]) (*connect.Response[openupiv1.NotifyCollectResponse], error) {
	n := req.Msg
	id := n.GetHeader().GetTxnId()
	a.mu.Lock()
	key := "in:" + id
	if _, seen := a.collects[key]; !seen {
		item := &CollectItem{ID: id, Key: key, Direction: "incoming", Payer: n.PayerVpa, Payee: n.PayeeVpa, Amount: n.GetAmount().GetMinorUnits(),
			Note: n.Note, State: "PENDING", ExpiresAt: n.GetExpiresAt().AsTime(), CreatedAt: a.now()}
		item.Message = collectMessage(item)
		a.collects[key] = item
	}
	a.mu.Unlock()
	if err := a.keepCollect(key); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err) // the switch delivers it again
	}
	return connect.NewResponse(&openupiv1.NotifyCollectResponse{Header: &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: n.GetHeader().GetMsgId(), ParticipantId: a.cfg.ID}}), nil
}

// RespondToCollect approves (with the PIN) or declines an incoming request.
// A payment that fails (wrong PIN, no funds) leaves the request pending, so
// the customer can try again until it expires.
func (a *App) RespondToCollect(ctx context.Context, key string, approve bool, pin string) (CollectItem, error) {
	a.mu.Lock()
	it, ok := a.collects[key]
	a.mu.Unlock()
	if !ok || it.Direction != "incoming" {
		return CollectItem{}, ErrNotFound
	}
	if approve && pin == "" {
		return CollectItem{}, fmt.Errorf("%w: enter your PIN to approve", ErrInvalid)
	}
	if approve {
		if err := a.checkDevice(ctx, it.Payer); err != nil {
			return CollectItem{}, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchc.RespondCollect(ctx, connect.NewRequest(&openupiv1.RespondCollectRequest{
		Header:  &openupiv1.Header{ApiVersion: "v1", TxnId: it.ID, MsgId: fmt.Sprintf("r%d", a.now().UnixNano()), ParticipantId: a.cfg.ID, SentAt: timestamppb.New(a.now())},
		Approve: approve, EncryptedPinBlock: []byte(pin),
	}))
	defer a.keepCollect(key) // after the unlock below
	a.mu.Lock()
	defer a.mu.Unlock()
	it.Error = ""
	if switchBusy(err) { // the request is still open and no payment exists (ADR-107)
		it.Message = codeText("SWITCH_BUSY")
		return *it, nil
	}
	if err != nil {
		// No answer: the payment may have started. Check status settles it.
		it.Error = err.Error()
		it.Message = "No answer from the switch. Use Check status before trying again."
		return *it, nil
	}
	a.applyCollect(it, resp.Msg.State, resp.Msg.Code, resp.Msg.PaymentTxnId, resp.Msg.PaymentState)
	return *it, nil
}

// RefreshCollect asks the switch for the latest state of a request.
func (a *App) RefreshCollect(ctx context.Context, key string) (CollectItem, error) {
	a.mu.Lock()
	it, ok := a.collects[key]
	a.mu.Unlock()
	if !ok {
		return CollectItem{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	resp, err := a.switchc.GetCollectStatus(ctx, connect.NewRequest(&openupiv1.GetCollectStatusRequest{
		Header: &openupiv1.Header{ApiVersion: "v1", TxnId: it.ID, MsgId: fmt.Sprintf("s%d", a.now().UnixNano()), ParticipantId: a.cfg.ID},
	}))
	defer a.keepCollect(key)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		it.Error = err.Error()
		return *it, nil
	}
	it.Error = ""
	a.applyCollect(it, resp.Msg.State, resp.Msg.Code, resp.Msg.PaymentTxnId, resp.Msg.PaymentState)
	return *it, nil
}

// applyCollect copies the switch's answer onto the item. Caller holds a.mu.
func (a *App) applyCollect(it *CollectItem, st openupiv1.CollectState, code openupiv1.ResponseCode, payTxn string, payState openupiv1.TxnState) {
	it.State = short(st.String(), "COLLECT_STATE_")
	it.PaymentTxnID = payTxn
	it.PaymentState = ""
	if payState != openupiv1.TxnState_TXN_STATE_UNSPECIFIED {
		it.PaymentState = short(payState.String(), "TXN_STATE_")
	}
	it.Message = collectMessage(it)
	// A request that went back to PENDING because the payment failed says why.
	if it.State == "PENDING" && code != openupiv1.ResponseCode_RESPONSE_CODE_UNSPECIFIED && code != openupiv1.ResponseCode_RESPONSE_CODE_OK {
		it.Message = codeText(short(code.String(), "RESPONSE_CODE_")) + " You can try again."
	}
}

func collectMessage(it *CollectItem) string {
	asked := "Waiting for " + it.Payer + " to approve."
	if it.Direction == "incoming" {
		asked = it.Payee + " is asking you for money. Approve with your PIN or decline."
	}
	switch it.State {
	case "PENDING":
		return asked
	case "DECLINED":
		return "Declined."
	case "EXPIRED":
		return "Expired before it was answered."
	case "APPROVED":
		switch it.PaymentState {
		case "SUCCESS":
			return "Approved and paid."
		case "DEEMED":
			return "Approved. The payment is pending while the banks confirm it. Do not approve again."
		case "":
			return "Approved. Payment starting."
		}
		return "Approved. Payment in progress."
	}
	return ""
}

// ListCollects returns requests, newest first.
func (a *App) ListCollects() []CollectItem {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]CollectItem, 0, len(a.collects))
	for _, it := range a.collects {
		c := *it
		// Show an overdue pending request as expired; the switch confirms on refresh.
		if c.State == "PENDING" && !c.ExpiresAt.IsZero() && !a.now().Before(c.ExpiresAt) {
			c.State, c.Message = "EXPIRED", collectMessage(&CollectItem{State: "EXPIRED"})
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Key > out[j].Key
	})
	return out
}

func (a *App) collectRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/collects", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, a.ListCollects()) })
	mux.HandleFunc("POST /api/collects", func(w http.ResponseWriter, r *http.Request) {
		var in CollectInput
		if !readBody(w, r, &in) {
			return
		}
		it, err := a.RequestMoney(r.Context(), in)
		replyItem(w, it, err)
	})
	mux.HandleFunc("POST /api/collects/{id}/respond", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Approve bool   `json:"approve"`
			PIN     string `json:"pin"`
		}
		if !readBody(w, r, &in) {
			return
		}
		it, err := a.RespondToCollect(r.Context(), r.PathValue("id"), in.Approve, in.PIN)
		replyItem(w, it, err)
	})
	mux.HandleFunc("POST /api/collects/{id}/refresh", func(w http.ResponseWriter, r *http.Request) {
		it, err := a.RefreshCollect(r.Context(), r.PathValue("id"))
		replyItem(w, it, err)
	})
}
