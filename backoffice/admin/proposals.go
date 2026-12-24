package admin

import (
	"net/http"

	"github.com/ayushks1ngh/npci/backoffice/proposal"
)

func (c *Console) noProposals(w http.ResponseWriter) bool {
	if c.Proposals == nil {
		fail(w, http.StatusNotFound, "proposals are not enabled")
		return true
	}
	return false
}

func (c *Console) proposals(w http.ResponseWriter, r *http.Request) {
	if c.noProposals(w) {
		return
	}
	out, err := c.Proposals.List(r.Context(), proposal.Status(r.URL.Query().Get("status")))
	if err != nil {
		failErr(w, err)
		return
	}
	if out == nil {
		out = []proposal.Proposal{}
	}
	send(w, out)
}

func (c *Console) proposalGet(w http.ResponseWriter, r *http.Request) {
	if c.noProposals(w) {
		return
	}
	p, err := c.Proposals.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, p)
}

// propose is what an agent calls (with the proposal token). Unknown fields are
// refused so a malformed or hostile body cannot smuggle in a status or a decider.
func (c *Console) propose(w http.ResponseWriter, r *http.Request) {
	if c.noProposals(w) {
		return
	}
	var in struct {
		Agent       string `json:"agent"`
		Kind        string `json:"kind"`
		SubjectID   string `json:"subjectId"`
		Action      string `json:"action"`
		Remedy      string `json:"remedy"`
		Advice      string `json:"advice"`
		Runbook     string `json:"runbook"`
		Payload     string `json:"payload"`
		Fingerprint string `json:"fingerprint"`
		Rationale   string `json:"rationale"`
	}
	if !readStrictJSON(w, r, &in) {
		return
	}
	p, created, err := c.Proposals.Propose(r.Context(), proposal.Request{
		Agent: in.Agent, Kind: proposal.SubjectKind(in.Kind), SubjectID: in.SubjectID, Action: proposal.Action(in.Action),
		Remedy: in.Remedy, Advice: proposal.Advice(in.Advice), Runbook: in.Runbook, Payload: in.Payload, Fingerprint: in.Fingerprint, Rationale: in.Rationale})
	if err != nil {
		failErr(w, err)
		return
	}
	if created {
		w.WriteHeader(http.StatusCreated)
	}
	send(w, p)
}

func (c *Console) approve(w http.ResponseWriter, r *http.Request) { c.decideProposal(w, r, true) }
func (c *Console) rejectProposal(w http.ResponseWriter, r *http.Request) {
	c.decideProposal(w, r, false)
}

func (c *Console) decideProposal(w http.ResponseWriter, r *http.Request, approve bool) {
	if c.noProposals(w) {
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if r.ContentLength != 0 && !readStrictJSON(w, r, &in) {
		return
	}
	var p proposal.Proposal
	var err error
	if approve {
		p, err = c.Proposals.Approve(r.Context(), r.PathValue("id"), user(r), in.Note)
	} else {
		p, err = c.Proposals.Reject(r.Context(), r.PathValue("id"), user(r), in.Note)
	}
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, p)
}
