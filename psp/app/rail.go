package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

// Rails (ADR-069). A rail is a way money moves: UPI here, SEPA Instant or Pix elsewhere.
// The gateway's order, checkout, attempt and webhook logic is the same for every rail; a
// rail only starts a payment and says where it stands.
//
// UPI is the first rail, and its adapter is the switch client the PSP already has (a port
// since Phase 1): its pay path, with transaction ids, debit-before-credit and DEEMED, is
// not rewritten here. Other rails implement Rail.

// Rail moves money from a payer to a shop in some currencies.
type Rail interface {
	Name() string
	// Takes says whether this rail pays currency, in test or live mode. A rail that has
	// no licence behind it takes test mode only.
	Takes(currency string, test bool) bool
	// Pay starts a payment. It must be idempotent on p.Ref: asked again with the same ref,
	// it reports the same payment and never makes a second.
	Pay(ctx context.Context, p RailPayment) (RailState, error)
	// Status reports a payment started with Pay.
	Status(ctx context.Context, ref string) (RailState, error)
	// Form says what checkout asks the payer for: "upi" (address and PIN) or "iban".
	Form() string
}

// RailPayment is one payment a rail is asked to make.
type RailPayment struct {
	Ref      string // the gateway's id for this attempt; the rail's idempotency key
	From     string // the payer: a UPI address, an IBAN, a Pix key
	To       string // the shop on this rail
	Currency string
	Amount   int64 // minor units
}

// RailState is where a payment stands: SUCCESS, FAILED or PENDING. A rail that cannot
// tell says PENDING, never FAILED: a lost answer is not a failure (DEEMED).
type RailState struct {
	State   string
	Message string
}

// railFor names the rail that takes currency in this mode, or "".
func (a *App) railFor(currency string, test bool) string {
	if currencyOf(currency) == "INR" {
		return "upi"
	}
	for _, r := range a.rails {
		if r.Takes(currencyOf(currency), test) {
			return r.Name()
		}
	}
	return ""
}

func (a *App) rail(name string) Rail {
	for _, r := range a.rails {
		if r.Name() == name {
			return r
		}
	}
	return nil
}

// payByRail is CheckoutPay for an order on a rail other than UPI: the same checks have run;
// this records the attempt before asking the rail, as UPI does, so a crash in between leaves
// an attempt to look up, never money moved with no order for it.
func (a *App) payByRail(ctx context.Context, o *Order, m Merchant, r Rail, from string) (Order, error) {
	from = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(from), " ", ""))
	if r.Form() == "iban" && !validIBAN(from) {
		return Order{}, fmt.Errorf("%w: that is not a valid IBAN", ErrInvalid)
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return Order{}, err
	}
	ref := r.Name() + "_" + hex.EncodeToString(b)
	a.gmu.Lock()
	if o.Status == "CANCELLED" {
		cp := *o
		a.gmu.Unlock()
		return cp, fmt.Errorf("%w: this order can no longer be paid", ErrConflict)
	}
	for _, at := range o.Attempts {
		if at.State == "SUCCESS" || (at.State != stateAbandoned && !isFinal(at.State)) {
			cp := *o
			a.gmu.Unlock()
			return cp, fmt.Errorf("%w: this order is already paid or being confirmed", ErrConflict)
		}
	}
	o.Attempts = append(o.Attempts, Attempt{TxnID: ref, Rail: r.Name(), State: "PENDING", At: a.now(), Payer: from})
	if err := a.save(o); err != nil {
		o.Attempts = o.Attempts[:len(o.Attempts)-1]
		a.gmu.Unlock()
		return Order{}, fmt.Errorf("could not save the attempt: %w", err)
	}
	a.byTxn[ref] = o
	amount, cur := o.Amount, currencyOf(o.Currency)
	a.gmu.Unlock()
	st, err := r.Pay(ctx, RailPayment{Ref: ref, From: from, To: m.ID, Currency: cur, Amount: amount})
	if err != nil {
		st = RailState{State: "PENDING"} // no answer is not a failure; the tick asks again
	}
	a.setRailState(o, ref, st)
	a.syncOrder(o)
	a.gmu.Lock()
	defer a.gmu.Unlock()
	return *o, nil
}

