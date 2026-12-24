package app

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The exact interleaving, not a lucky one: the customer's payment has passed its first status check
// (the order is CREATED) when the shop cancels. The payment must find the order cancelled when it
// records its attempt, and must never reach the switch (a.switchc is nil here, so reaching it panics).
func TestAPaymentThatPassedItsCheckBeforeACancelIsRefused(t *testing.T) {
	m := Merchant{ID: "m1", Name: "Shop", VPA: "shop@beta"}
	a := New(Config{ID: "psp", Cell: 1, Timeout: time.Second, Gateway: GatewayConfig{PublicURL: "https://pay.example", Merchants: []Merchant{m}}}, nil, nil)
	o, err := a.CreateOrder(m, OrderInput{OrderID: "A1", Amount: "10.00"})
	if err != nil {
		t.Fatal(err)
	}
	cancelled := false
	a.beforeAttempt = func() {
		if _, err := a.CancelOrder(m, o.ID); err != nil {
			t.Errorf("the cancel must succeed: %v", err)
		}
		cancelled = true
	}
	_, err = a.CheckoutPay(context.Background(), o.ID, Input{From: "alice@alpha", PIN: "1234"})
	if !cancelled {
		t.Fatal("the seam did not run")
	}
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("want a conflict, got %v", err)
	}
	got, _ := a.GetOrder(o.ID)
	if got.Status != "CANCELLED" || len(got.Attempts) != 0 {
		t.Errorf("the order must stay CANCELLED with no attempt: %s, %d attempts", got.Status, len(got.Attempts))
	}
}
