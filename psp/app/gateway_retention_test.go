package app

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A shop's settled orders are its financial record: no number of new orders, from any
// shop, may delete them from the store (ADR-105).
func TestSettledOrdersAreNeverDeletedFromTheStore(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryOrderStore()
	const n = maxOrders + 500
	for i := range n {
		if err := st.Save(ctx, OrderRecord{ID: fmt.Sprintf("o%d", i), MerchantID: "a", OrderID: fmt.Sprintf("r%d", i), Amount: 100, Status: "PAID", EverPaid: true,
			CreatedAt: time.Unix(int64(i), 0), Attempts: []Attempt{{TxnID: fmt.Sprintf("t%d", i), State: "SUCCESS"}}}); err != nil {
			t.Fatal(err)
		}
	}
	a := New(Config{ID: "p", Gateway: GatewayConfig{Store: st}}, nil, nil)
	if err := a.LoadOrders(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if _, err := a.CreateOrder(Merchant{ID: "b", Name: "B", VPA: "b@beta"}, OrderInput{OrderID: fmt.Sprintf("new%d", i), Amount: "10"}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := st.Load(ctx)
	if len(all) != n+5 || len(a.orders) != n+5 {
		t.Fatalf("stored %d and in memory %d orders, want %d", len(all), len(a.orders), n+5)
	}
	if o := a.byTxn["t0"]; o == nil || o.ID != "o0" {
		t.Fatal("after a restart, a payment's order must be found by its transaction id")
	}
}

// Without a store the cap still bounds memory, and a trimmed test order leaves nothing behind.
func TestWithoutAStoreTheOldestSettledOrderMakesRoom(t *testing.T) {
	a := New(Config{ID: "p"}, nil, nil)
	for i := range maxOrders {
		o := &Order{ID: fmt.Sprintf("o%d", i), MerchantID: "a", OrderID: fmt.Sprintf("r%d", i), Test: true, Status: "PAID", CreatedAt: time.Unix(int64(i), 0), Attempts: []Attempt{{TxnID: fmt.Sprintf("t%d", i), State: "SUCCESS"}}}
		a.orders[o.ID], a.byRef[refKey("a", true, o.OrderID)], a.byTxn[o.Attempts[0].TxnID] = o, o.ID, o
	}
	a.trimOrders()
	if len(a.orders) != maxOrders-1 || len(a.byRef) != maxOrders-1 || len(a.byTxn) != maxOrders-1 {
		t.Fatalf("orders %d, refs %d, payments %d; want %d each", len(a.orders), len(a.byRef), len(a.byTxn), maxOrders-1)
	}
}
