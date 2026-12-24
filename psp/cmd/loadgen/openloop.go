package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
)

// sleepFn waits until the next arrival is due. Tests replace it to simulate a
// generator that cannot keep to its schedule.
var sleepFn = time.Sleep

// payClient is the part of the switch client the generator uses.
type payClient interface {
	Pay(context.Context, *connect.Request[openupiv1.PayRequest]) (*connect.Response[openupiv1.PayResponse], error)
}

// openResult is one open-loop step: a fixed arrival rate held for a while.
type openResult struct {
	offered     float64 // arrivals per second the step asked for
	sent        int64   // requests actually started
	shed        int64   // arrivals not started because too many were already in flight
	paid        int64
	declined    int64
	failed      int64
	deemed      int64
	busy        int64 // refused before it started: nothing was recorded, no money moved (ADR-107)
	errs        int64 // no answer: timeout or connection error
	lat         []time.Duration
	took        time.Duration
	maxInflight int64
	maxLag      time.Duration // how far behind schedule the generator itself ever ran
}

// runOpen sends payments at a fixed arrival rate for dur, whatever the switch
// does. Each request is timed from the moment it was due to start, not the
// moment it was sent: if the system falls behind, that wait is part of the
// latency, which is what a user would feel. A closed loop hides it, because it
// quietly stops sending while it waits (coordinated omission).
//
// At most maxInflight requests are outstanding; an arrival beyond that is shed
// and counted, so a collapsed system cannot make the generator exhaust memory.
func runOpen(client payClient, cell txnid.Cell, rate float64, accounts int, minor int64, dur, timeout time.Duration, maxInflight int64) openResult {
	res := openResult{offered: rate}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		inflight atomic.Int64
	)
	interval := time.Duration(float64(time.Second) / rate)
	start := time.Now()
	for n := int64(0); ; n++ {
		due := start.Add(time.Duration(n) * interval)
		if due.Sub(start) >= dur {
			break
		}
		if wait := time.Until(due); wait > 0 {
			sleepFn(wait)
		} else if lag := -wait; lag > res.maxLag {
			res.maxLag = lag
		}
		if inflight.Load() >= maxInflight {
			res.shed++
			continue
		}
		cur := inflight.Add(1)
		if cur > res.maxInflight {
			res.maxInflight = cur
		}
		res.sent++
		wg.Add(1)
		go func(due time.Time) {
			defer wg.Done()
			defer inflight.Add(-1)
			state, err := payOnce(client, cell, accounts, minor, timeout)
			l := time.Since(due)
			mu.Lock()
			defer mu.Unlock()
			if connect.CodeOf(err) != connect.CodeResourceExhausted { // a refusal is quick; it must not flatter the waits
				res.lat = append(res.lat, l)
			}
			switch {
			case connect.CodeOf(err) == connect.CodeResourceExhausted:
				res.busy++
			case err != nil:
				res.errs++
			case state == openupiv1.TxnState_TXN_STATE_SUCCESS:
				res.paid++
			case state == openupiv1.TxnState_TXN_STATE_DECLINED:
				res.declined++
			case state == openupiv1.TxnState_TXN_STATE_DEEMED:
				res.deemed++
			default:
				res.failed++
			}
		}(due)
	}
	wg.Wait()
	res.took = time.Since(start)
	return res
}

func payOnce(client payClient, cell txnid.Cell, accounts int, minor int64, timeout time.Duration) (openupiv1.TxnState, error) {
	id, err := txnid.New(cell, time.Now(), rand.Reader)
	if err != nil {
		return 0, err
	}
	i, _ := rand.Int(rand.Reader, big.NewInt(int64(accounts)))
	j, _ := rand.Int(rand.Reader, big.NewInt(int64(accounts)))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.Pay(ctx, connect.NewRequest(&openupiv1.PayRequest{
		Header:            &openupiv1.Header{ApiVersion: "v1", TxnId: id.String(), MsgId: "m1", ParticipantId: participant},
		PayerVpa:          fmt.Sprintf("u%04d@alpha", i.Int64()+1),
		PayeeVpa:          fmt.Sprintf("v%04d@beta", j.Int64()+1),
		Amount:            &openupiv1.Amount{MinorUnits: minor, Currency: "INR"},
		EncryptedPinBlock: []byte("1234"),
	}))
	if err != nil {
		return 0, err
	}
	return resp.Msg.State, nil
}

func (r openResult) pct(p float64) time.Duration {
	if len(r.lat) == 0 {
		return 0
	}
	l := append([]time.Duration(nil), r.lat...)
	sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	return l[int(float64(len(l)-1)*p)]
}

// done is how many requests got a definite answer.
func (r openResult) done() int64 { return r.paid + r.declined + r.failed + r.deemed }

func openHeader() string {
	return fmt.Sprintf("%-8s %8s %7s %8s %8s %6s %6s %7s %7s %8s %8s %8s %8s %8s", "offered", "answered", "shed", "paid", "declined", "failed", "deemed", "busy", "errors", "ans/s", "p50", "p95", "p99", "max")
}

func (r openResult) line() string {
	return fmt.Sprintf("%-8.0f %8d %7d %8d %8d %6d %6d %7d %7d %8.1f %8s %8s %8s %8s", r.offered, r.done(), r.shed, r.paid, r.declined, r.failed, r.deemed, r.busy, r.errs,
		float64(r.done())/r.took.Seconds(), ms(r.pct(0.50)), ms(r.pct(0.95)), ms(r.pct(0.99)), ms(r.pct(1)))
}

// keptUp reports whether the system handled the offered rate: nearly every
// arrival was answered, nothing was shed, and the median wait stayed small.
func (r openResult) keptUp(p50Limit time.Duration) bool {
	return r.shed == 0 && float64(r.done()) >= 0.98*float64(r.sent) && float64(r.sent) >= 0.98*r.offered*r.took.Seconds() && r.pct(0.50) <= p50Limit
}
