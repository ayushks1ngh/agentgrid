package risk

import (
	"errors"
	"sort"
	"time"
)

var errVersionNotHigher = errors.New("risk: rule file version is lower than the one in force; ignored")

// Sample is one past payment attempt, as replayed from events.
type Sample struct {
	TxnID  string
	At     time.Time
	Payer  string
	Payee  string
	Amount int64
	// Succeeded says the payment went through in the end. It is not used to
	// decide anything; it lets a report say how many good payments a change
	// would have stopped.
	Succeeded bool
}

// Change is a payment whose outcome differs between two rule sets.
type Change struct {
	Sample
	Before, After Decision
}

// Report compares two rule sets over the same history.
type Report struct {
	Total          int
	NewlyDeclined  []Change
	NewlyAllowed   []Change
	OutcomeChanged []Change // declined by both, with a different outcome
	DeclinedBefore int
	DeclinedAfter  int
	// Succeeded is how many replayed payments went through, and
	// NewlyDeclinedSucceeded how many of those the new rules would have stopped.
	Succeeded              int
	NewlyDeclinedSucceeded int
}

// Backtest replays samples in time order through both rule sets, each with its
// own velocity history, and reports every payment that would have gone
// differently. It changes nothing live.
func Backtest(before, after *RuleSet, samples []Sample) Report {
	s := append([]Sample(nil), samples...)
	sort.SliceStable(s, func(i, j int) bool { return s[i].At.Before(s[j].At) })
	eb, ea := NewEngine(before, nil), NewEngine(after, nil)
	rep := Report{Total: len(s)}
	ok := Allow
	for _, x := range s {
		b := eb.Evaluate(x.At, x.Payer, x.Payee, x.Amount)
		a := ea.Evaluate(x.At, x.Payer, x.Payee, x.Amount)
		if x.Succeeded {
			rep.Succeeded++
		}
		if b.Outcome != ok {
			rep.DeclinedBefore++
		}
		if a.Outcome != ok {
			rep.DeclinedAfter++
		}
		c := Change{Sample: x, Before: b, After: a}
		switch {
		case b.Outcome == ok && a.Outcome != ok:
			rep.NewlyDeclined = append(rep.NewlyDeclined, c)
			if x.Succeeded {
				rep.NewlyDeclinedSucceeded++
			}
		case b.Outcome != ok && a.Outcome == ok:
			rep.NewlyAllowed = append(rep.NewlyAllowed, c)
		case b.Outcome != a.Outcome:
			rep.OutcomeChanged = append(rep.OutcomeChanged, c)
		}
	}
	return rep
}
