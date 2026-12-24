package orchestrator

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Limits bound the payments a switch works on at once (ADR-107). Past what a
// cell can carry, taking more work makes every payment slower and finishes
// fewer of them, so new payments are refused while the rest complete. Only a
// payment that has not started is ever refused: nothing after the debit is.
// A zero value turns that limit off.
type Limits struct {
	// InFlight is the most payments in progress in this process. Past it Pay
	// returns ErrBusy and records nothing.
	InFlight int
	// Wait is how long a payment may wait for a place before that, so that a
	// short burst is slowed a little and not refused.
	Wait time.Duration
	// PerBank is the most payments in progress that involve one bank, so that a
	// slow bank cannot use up InFlight. Past it a payment is declined with
	// BANK_UNAVAILABLE before any money moves.
	PerBank int
	// BankFailures is how many calls in a row a bank may leave unanswered before
	// new payments that involve it are declined, for BankCooldown. After that one
	// payment at a time tries it, until it answers.
	BankFailures int
	BankCooldown time.Duration
}

// Why a payment was refused before it started; also metric labels.
const (
	refusedBusy     = "busy"
	refusedBankBusy = "bank_busy"
	refusedBankDown = "bank_down"
)

type admission struct {
	lim Limits
	now func() time.Time
	// places holds one value for each payment in progress; nil when InFlight is off.
	places chan struct{}
	total  atomic.Int64
	mu     sync.Mutex
	banks  map[string]*bankLoad
}

type bankLoad struct {
	inFlight int
	misses   int       // calls in a row with no answer
	retryAt  time.Time // while misses is at the limit: when to try the bank again
	trying   bool      // one payment is finding out whether the bank is back
}

func newAdmission(lim Limits, now func() time.Time) *admission {
	a := &admission{lim: lim, now: now, banks: map[string]*bankLoad{}}
	if lim.InFlight > 0 {
		a.places = make(chan struct{}, lim.InFlight)
	}
	return a
}

// enter takes a place for one payment, waiting up to Limits.Wait for one, and
// reports whether there was one.
func (a *admission) enter(ctx context.Context) bool {
	if a.places != nil {
		select {
		case a.places <- struct{}{}:
		default:
			if a.lim.Wait <= 0 {
				return false
			}
			t := time.NewTimer(a.lim.Wait)
			defer t.Stop()
			select {
			case a.places <- struct{}{}:
			case <-t.C:
				return false
			case <-ctx.Done():
				return false
			}
		}
	}
	a.total.Add(1)
	return true
}

func (a *admission) leave() {
	a.total.Add(-1)
	if a.places != nil {
		<-a.places
	}
}

func (a *admission) bank(id string) *bankLoad {
	b := a.banks[id]
	if b == nil {
		b = &bankLoad{}
		a.banks[id] = b
	}
	return b
}

func (a *admission) down(b *bankLoad) bool {
	return a.lim.BankFailures > 0 && b.misses >= a.lim.BankFailures
}

// useBanks takes a place at both banks, or at neither and says why. try holds
// the banks this payment is the first to try after a run of missed answers.
// release must be called when the payment ends.
func (a *admission) useBanks(payer, payee string) (release func(), try map[string]bool, refused string) {
	ids := []string{payer}
	if payee != payer {
		ids = append(ids, payee)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range ids {
		b := a.bank(id)
		if a.down(b) && (b.trying || a.now().Before(b.retryAt)) {
			return nil, nil, refusedBankDown
		}
		if a.lim.PerBank > 0 && b.inFlight >= a.lim.PerBank {
			return nil, nil, refusedBankBusy
		}
	}
	try = map[string]bool{}
	for _, id := range ids {
		b := a.bank(id)
		b.inFlight++
		if a.down(b) {
			b.trying, try[id] = true, true
		}
	}
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, id := range ids {
			b := a.bank(id)
			b.inFlight--
			if try[id] {
				b.trying = false // it may have ended without reaching the bank; let another try
			}
		}
	}, try, ""
}

// heard records whether a bank answered a call. Recovery's calls count too, so
// a bank that is back is noticed by whichever reaches it first.
func (a *admission) heard(id string, answered bool) {
	if a.lim.BankFailures <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	b := a.bank(id)
	if answered {
		b.misses = 0
		return
	}
	b.misses++
	if a.down(b) {
		b.retryAt = a.now().Add(a.lim.BankCooldown)
	}
}

// banksDown lists the banks new payments are being declined for.
func (a *admission) banksDown() (out []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, b := range a.banks {
		if a.down(b) {
			out = append(out, id)
		}
	}
	return out
}
