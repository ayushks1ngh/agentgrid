package admin

import (
	"errors"
	"net/http"

	"github.com/ayushks1ngh/npci/backoffice/riskreview"
)

func (c *Console) noRiskReview(w http.ResponseWriter) bool {
	if c.RiskReview == nil {
		fail(w, http.StatusNotFound, "risk rule review is not enabled")
		return true
	}
	return false
}

// riskReviewRules tests proposed rules on replayed history and returns the
// evidence. It changes nothing, so an agent's proposal token may call it.
func (c *Console) riskReviewRules(w http.ResponseWriter, r *http.Request) {
	if c.noRiskReview(w) {
		return
	}
	var in struct {
		Rules string `json:"rules"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	if !readStrictJSONBody(w, r, &in) {
		return
	}
	ev, err := c.RiskReview.Review(r.Context(), []byte(in.Rules))
	switch {
	case errors.Is(err, riskreview.ErrInvalid):
		fail(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	send(w, ev)
}

func (c *Console) riskReplayStats(w http.ResponseWriter, r *http.Request) {
	if c.noRiskReview(w) {
		return
	}
	st, err := c.RiskReview.Stats(r.Context())
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	send(w, st)
}

func (c *Console) riskHistory(w http.ResponseWriter, _ *http.Request) {
	if c.RiskPublisher == nil {
		fail(w, http.StatusNotFound, "risk rule publishing is not enabled")
		return
	}
	versions, log, err := c.RiskPublisher.History()
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	if versions == nil {
		versions = []int{}
	}
	send(w, map[string]any{"archivedVersions": versions, "log": log})
}
