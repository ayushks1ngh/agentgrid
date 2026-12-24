package reconciliation

import (
	"context"
	"sort"
	"sync"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"google.golang.org/protobuf/proto"
)

// View is the switch's latest known state of one transaction, rebuilt from events.
type View struct {
	TxnID       string
	State       openupiv1.TxnState
	Seq         int64
	Amount      int64
	Remitter    string
	Beneficiary string
	PSP         string
	Agent       string // the AI agent that asked for it, from its reserve (ADR-093)
	UpdatedAt   time.Time
}

// Step is one state change of a transaction, as the switch published it.
type Step struct {
	Seq     int64
	From    string
	To      string
	Trigger string
	Code    string
	At      time.Time
}

// maxSteps bounds the history kept per transaction; a payment has a handful.
const maxSteps = 64

// Projection folds txn.events into the latest View per transaction, and keeps
// each transaction's steps in order.
type Projection struct {
	mu    sync.Mutex
	m     map[string]View
	steps map[string][]Step
	store EventStore // nil keeps the projection in memory only
}

// EventStore keeps the events a Projection was built from, so it can be built again.
type EventStore interface {
	Append(ctx context.Context, ev *openupiv1.TxnEvent) error
	Each(ctx context.Context, fn func(*openupiv1.TxnEvent)) error
}

// Restore rebuilds the projection from st and keeps every later event there.
// Call it before consuming.
func (p *Projection) Restore(ctx context.Context, st EventStore) error {
	if err := st.Each(ctx, p.fold); err != nil {
		return err
	}
	p.store = st
	return nil
}

func NewProjection() *Projection {
	return &Projection{m: map[string]View{}, steps: map[string][]Step{}}
}

// Steps returns a transaction's state changes in seq order.
func (p *Projection) Steps(id string) []Step {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Step(nil), p.steps[id]...)
}

func (p *Projection) addStep(ev *openupiv1.TxnEvent) {
	cur := p.steps[ev.TxnId]
	for _, s := range cur {
		if s.Seq == ev.Seq {
			return
		}
	}
	if len(cur) >= maxSteps {
		return
	}
	cur = append(cur, Step{ev.Seq, ev.From.String(), ev.To.String(), ev.Trigger, ev.Code.String(), ev.At.AsTime()})
	sort.Slice(cur, func(i, j int) bool { return cur[i].Seq < cur[j].Seq })
	p.steps[ev.TxnId] = cur
}

// Handle consumes a txn.events message. Duplicates and out-of-order events are
// harmless: only an event with a higher seq replaces the view. With a store, an
// event that cannot be stored is an error, so it is delivered again.
func (p *Projection) Handle(ctx context.Context, m eventbus.Message) error {
	var ev openupiv1.TxnEvent
	if err := proto.Unmarshal(m.Value, &ev); err != nil {
		return nil
	}
	if p.store != nil {
		if err := p.store.Append(ctx, &ev); err != nil {
			return err
		}
	}
	p.fold(&ev)
	return nil
}

func (p *Projection) fold(ev *openupiv1.TxnEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addStep(ev)
	if old, ok := p.m[ev.TxnId]; ok && old.Seq >= ev.Seq {
		return
	}
	p.m[ev.TxnId] = View{
		TxnID: ev.TxnId, State: ev.To, Seq: ev.Seq, Amount: ev.Amount.GetMinorUnits(),
		Remitter: ev.RemitterBank, Beneficiary: ev.BeneficiaryBank, PSP: ev.PspId, Agent: ev.AgentId, UpdatedAt: ev.At.AsTime(),
	}
}

// Get returns one view.
func (p *Projection) Get(id string) (View, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.m[id]
	return v, ok
}

// States counts the transactions in each state.
func (p *Projection) States() map[openupiv1.TxnState]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[openupiv1.TxnState]int{}
	for _, v := range p.m {
		out[v.State]++
	}
	return out
}

// Between returns views last updated in [from, to), ordered by id.
func (p *Projection) Between(from, to time.Time) []View {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []View
	for _, v := range p.m {
		if !v.UpdatedAt.Before(from) && v.UpdatedAt.Before(to) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TxnID < out[j].TxnID })
	return out
}
