package app

import (
	"context"
	"sync"
	"testing"
	"time"
)

// Two people open a new link at the same instant: both read "no order yet" before either has
// made one. The order's reference is derived from the link, so both end up with the same order;
// a random reference would give each their own, and the shop two orders for one link.
func TestTwoOpenersWhoBothSawNoOrderGetTheSameOrder(t *testing.T) {
	st := NewMemoryOrderStore()
	m := Merchant{ID: "m1", Name: "Shop", VPA: "shop@beta"}
	a := New(Config{ID: "psp", Cell: 1, Timeout: time.Second, Gateway: GatewayConfig{Store: st, PublicURL: "https://pay.example", Merchants: []Merchant{m}}}, nil, nil)
	v, err := a.CreateLink(m, LinkInput{LinkID: "L1", Amount: "10.00"})
	if err != nil {
		t.Fatal(err)
	}
	id := v["id"].(string)

	var snaps sync.WaitGroup
	snaps.Add(2)
	a.afterLinkSnap = func() { snaps.Done(); snaps.Wait() } // both have read the link before either goes on

	var wg sync.WaitGroup
	got := make([]string, 2)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, _, err := a.OpenLink(context.Background(), id)
			if err != nil {
				t.Error(err)
			}
			got[i] = o
		}()
	}
	wg.Wait()
	if got[0] == "" || got[0] != got[1] {
		t.Fatalf("two openers got different orders: %q and %q", got[0], got[1])
	}
	if n := len(a.ListOrders(m, "", 0)); n != 1 {
		t.Fatalf("%d orders for one link", n)
	}
	a.gmu.Lock()
	n := len(a.links[id].Orders)
	a.gmu.Unlock()
	if n != 1 {
		t.Fatalf("the link lists %d orders", n)
	}
}
