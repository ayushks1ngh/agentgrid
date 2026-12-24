// Package notify is the notification-hub: it tells each PSP when the state of
// one of its payments changes, retrying with backoff and dead-lettering what
// it cannot deliver.
package notify

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
)

// Deliverer sends one notification to a PSP.
type Deliverer interface {
	Deliver(ctx context.Context, psp string, n *openupiv1.NotifyStatusRequest) error
}

// Pending is a notification waiting for another try.
type Pending struct {
	TxnID, PSP string
	Seq        int64
	Req        *openupiv1.NotifyStatusRequest
	Attempts   int
	Next       time.Time
	LastErr    string
}

// Store keeps what waits for another try, so that a restart does not lose it. Each payment has
// at most one: a newer state replaces an older one, never the other way round.
type Store interface {
	Save(ctx context.Context, p Pending) error
	Delete(ctx context.Context, txnID string, seq int64) error
	Each(ctx context.Context, fn func(Pending)) error
}

// Config tunes delivery.
type Config struct {
	// MaxAttempts is the number of tries before a notification is dead-lettered.
	MaxAttempts int
	// BaseDelay is the wait after the first failure; it doubles each time.
	BaseDelay time.Duration
	// MaxDelay caps the wait.
	MaxDelay time.Duration
	// States lists the states worth telling a PSP about. Empty means the
	// outcomes: SUCCESS, DECLINED, FAILED, DEEMED and REVERSED.
	States []openupiv1.TxnState
	// ParticipantID is the sender id in the messages it sends. Empty means
	// "notification-hub"; with message signing on it is the back office's key's participant.
	ParticipantID string
}

type job struct {
	psp      string
	txn      string
	seq      int64
	req      *openupiv1.NotifyStatusRequest
	attempts int
	next     time.Time
	lastErr  string
	saved    bool // the store has it
}

// Dead is a notification that exhausted its attempts.
type Dead struct {
	PSP      string
	TxnID    string
	Seq      int64
	Attempts int
	LastErr  string
}

// Hub delivers notifications.
type Hub struct {
	cfg     Config
	deliver Deliverer
	bus     eventbus.Publisher
	now     func() time.Time
	states  map[openupiv1.TxnState]bool
	store   Store // nil keeps retries in memory only

	mu        sync.Mutex
	delivered map[string]int64 // txn id → highest seq delivered
	queued    map[string]*job  // txn id → the one pending notification
	dead      []Dead
	replaced  map[string]bool // txn id → the store holds an older state of it
}

func New(cfg Config, d Deliverer, bus eventbus.Publisher, now func() time.Time) *Hub {
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 6
	}
	if cfg.BaseDelay == 0 {
		cfg.BaseDelay = 2 * time.Second
	}
	if cfg.MaxDelay == 0 {
		cfg.MaxDelay = 5 * time.Minute
	}
	if cfg.States == nil {
		cfg.States = []openupiv1.TxnState{
			openupiv1.TxnState_TXN_STATE_SUCCESS, openupiv1.TxnState_TXN_STATE_DECLINED, openupiv1.TxnState_TXN_STATE_FAILED,
			openupiv1.TxnState_TXN_STATE_DEEMED, openupiv1.TxnState_TXN_STATE_REVERSED,
		}
	}
	if now == nil {
		now = time.Now
	}
	h := &Hub{cfg: cfg, deliver: d, bus: bus, now: now, states: map[openupiv1.TxnState]bool{},
		delivered: map[string]int64{}, queued: map[string]*job{}, replaced: map[string]bool{}}
	for _, s := range cfg.States {
		h.states[s] = true
	}
	return h
}

// Restore takes up the retries kept in st and keeps later ones there. Call it before consuming.
func (h *Hub) Restore(ctx context.Context, st Store) error {
	h.store = st
	return st.Each(ctx, func(p Pending) {
		h.queued[p.TxnID] = &job{psp: p.PSP, txn: p.TxnID, seq: p.Seq, req: p.Req, attempts: p.Attempts, next: p.Next, lastErr: p.LastErr, saved: true}
	})
}

// save keeps j's current state in the store, if there is one and j still waits.
func (h *Hub) save(ctx context.Context, j *job) error {
	if h.store == nil {
		return nil
	}
	h.mu.Lock()
	if h.queued[j.txn] != j {
		h.mu.Unlock()
		return nil
	}
	p := Pending{TxnID: j.txn, PSP: j.psp, Seq: j.seq, Req: j.req, Attempts: j.attempts, Next: j.next, LastErr: j.lastErr}
	h.mu.Unlock()
	if err := h.store.Save(ctx, p); err != nil {
		return fmt.Errorf("notify: keeping a retry: %w", err)
	}
	h.mu.Lock()
	j.saved = true
	h.mu.Unlock()
	return nil
}

func (h *Hub) participant() string {
	if h.cfg.ParticipantID != "" {
		return h.cfg.ParticipantID
	}
	return "notification-hub"
}

