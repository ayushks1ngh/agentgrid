package admin

import (
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/autonomy"
)

func (c *Console) noAutonomy(w http.ResponseWriter) bool {
	if c.Autonomy == nil {
		fail(w, http.StatusNotFound, "autonomy control is not enabled")
		return true
	}
	return false
}

func autonomyErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, autonomy.ErrNotPerson), errors.Is(err, autonomy.ErrUnattested):
		fail(w, http.StatusForbidden, err.Error())
	case errors.Is(err, autonomy.ErrIneligible):
		fail(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, autonomy.ErrNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, autonomy.ErrGateNotMet), errors.Is(err, autonomy.ErrAlready), errors.Is(err, autonomy.ErrRegistrant):
		fail(w, http.StatusConflict, err.Error())
	default:
		fail(w, http.StatusInternalServerError, err.Error())
	}
}

type capabilityView struct {
	Name        string
	Level       string
	Eligible    bool
	Approvals   []string
	Fingerprint string
	Gate        autonomy.GateResult
	Events      []autonomy.Event
}

// autonomyList shows every capability that can ever be autonomous, and every
// one that has a standing, with where it is, whether it meets the gate and why
// not, and what the controller has done lately.
func (c *Console) autonomyList(w http.ResponseWriter, r *http.Request) {
	if c.noAutonomy(w) {
		return
	}
	ctx := r.Context()
	names := map[string]bool{autonomy.CapExceptionAdvice: true, autonomy.CapDisputeReject: true}
	if c.Runbooks != nil {
		for _, rb := range c.Runbooks.Runbooks {
			if rb.AutoRunnable {
				names["runbook:"+rb.ID] = true
			}
		}
	}
	states, err := c.Autonomy.Store.States(ctx)
	if err != nil {
		autonomyErr(w, err)
		return
	}
	for _, s := range states {
		names[s.Capability] = true
	}
	var list []string
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	var caps []capabilityView
	for _, n := range list {
		st, err := c.Autonomy.Store.State(ctx, n)
		if err != nil {
			autonomyErr(w, err)
			return
		}
		g, err := c.Autonomy.Evaluate(ctx, n)
		if err != nil {
			autonomyErr(w, err)
			return
		}
		evs, _ := c.Autonomy.Store.Events(ctx, n, 5)
		caps = append(caps, capabilityView{Name: n, Level: st.Level.String(), Eligible: c.Autonomy.Eligible(n), Approvals: st.Approvals, Fingerprint: st.Fingerprint, Gate: g, Events: evs})
	}
	evals, _ := c.Autonomy.Store.Evals(ctx)
	if len(evals) > 10 {
		evals = evals[:10]
	}
	actions, _ := c.Autonomy.Store.Actions(ctx, "", c.Now().Add(-7*24*time.Hour))
	if len(actions) > 30 {
		actions = actions[:30]
	}
	send(w, map[string]any{"capabilities": caps, "evals": evals, "actions": actions, "gate": c.Autonomy.Gate, "caps": c.Autonomy.Caps})
}

func (c *Console) autonomyPromote(w http.ResponseWriter, r *http.Request) {
	if c.noAutonomy(w) {
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if r.ContentLength != 0 && !readStrictJSONBody(w, r, &in) {
		return
	}
	s, err := c.Autonomy.Promote(r.Context(), r.PathValue("cap"), user(r), in.Note)
	if err != nil {
		autonomyErr(w, err)
		return
	}
	send(w, s)
}

func (c *Console) autonomyDemote(w http.ResponseWriter, r *http.Request) {
	if c.noAutonomy(w) {
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 && !readStrictJSONBody(w, r, &in) {
		return
	}
	if in.Reason == "" {
		in.Reason = "demoted by " + user(r)
	}
	s, err := c.Autonomy.Demote(r.Context(), r.PathValue("cap"), user(r), in.Reason)
	if err != nil {
		autonomyErr(w, err)
		return
	}
	send(w, s)
}

func (c *Console) autonomyFlag(w http.ResponseWriter, r *http.Request) {
	if c.noAutonomy(w) {
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if r.ContentLength != 0 && !readStrictJSONBody(w, r, &in) {
		return
	}
	a, err := c.Autonomy.Flag(r.Context(), r.PathValue("id"), user(r), in.Note)
	if err != nil {
		autonomyErr(w, err)
		return
	}
	send(w, a)
}

// autonomyEval registers an evaluation report. A person attests it: the console
// cannot tell that the report was run on the configuration it names, which is
// why the fingerprint it carries must match the one the agent stamps on its own
// proposals before it counts for anything.
func (c *Console) autonomyEval(w http.ResponseWriter, r *http.Request) {
	if c.noAutonomy(w) {
		return
	}
	var in struct {
		Fingerprint  string    `json:"fingerprint"`
		Model        string    `json:"model"`
		At           time.Time `json:"at"`
		Signature    string    `json:"signature"`
		ByCapability map[string]struct {
			Cases             int `json:"cases"`
			Passed            int `json:"passed"`
			Abstentions       int `json:"abstentions"`
			AbstentionsPassed int `json:"abstentionsPassed"`
		} `json:"byCapability"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if !readStrictJSONBody(w, r, &in) {
		return
	}
	rep := autonomy.EvalReport{Fingerprint: in.Fingerprint, Model: in.Model, At: in.At, Signature: in.Signature, ByCapability: map[string]autonomy.EvalSummary{}}
	for k, v := range in.ByCapability {
		if v.Cases < 0 || v.Passed < 0 || v.Passed > v.Cases || v.Abstentions < 0 || v.AbstentionsPassed < 0 || v.AbstentionsPassed > v.Abstentions || v.Abstentions > v.Cases {
			fail(w, http.StatusBadRequest, "the counts for "+k+" are not possible")
			return
		}
		rep.ByCapability[k] = autonomy.EvalSummary{Cases: v.Cases, Passed: v.Passed, Abstentions: v.Abstentions, AbstentionsPassed: v.AbstentionsPassed}
	}
	got, err := c.Autonomy.RegisterEval(r.Context(), rep, user(r))
	if err != nil {
		if errors.Is(err, autonomy.ErrNotPerson) || errors.Is(err, autonomy.ErrUnattested) {
			autonomyErr(w, err)
		} else {
			fail(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	w.WriteHeader(http.StatusCreated)
	send(w, got)
}
