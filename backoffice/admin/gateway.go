package admin

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/ayushks1ngh/npci/backoffice/gatewayops"
	"github.com/ayushks1ngh/npci/backoffice/shoprecon"
)

// ShopReconciler runs the shops' reconciliation once.
type ShopReconciler interface {
	Run(ctx context.Context) (shoprecon.Summary, error)
}

// GatewaySource reads the merchant gateway's operator summary from the PSPs.
type GatewaySource interface {
	Summaries(ctx context.Context) []gatewayops.Result
}

// gateway serves the Shops page's data: one summary per PSP, or the reason a PSP could not be
// read. It is read-only and carries no key, PIN or full payer address (the PSP masks them).
func (c *Console) gateway(w http.ResponseWriter, r *http.Request) {
	if c.Gateway == nil {
		fail(w, http.StatusNotFound, "the merchant gateway pages are not turned on (set GATEWAY_OPS_TOKEN)")
		return
	}
	send(w, map[string]any{"psps": c.Gateway.Summaries(r.Context())})
}

// shopsReconcile runs the shop reconciliation now, as a named person (the route is a POST, so the
// console's own rules apply: a person's credential, never an agent's read or propose token). It raises
// and clears exceptions and moves no money.
func (c *Console) shopsReconcile(w http.ResponseWriter, r *http.Request) {
	if c.ShopRecon == nil {
		fail(w, http.StatusNotFound, "the shop reconciliation is not turned on (set GATEWAY_OPS_TOKEN)")
		return
	}
	sum, err := c.ShopRecon.Run(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "the reconciliation could not finish")
		return
	}
	send(w, sum)
}

// ActivationSource lists the shops asking to go live and passes on an operator's decision (ADR-101).
type ActivationSource interface {
	Activations(ctx context.Context) []gatewayops.PSPActivations
	DecideActivation(ctx context.Context, psp, shop, decision, note, by string) (int, json.RawMessage, error)
}

func (c *Console) activations(w http.ResponseWriter, r *http.Request) {
	src, ok := c.Gateway.(ActivationSource)
	if !ok {
		fail(w, http.StatusNotFound, "the merchant gateway pages are not turned on (set GATEWAY_OPS_TOKEN)")
		return
	}
	send(w, map[string]any{"psps": src.Activations(r.Context())})
}

// decideActivation approves, sends back or refuses a shop's request to go live, as the named person
// signed in to the console. Approval takes the shop out of the sandbox at its PSP.
func (c *Console) decideActivation(w http.ResponseWriter, r *http.Request) {
	src, ok := c.Gateway.(ActivationSource)
	if !ok {
		fail(w, http.StatusNotFound, "the merchant gateway pages are not turned on (set GATEWAY_OPS_TOKEN)")
		return
	}
	var in struct{ Decision, Note string }
	if !readJSON(w, r, &in) {
		return
	}
	code, body, err := src.DecideActivation(r.Context(), r.PathValue("psp"), r.PathValue("shop"), in.Decision, in.Note, user(r))
	if err != nil {
		fail(w, code, "the PSP could not be asked")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if body == nil {
		body = json.RawMessage(`{}`)
	}
	_, _ = w.Write(body)
}
