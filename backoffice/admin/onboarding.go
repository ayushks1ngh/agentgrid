package admin

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/ayushks1ngh/npci/backoffice/onboarding"
)

var specPathRe = regexp.MustCompile(`^/api/onboarding/[A-Za-z0-9-]+/specs$`)

func isSpecPath(p string) bool { return specPathRe.MatchString(p) }

func (c *Console) noOnboarding(w http.ResponseWriter) bool {
	if c.Onboarding == nil {
		fail(w, http.StatusNotFound, "bank onboarding is not enabled")
		return true
	}
	return false
}

func onboardingErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, onboarding.ErrNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, onboarding.ErrInvalid):
		fail(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, onboarding.ErrAgentPerson):
		fail(w, http.StatusForbidden, err.Error())
	case errors.Is(err, onboarding.ErrTooMany):
		fail(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, onboarding.ErrBadState), errors.Is(err, onboarding.ErrNotReady), errors.Is(err, onboarding.ErrAlready), errors.Is(err, onboarding.ErrBankTaken):
		fail(w, http.StatusConflict, err.Error())
	default:
		fail(w, http.StatusInternalServerError, err.Error())
	}
}

func (c *Console) onboardingList(w http.ResponseWriter, r *http.Request) {
	if c.noOnboarding(w) {
		return
	}
	out, err := c.Onboarding.List(r.Context())
	if err != nil {
		onboardingErr(w, err)
		return
	}
	if out == nil {
		out = []onboarding.Request{}
	}
	send(w, out)
}

func (c *Console) onboardingGet(w http.ResponseWriter, r *http.Request) {
	if c.noOnboarding(w) {
		return
	}
	req, err := c.Onboarding.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		onboardingErr(w, err)
		return
	}
	send(w, req)
}

func (c *Console) onboardingFile(w http.ResponseWriter, r *http.Request) {
	if c.noOnboarding(w) {
		return
	}
	var in struct {
		BankID        string              `json:"bankId"`
		Name          string              `json:"name"`
		SandboxURL    string              `json:"sandboxUrl"`
		CredentialRef string              `json:"credentialRef"`
		Notes         string              `json:"notes"`
		Fixtures      onboarding.Fixtures `json:"fixtures"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, onboarding.MaxNotes+8192)
	if !readStrictJSONBody(w, r, &in) {
		return
	}
	req, err := c.Onboarding.File(r.Context(), onboarding.Filing{BankID: in.BankID, Name: in.Name, SandboxURL: in.SandboxURL,
		CredentialRef: in.CredentialRef, Notes: in.Notes, Fixtures: in.Fixtures, By: user(r)})
	if err != nil {
		onboardingErr(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
	send(w, req)
}

// onboardingSpec takes a spec from an agent (with the proposal token) or a
// person. The body names no author: it comes from who is calling.
func (c *Console) onboardingSpec(w http.ResponseWriter, r *http.Request) {
	if c.noOnboarding(w) {
		return
	}
	var in struct {
		Agent string `json:"agent"`
		Spec  string `json:"spec"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	if !readStrictJSONBody(w, r, &in) {
		return
	}
	by := user(r)
	if by == "" {
		by = "agent:" + strings.TrimPrefix(strings.TrimSpace(in.Agent), "agent:")
	}
	at, err := c.Onboarding.Submit(r.Context(), r.PathValue("id"), by, in.Spec)
	if err != nil {
		onboardingErr(w, err)
		return
	}
	send(w, at)
}

func (c *Console) onboardingApprove(w http.ResponseWriter, r *http.Request) {
	if c.noOnboarding(w) {
		return
	}
	var in struct {
		PublicKey string `json:"publicKey"`
		Note      string `json:"note"`
	}
	if !readStrictJSONBody(w, r, &in) {
		return
	}
	req, err := c.Onboarding.Approve(r.Context(), r.PathValue("id"), onboarding.ApproveInput{By: user(r), Note: in.Note, PublicKey: in.PublicKey})
	if err != nil {
		onboardingErr(w, err)
		return
	}
	send(w, req)
}

func (c *Console) onboardingReject(w http.ResponseWriter, r *http.Request) {
	if c.noOnboarding(w) {
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if r.ContentLength != 0 && !readStrictJSONBody(w, r, &in) {
		return
	}
	req, err := c.Onboarding.Reject(r.Context(), r.PathValue("id"), user(r), in.Note)
	if err != nil {
		onboardingErr(w, err)
		return
	}
	send(w, req)
}

// readStrictJSONBody is readStrictJSON without replacing the body limit the caller set.
func readStrictJSONBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := newStrictDecoder(r)
	if err := dec.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "bad JSON: "+err.Error())
		return false
	}
	return true
}
