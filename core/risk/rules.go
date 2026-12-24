// Package risk is risk-limits driven by a versioned rule set (ADR-008). Rules
// are data: they are loaded from a file, validated, swapped in without a
// restart, and can be replayed against past payments before they go live.
// Evaluation is deterministic and local; it never calls out, so it is safe in
// the authorisation path (ADR-007).
package risk

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"time"
)

// Velocity matches when the payer has already attempted at least Count
// payments inside Window.
type Velocity struct {
	Window Duration `json:"window"`
	Count  int      `json:"count"`
}

// Match is a set of conditions that must all hold. A rule needs at least one.
type Match struct {
	// AmountOver matches amounts strictly above this many minor units.
	AmountOver int64 `json:"amount_over,omitempty"`
	// PayerVPA and PayeeVPA are path.Match patterns, for example "*@badbank".
	PayerVPA string    `json:"payer_vpa,omitempty"`
	PayeeVPA string    `json:"payee_vpa,omitempty"`
	Velocity *Velocity `json:"velocity,omitempty"`
}

// Rule declines a payment when it matches. The first matching rule decides.
type Rule struct {
	ID          string `json:"id"`
	Description string `json:"description,omitempty"`
	Match       Match  `json:"match"`
	// Decline is the response code name without its prefix: RISK_DECLINED or LIMIT_EXCEEDED.
	Decline string `json:"decline"`
}

// RuleSet is one published version of the rules.
type RuleSet struct {
	Version int    `json:"version"`
	Rules   []Rule `json:"rules"`
}

// Duration is a time.Duration that reads as "10m" in JSON.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

var declineOutcomes = map[string]Outcome{
	"RISK_DECLINED":  Declined,
	"LIMIT_EXCEEDED": LimitExceeded,
}

// Parse reads and validates a rule set. Unknown fields are errors, so a
// misspelt condition cannot silently make a rule match everything.
func Parse(data []byte) (*RuleSet, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var rs RuleSet
	if err := dec.Decode(&rs); err != nil {
		return nil, fmt.Errorf("risk: %w", err)
	}
	if err := rs.Validate(); err != nil {
		return nil, err
	}
	return &rs, nil
}

// Validate checks the rule set is usable.
func (rs *RuleSet) Validate() error {
	if rs.Version <= 0 {
		return errors.New("risk: version must be positive")
	}
	seen := map[string]bool{}
	for i, r := range rs.Rules {
		if r.ID == "" {
			return fmt.Errorf("risk: rule %d has no id", i)
		}
		if seen[r.ID] {
			return fmt.Errorf("risk: duplicate rule id %q", r.ID)
		}
		seen[r.ID] = true
		if _, ok := declineOutcomes[r.Decline]; !ok {
			return fmt.Errorf("risk: rule %q: decline must be RISK_DECLINED or LIMIT_EXCEEDED", r.ID)
		}
		m := r.Match
		if m.AmountOver == 0 && m.PayerVPA == "" && m.PayeeVPA == "" && m.Velocity == nil {
			return fmt.Errorf("risk: rule %q has no conditions and would match every payment", r.ID)
		}
		if m.AmountOver < 0 {
			return fmt.Errorf("risk: rule %q: amount_over is negative", r.ID)
		}
		for _, p := range []string{m.PayerVPA, m.PayeeVPA} {
			if _, err := path.Match(p, ""); err != nil {
				return fmt.Errorf("risk: rule %q: bad pattern %q", r.ID, p)
			}
		}
		if v := m.Velocity; v != nil && (time.Duration(v.Window) <= 0 || v.Count <= 0) {
			return fmt.Errorf("risk: rule %q: velocity needs a positive window and count", r.ID)
		}
	}
	return nil
}

// maxWindow is the longest velocity window any rule looks back over.
func (rs *RuleSet) maxWindow() time.Duration {
	var w time.Duration
	for _, r := range rs.Rules {
		if v := r.Match.Velocity; v != nil && time.Duration(v.Window) > w {
			w = time.Duration(v.Window)
		}
	}
	return w
}

// AmountOnly returns rs reduced to the rules that need nothing but the amount,
// and the ids of the rules left out because they look at VPAs or velocity.
// Events carry no VPAs, so only these rules can be replayed from events;
// leaving the others out is reported, never guessed.
func (rs *RuleSet) AmountOnly() (*RuleSet, []string) {
	out := &RuleSet{Version: rs.Version}
	var skipped []string
	for _, r := range rs.Rules {
		if r.Match.PayerVPA != "" || r.Match.PayeeVPA != "" || r.Match.Velocity != nil {
			skipped = append(skipped, r.ID)
			continue
		}
		out.Rules = append(out.Rules, r)
	}
	return out, skipped
}
