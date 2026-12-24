package admin

import (
	"net/http"

	"github.com/ayushks1ngh/npci/backoffice/incident"
)

func (c *Console) incidents(w http.ResponseWriter, r *http.Request) {
	if c.Incidents == nil {
		fail(w, http.StatusNotFound, "incidents are not enabled")
		return
	}
	out, err := c.Incidents.List(r.Context(), incident.Status(r.URL.Query().Get("status")))
	if err != nil {
		failErr(w, err)
		return
	}
	if out == nil {
		out = []incident.Incident{}
	}
	send(w, out)
}

func (c *Console) incidentGet(w http.ResponseWriter, r *http.Request) {
	if c.Incidents == nil {
		fail(w, http.StatusNotFound, "incidents are not enabled")
		return
	}
	i, err := c.Incidents.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, i)
}

// runbooks lists the reviewed catalogue, so a person and an agent see the same
// procedures. It is read-only: the catalogue is a file that changes by review.
func (c *Console) runbooks(w http.ResponseWriter, r *http.Request) {
	if c.Runbooks == nil {
		fail(w, http.StatusNotFound, "runbooks are not enabled")
		return
	}
	send(w, c.Runbooks.Runbooks)
}