// HandleTxnEvent consumes a txn.events message and tries to deliver it at once. It returns an
// error, so that the message comes again, only while a retry it needs cannot be kept.
func (h *Hub) HandleTxnEvent(ctx context.Context, m eventbus.Message) error {
	var ev openupiv1.TxnEvent
	if err := proto.Unmarshal(m.Value, &ev); err != nil {
		return eventbus.Permanent(err)
	}
	if ev.PspId == "" || !h.states[ev.To] {
		return nil // an event nobody is to be told about
	}
	h.mu.Lock()
	if ev.Seq <= h.delivered[ev.TxnId] {
		h.mu.Unlock()
		return nil // already told the PSP this or something newer
	}
	if q := h.queued[ev.TxnId]; q != nil && q.seq >= ev.Seq {
		unsaved := !q.saved
		h.mu.Unlock()
		if unsaved {
			return h.save(ctx, q)
		}
		return nil
	}
	j := &job{
		psp: ev.PspId, txn: ev.TxnId, seq: ev.Seq, next: h.now(),
		req: &openupiv1.NotifyStatusRequest{
			Header: &openupiv1.Header{ApiVersion: "v1", TxnId: ev.TxnId, MsgId: fmt.Sprintf("notify-%d", ev.Seq), ParticipantId: h.participant()},
			State:  ev.To, Code: ev.Code, Seq: ev.Seq,
		},
	}
	if q := h.queued[ev.TxnId]; q != nil && q.saved {
		h.replaced[ev.TxnId] = true
	}
	h.queued[ev.TxnId] = j // a newer state replaces an older pending one
	h.mu.Unlock()
	if h.attempt(ctx, j) == outcomeRetry {
		return h.save(ctx, j)
	}
	return nil
}

// RunDue retries every notification whose wait is over. It returns how many
// were delivered, left for later, and dead-lettered.
func (h *Hub) RunDue(ctx context.Context) (delivered, retrying, dead int) {
	h.mu.Lock()
	var due []*job
	for _, j := range h.queued {
		if !h.now().Before(j.next) {
			due = append(due, j)
		}
	}
	h.mu.Unlock()
	sort.Slice(due, func(i, k int) bool { return due[i].txn < due[k].txn })
	for _, j := range due {
		switch h.attempt(ctx, j) {
		case outcomeDelivered:
			delivered++
		case outcomeRetry:
			retrying++
			_ = h.save(ctx, j) // if this fails the store still has the earlier try
		case outcomeDead:
			dead++
		}
	}
	return
}

type outcome int

const (
	outcomeDelivered outcome = iota
	outcomeRetry
	outcomeDead
	outcomeObsolete
)

func (h *Hub) attempt(ctx context.Context, j *job) outcome {
	out := h.send(ctx, j)
	if h.store != nil && (out == outcomeDelivered || out == outcomeDead) {
		h.mu.Lock()
		saved := j.saved || h.replaced[j.txn]
		delete(h.replaced, j.txn)
		h.mu.Unlock()
		if saved {
			// If this fails the PSP is told again after a restart; it ignores a state it has.
			_ = h.store.Delete(ctx, j.txn, j.seq)
		}
	}
	return out
}

func (h *Hub) send(ctx context.Context, j *job) outcome {
	h.mu.Lock()
	// A newer state may have replaced this one, or been delivered already.
	if cur := h.queued[j.txn]; cur != j || j.seq <= h.delivered[j.txn] {
		h.mu.Unlock()
		return outcomeObsolete
	}
	h.mu.Unlock()

	err := h.deliver.Deliver(ctx, j.psp, j.req)

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.queued[j.txn] != j {
		return outcomeObsolete // replaced while we were sending
	}
	if err == nil {
		delete(h.queued, j.txn)
		if j.seq > h.delivered[j.txn] {
			h.delivered[j.txn] = j.seq
		}
		return outcomeDelivered
	}
	j.attempts++
	j.lastErr = err.Error()
	if j.attempts >= h.cfg.MaxAttempts {
		delete(h.queued, j.txn)
		d := Dead{PSP: j.psp, TxnID: j.txn, Seq: j.seq, Attempts: j.attempts, LastErr: j.lastErr}
		h.dead = append(h.dead, d)
		if h.bus != nil {
			if val, e := proto.Marshal(j.req); e == nil {
				h.bus.Publish(ctx, eventbus.Message{Topic: eventbus.TopicNotifyDLQ, Key: j.txn, Value: val})
			}
		}
		return outcomeDead
	}
	delay := h.cfg.BaseDelay << (j.attempts - 1)
	if delay > h.cfg.MaxDelay || delay <= 0 {
		delay = h.cfg.MaxDelay
	}
	j.next = h.now().Add(delay)
	return outcomeRetry
}

// Pending returns how many notifications are waiting for a retry.
func (h *Hub) Pending() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.queued)
}

// DeadLetters returns what could not be delivered.
func (h *Hub) DeadLetters() []Dead {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Dead(nil), h.dead...)
}

// Run retries due notifications every interval until ctx ends.
func (h *Hub) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.RunDue(ctx)
		}
	}
}

// ConnectDeliverer calls each PSP's PspCallbackService over ConnectRPC.
type ConnectDeliverer struct {
	clients map[string]openupiv1connect.PspCallbackServiceClient
}

// NewConnectDeliverer takes psp id to base URL.
func NewConnectDeliverer(hc *http.Client, urls map[string]string) *ConnectDeliverer {
	c := map[string]openupiv1connect.PspCallbackServiceClient{}
	for id, u := range urls {
		c[id] = openupiv1connect.NewPspCallbackServiceClient(hc, u)
	}
	return &ConnectDeliverer{clients: c}
}

func (d *ConnectDeliverer) Deliver(ctx context.Context, psp string, n *openupiv1.NotifyStatusRequest) error {
	c, ok := d.clients[psp]
	if !ok {
		return fmt.Errorf("notify: no callback registered for PSP %q", psp)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := c.NotifyStatus(ctx, connect.NewRequest(n))
	return err
}