func (a *App) setRailState(o *Order, ref string, st RailState) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	for i := range o.Attempts {
		at := &o.Attempts[i]
		if at.TxnID != ref || isFinal(at.State) {
			continue
		}
		switch st.State {
		case "SUCCESS", "FAILED":
			at.State = st.State // the order's message follows its status, as for UPI
			o.dirty = true
			a.saveLater(o)
		}
	}
}

// railTick asks rails about their pending payments.
func (a *App) railTick(ctx context.Context, o *Order, at Attempt) {
	r := a.rail(at.Rail)
	if r == nil || isFinal(at.State) {
		return
	}
	if st, err := r.Status(ctx, at.TxnID); err == nil {
		a.setRailState(o, at.TxnID, st)
	}
}

// orderCurrency is an order's currency, or "" if there is no such order.
func (a *App) orderCurrency(id string) string {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if o, ok := a.orders[id]; ok {
		return currencyOf(o.Currency)
	}
	return ""
}

// ValidIBAN is validIBAN for tests and callers outside the package.
func ValidIBAN(s string) bool { return validIBAN(s) }

// validIBAN checks an IBAN's shape and its mod-97 check digits (ISO 13616).
func validIBAN(s string) bool {
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	for i, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') || i < 2 && !(r >= 'A' && r <= 'Z') || i >= 2 && i < 4 && !(r >= '0' && r <= '9') {
			return false
		}
	}
	var digits strings.Builder
	for _, r := range s[4:] + s[:4] {
		if r >= 'A' && r <= 'Z' {
			fmt.Fprintf(&digits, "%d", r-'A'+10)
		} else {
			digits.WriteRune(r)
		}
	}
	n, ok := new(big.Int).SetString(digits.String(), 10)
	return ok && new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}

// SEPASandbox is a simulated SEPA Instant Credit Transfer rail for EUR, test mode only
// (ADR-069). Live SEPA needs a licensed payment institution and a scheme participant;
// none is here, so live mode never takes it. Outcomes, by the payer's IBAN:
//
//	DE02120300000000202051  declined: insufficient funds
//	NL91ABNA0417164300      slow: pending, then paid after 10 s
//	any other valid IBAN    paid at once (SEPA Instant settles in seconds)
type SEPASandbox struct {
	Now  func() time.Time
	mu   sync.Mutex
	pays map[string]sandboxPay
}

type sandboxPay struct {
	st    RailState
	ready time.Time
}

func (s *SEPASandbox) Name() string { return "sepa_sandbox" }
func (s *SEPASandbox) Form() string { return "iban" }
func (s *SEPASandbox) Takes(currency string, test bool) bool {
	return test && currency == "EUR"
}

func (s *SEPASandbox) Pay(_ context.Context, p RailPayment) (RailState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pays == nil {
		s.pays = map[string]sandboxPay{}
	}
	if got, ok := s.pays[p.Ref]; ok { // idempotent on the ref
		return s.stateLocked(got), nil
	}
	now := s.Now()
	sp := sandboxPay{st: RailState{State: "SUCCESS"}, ready: now}
	switch p.From {
	case "DE02120300000000202051":
		sp.st = RailState{State: "FAILED", Message: "The payer's bank declined: insufficient funds."}
	case "NL91ABNA0417164300":
		sp.ready = now.Add(10 * time.Second)
	}
	s.pays[p.Ref] = sp
	return s.stateLocked(sp), nil
}

func (s *SEPASandbox) Status(_ context.Context, ref string) (RailState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, ok := s.pays[ref]
	if !ok {
		return RailState{State: "PENDING"}, nil // unknown here (a restart): not a failure
	}
	return s.stateLocked(sp), nil
}

func (s *SEPASandbox) stateLocked(sp sandboxPay) RailState {
	if s.Now().Before(sp.ready) {
		return RailState{State: "PENDING"}
	}
	return sp.st
}
