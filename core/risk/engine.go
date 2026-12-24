package risk

import (
	"context"
	"os"
	"path"
	"sync"
	"sync/atomic"
	"time"
)

// Outcome is what the rules decided.
type Outcome string

const (
	Allow         Outcome = "ALLOW"
	Declined      Outcome = "RISK_DECLINED"
	LimitExceeded Outcome = "LIMIT_EXCEEDED"
)

// Decision records which rule version and rule produced an outcome.
type Decision struct {
	Outcome Outcome
	Version int
	RuleID  string // empty when no rule matched
}

// Counter counts a payer's recent attempts, for velocity rules. The default
// keeps them in the process; a shared implementation (Postgres) lets several
// replicas see one count.
type Counter interface {
	// Record notes an attempt by payer at time at and returns the payer's
	// earlier attempts newer than at-keep, oldest first. It must be atomic per
	// payer, or two simultaneous attempts could both miss each other.
	Record(ctx context.Context, payer string, at time.Time, keep time.Duration) ([]time.Time, error)
}

// OnCounterError says what the engine does when the counter cannot answer.
type OnCounterError int

const (
	// DeclineOnCounterError refuses the payment (RISK_DECLINED, rule
	// "counter-unavailable"). It is the default: without the count, a velocity
	// limit cannot be promised.
	DeclineOnCounterError OnCounterError = iota
	// AllowOnCounterError carries on without the count: the amount and address
	// rules still apply, velocity rules cannot match.
	AllowOnCounterError
)

// Engine evaluates payments against a swappable RuleSet.
type Engine struct {
	rules   atomic.Pointer[RuleSet]
	now     func() time.Time
	counter Counter
	onError OnCounterError
	timeout time.Duration
}

// NewEngine starts with rs. A nil clock means time.Now.
func NewEngine(rs *RuleSet, now func() time.Time) *Engine {
	if now == nil {
		now = time.Now
	}
	e := &Engine{now: now, counter: NewMemoryCounter(), timeout: 250 * time.Millisecond}
	e.rules.Store(rs)
	return e
}

// WithCounter makes the engine count attempts in c instead of in the process.
// timeout bounds each count so a slow counter cannot hold up a payment; policy
// says what happens when it fails or times out.
func (e *Engine) WithCounter(c Counter, timeout time.Duration, policy OnCounterError) *Engine {
	e.counter, e.onError = c, policy
	if timeout > 0 {
		e.timeout = timeout
	}
	return e
}

// MaxWindow is the longest look-back any velocity rule in force uses.
func (e *Engine) MaxWindow() time.Duration { return e.rules.Load().maxWindow() }

// Now is the engine's clock.
func (e *Engine) Now() time.Time { return e.now() }

// Swap installs a new rule set. In-flight evaluations finish on the old one.
func (e *Engine) Swap(rs *RuleSet) { e.rules.Store(rs) }

// Version is the rule set version currently in force.
func (e *Engine) Version() int { return e.rules.Load().Version }

// Evaluate decides one payment attempt at time at and counts it towards the
// payer's velocity. Two checks are built in and cannot be switched off by
// data: a non-positive amount and paying yourself.
func (e *Engine) Evaluate(at time.Time, payer, payee string, amount int64) Decision {
	return e.Decide(context.Background(), at, payer, payee, amount)
}

// Decide is Evaluate with a context, which bounds a shared counter.
func (e *Engine) Decide(ctx context.Context, at time.Time, payer, payee string, amount int64) Decision {
	rs := e.rules.Load()
	if amount <= 0 || payer == payee {
		return Decision{Outcome: Declined, Version: rs.Version, RuleID: "builtin"}
	}
	var prior []time.Time
	if w := rs.maxWindow(); w > 0 { // no velocity rule, no count
		cctx, cancel := context.WithTimeout(ctx, e.timeout)
		var err error
		prior, err = e.counter.Record(cctx, payer, at, w)
		cancel()
		if err != nil && e.onError == DeclineOnCounterError {
			return Decision{Outcome: Declined, Version: rs.Version, RuleID: "counter-unavailable"}
		}
	}
	for _, r := range rs.Rules {
		if matches(r.Match, at, payer, payee, amount, prior) {
			return Decision{Outcome: Outcome(r.Decline), Version: rs.Version, RuleID: r.ID}
		}
	}
	return Decision{Outcome: Allow, Version: rs.Version}
}

// sweepAbove is the number of tracked payers above which MemoryCounter drops
// the ones with nothing recent.
const sweepAbove = 100_000

// MemoryCounter keeps attempts in the process.
type MemoryCounter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
}

func NewMemoryCounter() *MemoryCounter { return &MemoryCounter{attempts: map[string][]time.Time{}} }

func (c *MemoryCounter) Record(_ context.Context, payer string, at time.Time, keep time.Duration) ([]time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.attempts[payer]
	cutoff := at.Add(-keep)
	i := 0
	for i < len(old) && !old[i].After(cutoff) {
		i++
	}
	prior := append([]time.Time(nil), old[i:]...)
	c.attempts[payer] = append(append([]time.Time(nil), prior...), at)
	// Payers who never come back would otherwise stay in the map forever.
	if len(c.attempts) > sweepAbove {
		for p, ts := range c.attempts {
			if last := ts[len(ts)-1]; !last.After(cutoff) {
				delete(c.attempts, p)
			}
		}
	}
	return prior, nil
}

func matches(m Match, at time.Time, payer, payee string, amount int64, prior []time.Time) bool {
	if m.AmountOver != 0 && amount <= m.AmountOver {
		return false
	}
	if m.PayerVPA != "" {
		if ok, _ := path.Match(m.PayerVPA, payer); !ok {
			return false
		}
	}
	if m.PayeeVPA != "" {
		if ok, _ := path.Match(m.PayeeVPA, payee); !ok {
			return false
		}
	}
	if v := m.Velocity; v != nil {
		n := 0
		for _, t := range prior {
			if t.After(at.Add(-time.Duration(v.Window))) {
				n++
			}
		}
		if n < v.Count {
			return false
		}
	}
	return true
}

// LoadFile reads, validates and returns a rule set from disk.
func LoadFile(file string) (*RuleSet, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Watch reloads file every interval until ctx ends. A file that fails
// validation, or whose version is not higher than the one in force, is
// rejected and the current rules stay; onEvent reports each outcome.
func (e *Engine) Watch(ctx context.Context, file string, every time.Duration, onEvent func(version int, err error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	var lastErr string // report a standing problem once, not every tick
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rs, err := LoadFile(file)
			if err == nil && rs.Version < e.Version() {
				err = errVersionNotHigher
			}
			switch {
			case err != nil:
				if err.Error() != lastErr {
					lastErr = err.Error()
					onEvent(e.Version(), err)
				}
			case rs.Version > e.Version():
				lastErr = ""
				e.Swap(rs)
				onEvent(rs.Version, nil)
			default:
				lastErr = ""
			}
		}
	}
}
