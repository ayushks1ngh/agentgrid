package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// The test webhook stream (ADR-062). A developer's laptop is not reachable from the
// gateway, so `agentgrid listen` opens GET /gw/v1/webhooks/stream with a test key and
// gets every test-mode webhook as it is made, signed exactly as the gateway signs it,
// and forwards it to their local server. Live webhooks never go to the stream.

// StreamEvent is one webhook as the stream carries it.
type StreamEvent struct {
	Event      string `json:"event"`
	DeliveryID string `json:"deliveryId"`
	Timestamp  string `json:"timestamp"`
	Signature  string `json:"signature"` // X-Gateway-Signature-V2
	Body       string `json:"body"`      // the raw body; forward these bytes unchanged
}

type hookStreams struct {
	mu   sync.Mutex
	subs map[string]map[chan StreamEvent]bool // by merchant id
}

func (h *hookStreams) subscribe(mid string) chan StreamEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = map[string]map[chan StreamEvent]bool{}
	}
	if h.subs[mid] == nil {
		h.subs[mid] = map[chan StreamEvent]bool{}
	}
	c := make(chan StreamEvent, 64)
	h.subs[mid][c] = true
	return c
}

func (h *hookStreams) unsubscribe(mid string, c chan StreamEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs[mid], c)
}

func (h *hookStreams) publish(mid string, e StreamEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.subs[mid] {
		select {
		case c <- e:
		default: // a listener that does not keep up misses events rather than holding up the gateway
		}
	}
}

// streamHook sends a test order's webhook to any listener. Caller may hold gmu.
func (a *App) streamHook(o *Order, event, id string, body []byte) {
	if !o.Test {
		return
	}
	m, ok := a.merchant(o.MerchantID)
	if !ok {
		return
	}
	ts := strconv.FormatInt(a.now().Unix(), 10)
	_, v2 := Sign(m.WebhookSecret, ts, body)
	a.streams.publish(m.ID, StreamEvent{Event: event, DeliveryID: id, Timestamp: ts, Signature: v2, Body: string(body)})
}

func (a *App) streamRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/webhooks/stream", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		if m.Mode != "test" {
			writeJSON(w, 403, map[string]string{"error": "the webhook stream is for test keys only; live webhooks go to your webhook address", "code": "TEST_ONLY"})
			return
		}
		fl, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, 500, map[string]string{"error": "streaming is not supported here"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		c := a.streams.subscribe(m.ID)
		defer a.streams.unsubscribe(m.ID, c)
		fmt.Fprint(w, ": listening for test webhooks\n\n")
		fl.Flush()
		keep := time.NewTicker(15 * time.Second)
		defer keep.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-keep.C:
				fmt.Fprint(w, ": keep-alive\n\n")
				fl.Flush()
			case e := <-c:
				b, _ := json.Marshal(e)
				fmt.Fprintf(w, "event: webhook\ndata: %s\n\n", b)
				fl.Flush()
			}
		}
	})
}
