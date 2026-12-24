package risk

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

// Untestable lists the rules that cannot be replayed on pseudonymised history:
// those whose address pattern names a particular person ("alice@alpha") rather
// than a handle ("*@badbank"). Replaying them would quietly match nothing, which
// is worse than saying they were not tested.
func (rs *RuleSet) Untestable() []string {
	var out []string
	named := func(p string) bool {
		if p == "" {
			return false
		}
		local, _, ok := strings.Cut(p, "@")
		return !ok || local != "*"
	}
	for _, r := range rs.Rules {
		if named(r.Match.PayerVPA) || named(r.Match.PayeeVPA) {
			out = append(out, r.ID)
		}
	}
	return out
}

// RuleChange is one line of a diff between two rule sets.
type RuleChange struct {
	ID      string
	Kind    string // "added", "removed" or "changed"
	Summary string
}

// Diff says which rules were added, removed or changed, in id order.
func Diff(before, after *RuleSet) []RuleChange {
	b, a := map[string]Rule{}, map[string]Rule{}
	ids := map[string]bool{}
	for _, r := range before.Rules {
		b[r.ID], ids[r.ID] = r, true
	}
	for _, r := range after.Rules {
		a[r.ID], ids[r.ID] = r, true
	}
	var order []string
	for id := range ids {
		order = append(order, id)
	}
	sort.Strings(order)
	var out []RuleChange
	for _, id := range order {
		rb, inB := b[id]
		ra, inA := a[id]
		switch {
		case !inB:
			out = append(out, RuleChange{id, "added", describe(ra)})
		case !inA:
			out = append(out, RuleChange{id, "removed", describe(rb)})
		case !reflect.DeepEqual(rb, ra):
			out = append(out, RuleChange{id, "changed", describe(rb) + " -> " + describe(ra)})
		}
	}
	return out
}

func describe(r Rule) string {
	var c []string
	m := r.Match
	if m.AmountOver > 0 {
		c = append(c, fmt.Sprintf("amount over %d", m.AmountOver))
	}
	if m.PayerVPA != "" {
		c = append(c, "payer "+m.PayerVPA)
	}
	if m.PayeeVPA != "" {
		c = append(c, "payee "+m.PayeeVPA)
	}
	if v := m.Velocity; v != nil {
		c = append(c, fmt.Sprintf("%d attempts in %s", v.Count, time.Duration(v.Window)))
	}
	return strings.Join(c, " and ") + " -> " + r.Decline
}

// Guard is the set of limits a proposed rule change must meet before anyone is
// asked to approve it. They are code, not advice: an agent cannot argue past
// them, and a person can still edit the rules file by hand.
type Guard struct {
	// MinSamples is the least history a change must be tested on.
	MinSamples int
	// MaxNewlyDeclinedSucceededPct is the share of replayed successful payments
	// (as a percentage) the change may newly decline.
	MaxNewlyDeclinedSucceededPct float64
	MaxRules                     int
	// MaxVelocityWindow caps how far back a velocity rule may look.
	MaxVelocityWindow time.Duration
	// MinVelocityCount is the smallest count a velocity rule may use: a rule
	// that fires on a payer's second attempt would decline ordinary retries.
	MinVelocityCount int
}

// DefaultGuard is what a deployment gets unless it says otherwise.
func DefaultGuard() Guard {
	return Guard{MinSamples: 200, MaxNewlyDeclinedSucceededPct: 1, MaxRules: 50, MaxVelocityWindow: 24 * time.Hour, MinVelocityCount: 3}
}

// Check returns every reason the change may not go forward, or nil.
func (g Guard) Check(cur, proposed *RuleSet, rep Report) []string {
	var v []string
	if proposed.Version != cur.Version+1 {
		v = append(v, fmt.Sprintf("the version must be %d (the one in force plus one), not %d", cur.Version+1, proposed.Version))
	}
	if reflect.DeepEqual(cur.Rules, proposed.Rules) {
		v = append(v, "the rules are the same as the ones in force")
	}
	if len(proposed.Rules) > g.MaxRules {
		v = append(v, fmt.Sprintf("more than %d rules", g.MaxRules))
	}
	if u := proposed.Untestable(); len(u) > 0 {
		v = append(v, "these rules name a particular address and cannot be tested on pseudonymised history, so they cannot be proposed by an agent: "+strings.Join(u, ", "))
	}
	for _, r := range proposed.Rules {
		if vel := r.Match.Velocity; vel != nil {
			if time.Duration(vel.Window) > g.MaxVelocityWindow {
				v = append(v, fmt.Sprintf("rule %s looks back further than %s", r.ID, g.MaxVelocityWindow))
			}
			if vel.Count < g.MinVelocityCount {
				v = append(v, fmt.Sprintf("rule %s fires after fewer than %d attempts, which would decline ordinary retries", r.ID, g.MinVelocityCount))
			}
		}
	}
	if rep.Total < g.MinSamples {
		v = append(v, fmt.Sprintf("only %d past payments were available to test on; at least %d are needed", rep.Total, g.MinSamples))
	}
	if rep.Succeeded > 0 {
		pct := 100 * float64(rep.NewlyDeclinedSucceeded) / float64(rep.Succeeded)
		if pct > g.MaxNewlyDeclinedSucceededPct {
			v = append(v, fmt.Sprintf("the change would have stopped %d of %d payments that succeeded (%.1f%%); the limit is %.1f%%", rep.NewlyDeclinedSucceeded, rep.Succeeded, pct, g.MaxNewlyDeclinedSucceededPct))
		}
	}
	return v
}
