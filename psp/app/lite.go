package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

// Lite (ADR-059): a small balance at the payer's bank that pays up to ₹500 with no PIN. The
// bank holds the balance and enforces every limit; the PSP adds one rule of its own: only an
// address locked to a device (ADR-058) may pay by Lite, and that device proves itself on each
// payment, so a lost PIN-less shortcut is never one tap from someone else's browser.
const (
	LiteMaxPayment = 50000  // ₹500, as the bank enforces it; the PSP refuses earlier with a clearer message
	LiteMaxBalance = 200000 // ₹2,000
)

// ErrLiteNeedsDevice is a Lite request for an address that is not locked to a device.
var ErrLiteNeedsDevice = errors.New("Lite works only on a phone your address is locked to: lock it under Settings first")

// LiteBalance is what the payer app shows.
type LiteBalance struct {
	Payer      string `json:"payer"`
	Enabled    bool   `json:"enabled"` // the address is locked to a device, so Lite may be used
	Balance    int64  `json:"balance"` // minor units
	SpentToday int64  `json:"spentToday"`
	MaxBalance int64  `json:"maxBalance"`
	MaxPayment int64  `json:"maxPayment"`
	Code       string `json:"code,omitempty"`
}

func (a *App) liteAllowed(vpa string) bool { return a.deviceOn() && a.Bound(vpa) }

func (a *App) liteHeader(payer string) (*openupiv1.Header, error) {
	id, err := a.newTxnID(payer)
	if err != nil {
		return nil, err
	}
	return &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: "m1", ParticipantId: a.cfg.ID}, nil
}

func checkPayer(vpa string) error {
	if !strings.Contains(vpa, "@") || len(vpa) > 256 {
		return fmt.Errorf("%w: a VPA looks like name@bank", ErrInvalid)
	}
	return nil
}

// GetLite reads the payer's Lite balance from their bank.
func (a *App) GetLite(ctx context.Context, payer string) (LiteBalance, error) {
	if err := checkPayer(payer); err != nil {
		return LiteBalance{}, err
	}
	out := LiteBalance{Payer: payer, Enabled: a.liteAllowed(payer), MaxBalance: LiteMaxBalance, MaxPayment: LiteMaxPayment}
	h, err := a.liteHeader(payer)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	r, err := a.switchc.GetLiteBalance(ctx, connect.NewRequest(&openupiv1.GetLiteBalanceRequest{Header: h, PayerVpa: payer}))
	if err != nil {
		return out, fmt.Errorf("the bank could not be asked: %w", err)
	}
	out.Code = short(r.Msg.GetCode().String(), "RESPONSE_CODE_")
	out.Balance, out.SpentToday = r.Msg.GetBalance().GetMinorUnits(), r.Msg.GetSpentToday().GetMinorUnits()
	return out, nil
}

// TopUpLite moves money into the payer's Lite balance; their bank checks the PIN. It needs the
// device too, when the address is locked to one.
func (a *App) TopUpLite(ctx context.Context, payer, amount, pin string) (LiteBalance, error) {
	if err := checkPayer(payer); err != nil {
		return LiteBalance{}, err
	}
	if !a.liteAllowed(payer) {
		return LiteBalance{}, fmt.Errorf("%w: %v", ErrInvalid, ErrLiteNeedsDevice)
	}
	amt, err := ParseAmount(amount)
	if err != nil {
		return LiteBalance{}, err
	}
	if pin == "" {
		return LiteBalance{}, fmt.Errorf("%w: enter your PIN to add money to Lite", ErrInvalid)
	}
	if err := a.checkDevice(ctx, payer); err != nil {
		return LiteBalance{}, err
	}
	h, err := a.liteHeader(payer)
	if err != nil {
		return LiteBalance{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	r, err := a.switchc.TopUpLite(cctx, connect.NewRequest(&openupiv1.TopUpLiteRequest{Header: h, PayerVpa: payer,
		Amount: &openupiv1.Amount{MinorUnits: amt, Currency: "INR"}, EncryptedPinBlock: []byte(pin)}))
	if err != nil {
		// No answer: the money may or may not have moved. The balance read next says which.
		return LiteBalance{}, fmt.Errorf("the bank did not answer; check your Lite balance before trying again: %w", err)
	}
	out := LiteBalance{Payer: payer, Enabled: true, MaxBalance: LiteMaxBalance, MaxPayment: LiteMaxPayment,
		Code: short(r.Msg.GetCode().String(), "RESPONSE_CODE_"), Balance: r.Msg.GetBalance().GetMinorUnits()}
	return out, nil
}

// WithdrawLite moves the payer's Lite balance back to their account. No PIN and no device:
// money going back to the payer's own account can only protect them.
func (a *App) WithdrawLite(ctx context.Context, payer string) (LiteBalance, error) {
	if err := checkPayer(payer); err != nil {
		return LiteBalance{}, err
	}
	h, err := a.liteHeader(payer)
	if err != nil {
		return LiteBalance{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	if _, err := a.switchc.WithdrawLite(cctx, connect.NewRequest(&openupiv1.WithdrawLiteRequest{Header: h, PayerVpa: payer})); err != nil {
		return LiteBalance{}, fmt.Errorf("the bank did not answer; check your Lite balance: %w", err)
	}
	return a.GetLite(ctx, payer)
}

func (a *App) liteRoutes(mux *http.ServeMux) {
	answer := func(w http.ResponseWriter, b LiteBalance, err error) {
		switch {
		case errors.Is(err, ErrInvalid):
			writeJSON(w, 400, map[string]string{"error": err.Error()})
		case err != nil:
			writeJSON(w, 502, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, 200, b)
		}
	}
	mux.HandleFunc("GET /api/lite", func(w http.ResponseWriter, r *http.Request) {
		b, err := a.GetLite(r.Context(), r.URL.Query().Get("payer"))
		answer(w, b, err)
	})
	mux.HandleFunc("POST /api/lite/topup", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Payer, Amount, PIN string }
		if !readBody(w, r, &in) {
			return
		}
		b, err := a.TopUpLite(r.Context(), in.Payer, in.Amount, in.PIN)
		answer(w, b, err)
	})
	mux.HandleFunc("POST /api/lite/withdraw", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Payer string }
		if !readBody(w, r, &in) {
			return
		}
		b, err := a.WithdrawLite(r.Context(), in.Payer)
		answer(w, b, err)
	})
}
