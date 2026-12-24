package app_test

import (
	"strings"
	"testing"
)

// Every field an order gained after the store was written must survive a restart. Before
// this test, a restart turned test orders into live ones and euro orders into rupees.
func TestARestartKeepsWhatKindOfOrderItIs(t *testing.T) {
	g, _ := newKeyed(t)
	tk := testKey(t, g)
	tid := testOrder(t, g, tk, "T1")
	_, b := g.do(t, "POST", "/gw/v1/orders", tk, `{"orderId":"E1","amount":"12.50","currency":"EUR"}`)
	eid := orderID(b)
	g.start(t) // a new process, reading the store
	if _, b := g.do(t, "GET", "/gw/v1/orders/"+tid, tk, ""); !strings.Contains(b, `"test":true`) {
		t.Fatalf("a test order came back as live: %s", b)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/orders/"+tid, key, ""); c != 404 {
		t.Fatalf("after a restart the live key reads a test order: %d", c)
	}
	if _, b := g.do(t, "GET", "/gw/v1/orders/"+eid, tk, ""); !strings.Contains(b, `"currency":"EUR"`) || !strings.Contains(b, `"amount":"12.50"`) {
		t.Fatalf("a euro order came back as: %s", b)
	}
	if _, b := g.do(t, "POST", "/gw/v1/public/orders/"+tid+"/pay", "", `{"from":"success@sandbox","pin":"1234"}`); !strings.Contains(b, `"status":"PAID"`) {
		t.Fatalf("paying the test order after a restart: %s", b)
	}
	if len(g.sw.seen) != 0 {
		t.Fatal("after a restart a test order reached the real switch")
	}
}
