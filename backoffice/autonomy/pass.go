package autonomy

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
)

// PassResult says what one pass of the controller did.
type PassResult struct {
	Approved []string          // proposal ids it approved
	Skipped  map[string]string // proposal id -> why it was left for a person
	Demoted  map[string]string // capability -> why it lost autonomy
	Halted   bool
}

// adviceCovered are the advice values an autonomous approval may cover.
// ESCALATE is left out: advice that asks for attention should get a person's.
var adviceCovered = map[proposal.Advice]bool{
	proposal.AdviceWait: true, proposal.AdviceLikelyBenign: true, proposal.AdviceNeedsInfo: true, proposal.AdviceContactBank: true,
}

// class reports whether this particular proposal is inside the narrow class its
// capability may handle alone.
func (c *Controller) class(ctx context.Context, capability string, p proposal.Proposal) (bool, string) {
	switch {
	case capability == CapExceptionAdvice:
		if !adviceCovered[p.Advice] {
			return false, "advice " + string(p.Advice) + " needs a person"
		}
		return true, ""
	case capability == CapDisputeReject:
		if c.Disputes == nil {
			return false, "disputes are not available to check"
		}
		d, err := c.Disputes.Get(ctx, p.SubjectID)
		if err != nil {
			return false, "the dispute could not be read"
		}
		if d.Reason == dispute.ReasonUnauthorised {
			return false, "a complaint of unauthorised use always needs a person"
		}
		if d.Amount > c.Caps.MaxRejectAmount {
			return false, fmt.Sprintf("the amount (%d) is above the %d an autonomous rejection may cover", d.Amount, c.Caps.MaxRejectAmount)
		}
		if p.Rules != proposal.AgreementAgrees {
			return false, "the rules-based triage does not agree with the rejection"
		}
		return true, ""
	case strings.HasPrefix(capability, "runbook:"):
		if c.Incidents == nil {
			return false, "incidents are not available to check"
		}
		inc, err := c.Incidents.Get(ctx, p.SubjectID)
		if err != nil {
			return false, "the incident could not be read"
		}
		marker := "starting " + p.Runbook
		for _, e := range inc.Timeline {
			if strings.Contains(e.What, marker) && c.now().Sub(e.At) < 30*time.Minute {
				return false, "this runbook already ran for this incident in the last 30 minutes; if it did not help, a person should decide what next"
			}
		}
		return true, ""
	}
	return false, "not an autonomous capability"
}

// Pass runs one round: it demotes capabilities that no longer deserve the
// privilege, then approves the proposals of those that do, within the caps. A
// failure in anything it approves demotes that capability on the spot.
func (c *Controller) Pass(ctx context.Context) (PassResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := PassResult{Skipped: map[string]string{}, Demoted: map[string]string{}}
	if c.Halt != nil && c.Halt() {
		res.Halted = true
		return res, nil
	}
	states, err := c.Store.States(ctx)
	if err != nil {
		return res, err
	}
	live := map[string]State{}
	for _, s := range states {
		if s.Level != Autonomous {
			continue
		}
		g, err := c.Evaluate(ctx, s.Capability)
		if err != nil {
			return res, err
		}
		switch {
		case !c.Eligible(s.Capability):
			res.Demoted[s.Capability] = "this capability can no longer be autonomous"
		case g.Fingerprint != s.Fingerprint:
			res.Demoted[s.Capability] = "the agent's configuration changed since this capability was promoted; it must be evaluated again"
		case !g.Met:
			res.Demoted[s.Capability] = "the gate is no longer met: " + strings.Join(g.Reasons, "; ")
		default:
			live[s.Capability] = s
			continue
		}
		if _, err := c.demoteLocked(ctx, s.Capability, controllerName, res.Demoted[s.Capability]); err != nil {
			return res, err
		}
	}
	if len(live) == 0 {
		return res, nil
	}
	pending, err := c.Proposals.List(ctx, proposal.StatusPending)
	if err != nil {
		return res, err
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ProposedAt.Before(pending[j].ProposedAt) })
	now := c.now()
	done, stopped := 0, map[string]bool{}
	for _, p := range pending {
		cap := CapabilityOf(p, c.Catalogue)
		st, ok := live[cap]
		if !ok || stopped[cap] {
			continue
		}
		skip := func(why string) { res.Skipped[p.ID] = why }
		switch {
		case done >= c.Caps.MaxPerPass:
			return res, nil
		case now.Sub(p.ProposedAt) < c.Caps.MinAge:
			skip("it has not waited long enough for a person")
			continue
		case p.Fingerprint != st.Fingerprint:
			skip("it came from a different agent configuration than the one that was evaluated")
			continue
		}
		if ok, why := c.class(ctx, cap, p); !ok {
			skip(why)
			continue
		}
		hour, day, err := c.counts(ctx, cap)
		if err != nil {
			return res, err
		}
		if hour >= c.Caps.PerHour || day >= c.Caps.PerDay {
			skip("the hourly or daily limit for autonomous actions has been reached")
			stopped[cap] = true
			continue
		}
		got, aerr := c.Proposals.ApproveAutonomous(ctx, p.ID, proposal.AutonomyActor+cap, "automatic: inside the class this capability may handle alone")
		switch {
		case aerr == nil && got.Status == proposal.StatusApproved:
			c.Store.AddAction(ctx, Action{ProposalID: p.ID, Capability: cap, At: now, Outcome: "APPROVED", Result: got.Result})
			res.Approved = append(res.Approved, p.ID)
			done++
		case errors.Is(aerr, proposal.ErrStale), errors.Is(aerr, proposal.ErrNotPending), errors.Is(aerr, proposal.ErrExpired), errors.Is(aerr, proposal.ErrNotAutonomous):
			skip(aerr.Error()) // the world moved or it is not for the controller: nothing went wrong
		default:
			why := "an autonomous approval failed"
			if aerr != nil {
				why += ": " + aerr.Error()
			} else {
				why += ": " + string(got.Status)
			}
			c.Store.AddAction(ctx, Action{ProposalID: p.ID, Capability: cap, At: now, Outcome: "FAILED", Result: why})
			if _, err := c.demoteLocked(ctx, cap, controllerName, why); err != nil {
				return res, err
			}
			res.Demoted[cap] = why
			stopped[cap] = true
		}
	}
	return res, nil
}

func (c *Controller) counts(ctx context.Context, cap string) (hour, day int, err error) {
	now := c.now()
	acts, err := c.Store.Actions(ctx, cap, now.Add(-24*time.Hour))
	if err != nil {
		return 0, 0, err
	}
	for _, a := range acts {
		day++
		if now.Sub(a.At) < time.Hour {
			hour++
		}
	}
	return hour, day, nil
}

// Run does a pass every interval until ctx ends, reporting each result. A
// failing pass is reported and the loop carries on: if the controller is down
// proposals simply wait for people, as they always did.
func (c *Controller) Run(ctx context.Context, every time.Duration, report func(PassResult, error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		r, err := c.Pass(ctx)
		if report != nil {
			report(r, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
