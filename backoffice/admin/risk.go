package admin

import (
	"encoding/json"
	"net/http"
	"os"

	"github.com/ayushks1ngh/npci/core/risk"
)

// maxListed caps each list in a backtest answer; the counts are always complete.
const maxListed = 100

// riskRules shows the rules the switch is running. The console reads the same
// file the switch loads (mounted read-only); it never writes it.
func (c *Console) riskRules(w http.ResponseWriter, _ *http.Request) {
	if c.RulesPath == "" {
		fail(w, http.StatusNotFound, "risk rules are not configured for the console (RISK_RULES_PATH)")
		return
	}
	raw, err := os.ReadFile(c.RulesPath)
	if err != nil {
		fail(w, http.StatusInternalServerError, "cannot read the rules file: "+err.Error())
		return
	}
	rs, err := risk.Parse(raw)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the rules file on disk is invalid: "+err.Error())
		return
	}
	send(w, map[string]any{"version": rs.Version, "rules": rs.Rules, "raw": json.RawMessage(raw)})
}

type backtestChange struct {
	TxnID  string `json:"txnId"`
	Amount int64  `json:"amount"`
	Before string `json:"before"`
	After  string `json:"after"`
	Rule   string `json:"rule"`
}

// riskBacktest replays the transactions the back office has seen through the
// rules in force and through a proposed rule set, and says what would differ.
// Events carry no VPAs, so only amount rules are replayed; rules that look at
// VPAs or velocity are listed as skipped, not guessed. It changes nothing.
func (c *Console) riskBacktest(w http.ResponseWriter, r *http.Request) {
	if c.RulesPath == "" {
		fail(w, http.StatusNotFound, "risk rules are not configured for the console (RISK_RULES_PATH)")
		return
	}
	var body struct {
		Rules json.RawMessage `json:"rules"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	proposed, err := risk.Parse(body.Rules)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	cur, err := risk.LoadFile(c.RulesPath)
	if err != nil {
		fail(w, http.StatusInternalServerError, "cannot load the rules in force: "+err.Error())
		return
	}
	before, skippedBefore := cur.AmountOnly()
	after, skippedAfter := proposed.AmountOnly()

	var samples []risk.Sample
	for _, v := range c.allTxns() {
		// Distinct placeholders: the self-payment check must not fire on them.
		samples = append(samples, risk.Sample{TxnID: v.TxnID, At: v.UpdatedAt, Payer: "unknown-payer", Payee: "unknown-payee", Amount: v.Amount})
	}
	rep := risk.Backtest(before, after, samples)

	list := func(cs []risk.Change, rule func(risk.Change) string) []backtestChange {
		out := []backtestChange{}
		for _, ch := range cs {
			if len(out) == maxListed {
				break
			}
			out = append(out, backtestChange{ch.TxnID, ch.Amount, string(ch.Before.Outcome), string(ch.After.Outcome), rule(ch)})
		}
		return out
	}
	afterRule := func(c risk.Change) string { return c.After.RuleID }
	beforeRule := func(c risk.Change) string { return c.Before.RuleID }
	nz := func(s []string) []string {
		if s == nil {
			return []string{}
		}
		return s
	}
	send(w, map[string]any{
		"currentVersion": cur.Version, "proposedVersion": proposed.Version,
		"replayed": rep.Total, "declinedBefore": rep.DeclinedBefore, "declinedAfter": rep.DeclinedAfter,
		"newlyDeclinedCount": len(rep.NewlyDeclined), "newlyAllowedCount": len(rep.NewlyAllowed), "outcomeChangedCount": len(rep.OutcomeChanged),
		"newlyDeclined": list(rep.NewlyDeclined, afterRule), "newlyAllowed": list(rep.NewlyAllowed, beforeRule),
		"outcomeChanged": list(rep.OutcomeChanged, afterRule),
		"skippedCurrent": nz(skippedBefore), "skippedProposed": nz(skippedAfter),
		"note": "Replayed from events, which carry amounts but no VPAs: rules that match VPAs or velocity cannot be tested here.",
	})
}
