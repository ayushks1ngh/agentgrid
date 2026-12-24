package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/eventbus"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Recovery starts background resolution of one stuck payment (ADR-020).
// workflow.Engine satisfies it. Starting is best effort and idempotent: a
// failure is not an error for the payment, because the sweeper still runs.
type Recovery interface {
	RecoverTxn(ctx context.Context, id string) error
}

// Attention is told about a payment a person has to look at.
type Attention interface {
	Attention(ctx context.Context, n AttentionNote) error
}

// AttentionNote says which payment, where it is stuck, and why.
type AttentionNote struct {
	TxnID  txnid.ID
	State  txnstate.State
	Reason string
	Cell   txnid.Cell
	At     time.Time
}

// SetRecovery makes the orchestrator start background recovery for payments
// that become uncertain or stuck. Without it the sweeper does that work alone.
func (o *Orchestrator) SetRecovery(r Recovery) { o.recovery = r }

// SetAttention makes the orchestrator report payments nobody can resolve.
func (o *Orchestrator) SetAttention(a Attention) { o.attention = a }

// track starts background recovery of id. It never fails the payment.
func (o *Orchestrator) track(ctx context.Context, id txnid.ID) {
	if o.recovery != nil {
		_ = o.recovery.RecoverTxn(ctx, id.String())
	}
}

// ResolveOnce is the handler a recovery process calls. It tries to move the
// payment forward once and says whether it is final. Banks that disagree are
// reported at once: waiting cannot change that.
func (o *Orchestrator) ResolveOnce(ctx context.Context, id string) (done bool, err error) {
	tid, err := txnid.Parse(id)
	if err != nil {
		return true, nil // not a payment of ours; nothing to do, ever
	}
	t, err := o.store.Get(ctx, tid)
	if err != nil {
		return false, err
	}
	if t.State.IsTerminal() {
		return true, nil
	}
	if err := o.Resume(ctx, tid); err != nil {
		if errors.Is(err, ErrInconsistent) {
			o.RaiseAttention(ctx, id, err.Error())
		}
		return false, err
	}
	t, err = o.store.Get(ctx, tid)
	if err != nil {
		return false, err
	}
	return t.State.IsTerminal(), nil
}

// RaiseAttention tells a person that a payment is stuck. It does nothing for a
// payment that has since finished. It is safe to call repeatedly.
func (o *Orchestrator) RaiseAttention(ctx context.Context, id, reason string) error {
	tid, err := txnid.Parse(id)
	if err != nil {
		return err
	}
	t, err := o.store.Get(ctx, tid)
	if err != nil || t.State.IsTerminal() || o.attention == nil {
		return err
	}
	return o.attention.Attention(ctx, AttentionNote{TxnID: tid, State: t.State, Reason: reason, Cell: o.cfg.Cell, At: o.now()})
}

// EventAttention publishes attention notes on the txn.attention topic.
type EventAttention struct{ Bus eventbus.Publisher }

func (a EventAttention) Attention(ctx context.Context, n AttentionNote) error {
	val, err := proto.Marshal(&openupiv1.TxnAttention{
		TxnId: n.TxnID.String(), State: protoState(n.State), Reason: n.Reason, At: timestamppb.New(n.At), Cell: uint32(n.Cell),
	})
	if err != nil {
		return err
	}
	return a.Bus.Publish(ctx, eventbus.WithTrace(ctx, eventbus.Message{Topic: eventbus.TopicTxnAttention, Key: n.TxnID.String(), Value: val}))
}

// giveUp raises attention for a payment the sweeper could not resolve, once per
// process, once it has been unresolved for GiveUpAfter.
func (o *Orchestrator) giveUp(ctx context.Context, t *Txn, cause error) {
	if o.attention == nil || o.now().Sub(t.UpdatedAt) < o.cfg.GiveUpAfter {
		return
	}
	if _, already := o.attended.LoadOrStore(t.ID.String(), true); already {
		return
	}
	reason := fmt.Sprintf("%s for %s", t.State, o.now().Sub(t.UpdatedAt).Round(time.Second))
	if cause != nil {
		reason += ": " + cause.Error()
	}
	if err := o.attention.Attention(ctx, AttentionNote{TxnID: t.ID, State: t.State, Reason: reason, Cell: o.cfg.Cell, At: o.now()}); err != nil {
		o.attended.Delete(t.ID.String()) // try again on the next sweep
	}
}

// ResumeStuckN is ResumeStuck that also reports how many payments it looked
// at, so a caller can tell whether there may be more. Payments are resolved
// concurrently (Config.ResumeConcurrency); each one is independent.
func (o *Orchestrator) ResumeStuckN(ctx context.Context, minAge time.Duration, limit int) (processed, moved int, err error) {
	ids, err := o.store.Stuck(ctx, resumable, o.now().Add(-minAge), limit)
	if err != nil {
		return 0, 0, err
	}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		movedN  atomic.Int64
		firstEr error
		work    = make(chan txnid.ID)
	)
	for w := 0; w < min(o.cfg.ResumeConcurrency, max(1, len(ids))); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range work {
				before, _ := o.store.Get(ctx, id)
				e := o.Resume(ctx, id)
				after, ge := o.store.Get(ctx, id)
				if ge == nil && before != nil && after.State != before.State {
					movedN.Add(1)
				}
				if e != nil {
					if ge == nil {
						o.giveUp(ctx, after, e)
					}
					mu.Lock()
					if firstEr == nil {
						firstEr = e
					}
					mu.Unlock()
				}
			}
		}()
	}
	for _, id := range ids {
		work <- id
	}
	close(work)
	wg.Wait()
	return len(ids), int(movedN.Load()), firstEr
}
