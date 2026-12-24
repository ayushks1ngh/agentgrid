package app_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/app"
)

// openStream opens the test webhook stream and returns its events as they come.
func openStream(t *testing.T, g *gw, tk string) <-chan app.StreamEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", g.ts.URL+"/gw/v1/webhooks/stream", nil)
	req.Header.Set("Authorization", "Bearer "+tk)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	out := make(chan app.StreamEvent, 16)
	ready := make(chan struct{})
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		first := true
		for sc.Scan() {
			line := sc.Text()
			if first && strings.HasPrefix(line, ":") {
				first = false
				close(ready)
			}
			if d, ok := strings.CutPrefix(line, "data: "); ok {
				var e app.StreamEvent
				if json.Unmarshal([]byte(d), &e) == nil {
					out <- e
				}
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream never said it was listening")
	}
	return out
}

func TestTheStreamCarriesSignedTestWebhooks(t *testing.T) {
	g := newGW(t, false, paidReply)
	tk := testKey(t, g)
	events := openStream(t, g, tk)
	id := testOrder(t, g, tk, "L1")
	g.do(t, "POST", "/gw/v1/public/orders/"+id+"/pay", "", `{"from":"success@sandbox","pin":"1234"}`)
	select {
	case e := <-events:
		if e.Event != "order.paid" || !strings.Contains(e.Body, id) || e.DeliveryID == "" {
			t.Fatalf("event: %+v", e)
		}
		if _, v2 := app.Sign("whsec", e.Timestamp, []byte(e.Body)); v2 != e.Signature {
			t.Fatalf("the stream's signature does not verify: %s vs %s", e.Signature, v2)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event on the stream")
	}
}

func TestTheStreamIsForTestKeysAndTestOrdersOnly(t *testing.T) {
	g := newGW(t, false, paidReply)
	req, _ := http.NewRequest("GET", g.ts.URL+"/gw/v1/webhooks/stream", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("a live key's stream request did not get a refusal: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("a live key opened the stream: %d", resp.StatusCode)
	}
	if c, _ := g.do(t, "GET", "/gw/v1/webhooks/stream", "", ""); c != 401 {
		t.Fatalf("no key: %d", c)
	}
	tk := testKey(t, g)
	events := openStream(t, g, tk)
	_, b := g.do(t, "POST", "/gw/v1/orders", key, `{"orderId":"LIVE1","amount":"10.00"}`)
	g.do(t, "POST", "/gw/v1/public/orders/"+orderID(b)+"/pay", "", `{"from":"payer@alpha","pin":"1234"}`)
	g.a.GatewayTick(context.Background())
	select {
	case e := <-events:
		t.Fatalf("a live webhook reached the test stream: %+v", e)
	case <-time.After(300 * time.Millisecond):
	}
}
