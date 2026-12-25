// Package admin is the back-office console: a JSON API over settlement,
// reconciliation, disputes and notifications, and a small web page that uses
// it. Every route needs the admin token; every change needs a named user,
// which becomes the actor in the dispute history, so maker-checker holds.
package admin

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/autonomy"
	"github.com/ayushks1ngh/npci/backoffice/dispute"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/notify"
	"github.com/ayushks1ngh/npci/backoffice/onboarding"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/backoffice/riskreview"
	"github.com/ayushks1ngh/npci/backoffice/settlement"
	"github.com/ayushks1ngh/npci/core/runbook"
	"github.com/ayushks1ngh/npci/core/static"
)

//go:embed web
var web embed.FS

// webFiles is the console page, compressed and tagged once per process (core/static).
var webFiles = sync.OnceValue(func() *static.Files {
	s := static.Must(fs.Sub(web, "web"))
	// Only this site's script files run (ADR-080); the console is never framed.
	s.PagePolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
	return s
})

// Console holds the services the API reads and drives.
type Console struct {
	// Users (ADR-031) gives each person their own credential; the actor of a
	// change is the person the credential belongs to, and Token is not accepted.
	// With no Users, the single shared Token is used and the actor is whatever the
	// caller says in X-Admin-User, which cannot show that two actors are two people.
	Users *Users
	Token string
	// ReadToken, if set, is accepted for GET requests only. The agent plane
	// uses it so an agent never holds a credential that can change anything.
	ReadToken  string
	Proj       *reconciliation.Projection
	Exceptions reconciliation.ExceptionStore
	Recon      *reconciliation.Reconciler
	Disputes   *dispute.Service
	// Proposals holds what agents suggest (ADR-026). Nil turns the proposal
	// pages off.
	Proposals *proposal.Service
	// ProposeToken, if set, is accepted for POST /api/proposals only: the one
	// thing an agent may do. It cannot read, approve or reject anything.
	ProposeToken string
	// PSPToken, if set, lets a PSP read the disputes about its shops' payments and add a shop's
	// evidence at /psp/ (ADR-054). It is accepted nowhere else.
	PSPToken string
	// Incidents and Runbooks (ADR-027) turn the incident pages off when nil.
	Incidents *incident.Service
	Runbooks  *runbook.Catalogue
	// Onboarding (ADR-028) turns the bank onboarding pages off when nil.
	Onboarding *onboarding.Service
	// RiskReview and RiskPublisher (ADR-029) test proposed risk rules on
	// replayed history and keep the versions that were published.
	RiskReview    *riskreview.Reviewer
	RiskPublisher *riskreview.Publisher
	// Autonomy (ADR-030) decides how far agent capabilities may act alone. Nil
	// turns the page off.
	Autonomy *autonomy.Controller
	// Gateway (ADR-032) reads each PSP's merchant-gateway summary for the Shops page. Nil turns it off.
	Gateway GatewaySource
	// ShopRecon (ADR-035) compares the shops' orders with the switch and settlement and raises exceptions.
	// Nil turns it off.
	ShopRecon ShopReconciler
	Settle    *settlement.Engine
	Cycles    settlement.Store
	Notify    *notify.Hub
	// RulesPath is the risk rules file the switch loads, mounted read-only.
	// Empty turns the risk pages off.
	RulesPath string
	Now       func() time.Time
}

// Handler returns the console's routes. The page itself is public so a browser
// can load it and ask for the token; the data is not.
func (c *Console) Handler() http.Handler {
	if c.Now == nil {
		c.Now = time.Now
	}
	mux := http.NewServeMux()
	mux.Handle("/", webFiles())

	api := http.NewServeMux()
	api.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) {
		send(w, map[string]any{"user": user(r), "proved": c.Users != nil})
	})
	api.HandleFunc("GET /api/overview", c.overview)
	api.HandleFunc("GET /api/gateway", c.gateway)
	api.HandleFunc("POST /api/shops/reconcile", c.shopsReconcile)
	api.HandleFunc("GET /api/activations", c.activations)
	api.HandleFunc("POST /api/activations/{psp}/{shop}/decide", c.decideActivation)
	api.HandleFunc("GET /api/txns", c.txns)
	api.HandleFunc("GET /api/txns/{id}", c.txn)
	api.HandleFunc("GET /api/txns/{id}/steps", c.steps)
	api.HandleFunc("GET /api/exceptions", c.exceptions)
	api.HandleFunc("POST /api/reconcile", c.reconcile)
	api.HandleFunc("POST /api/exceptions/auto-resolve", c.autoResolve)
	api.HandleFunc("GET /api/disputes", c.disputes)
	api.HandleFunc("GET /api/disputes/{id}", c.dispute)
	api.HandleFunc("POST /api/disputes", c.raise)
	api.HandleFunc("POST /api/disputes/{id}/triage", c.triage)
	api.HandleFunc("POST /api/disputes/{id}/decide", c.decide)
	api.HandleFunc("POST /api/disputes/{id}/confirm-refund", c.confirmRefund)
	api.HandleFunc("GET /api/autonomy", c.autonomyList)
	api.HandleFunc("POST /api/autonomy/evals", c.autonomyEval)
	api.HandleFunc("POST /api/autonomy/actions/{id}/flag", c.autonomyFlag)
	api.HandleFunc("POST /api/autonomy/capabilities/{cap}/promote", c.autonomyPromote)
	api.HandleFunc("POST /api/autonomy/capabilities/{cap}/demote", c.autonomyDemote)
	api.HandleFunc("POST /api/risk/review", c.riskReviewRules)
	api.HandleFunc("GET /api/risk/replay-stats", c.riskReplayStats)
	api.HandleFunc("GET /api/risk/history", c.riskHistory)
	api.HandleFunc("GET /api/onboarding", c.onboardingList)
	api.HandleFunc("GET /api/onboarding/{id}", c.onboardingGet)
	api.HandleFunc("POST /api/onboarding", c.onboardingFile)
	api.HandleFunc("POST /api/onboarding/{id}/specs", c.onboardingSpec)
	api.HandleFunc("POST /api/onboarding/{id}/approve", c.onboardingApprove)
	api.HandleFunc("POST /api/onboarding/{id}/reject", c.onboardingReject)
	api.HandleFunc("GET /api/incidents", c.incidents)
	api.HandleFunc("GET /api/incidents/{id}", c.incidentGet)
	api.HandleFunc("GET /api/runbooks", c.runbooks)
	api.HandleFunc("GET /api/proposals", c.proposals)
	api.HandleFunc("GET /api/proposals/{id}", c.proposalGet)
	api.HandleFunc("POST /api/proposals", c.propose)
	api.HandleFunc("POST /api/proposals/{id}/approve", c.approve)
	api.HandleFunc("POST /api/proposals/{id}/reject", c.rejectProposal)
	api.HandleFunc("GET /api/settlement/cycles", c.cycles)
	api.HandleFunc("POST /api/settlement/close", c.closeCycles)
	api.HandleFunc("GET /api/notify/dead", c.dead)
	api.HandleFunc("GET /api/risk/rules", c.riskRules)
	api.HandleFunc("POST /api/risk/backtest", c.riskBacktest)
	mux.Handle("/api/", c.auth(api))
	mux.Handle("/psp/", c.PSPHandler())
	return mux
}

// auth checks the bearer token, and for any change requires X-Admin-User.
func (c *Console) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		who, person := c.Users.Who(got)
		if person {
			// The credential decides who is acting; a header cannot change that.
			next.ServeHTTP(w, withActor(r, who))
			return
		}
		full := c.Users == nil && c.Token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(c.Token)) == 1
		readOnly := c.ReadToken != "" && r.Method == http.MethodGet && subtle.ConstantTimeCompare([]byte(got), []byte(c.ReadToken)) == 1
		// The proposal token can submit a proposal and nothing else.
		// It may also submit a spec for a bank onboarding: that records an attempt and
		// runs the conformance suite against the sandbox, and nothing else.
		propose := c.ProposeToken != "" && r.Method == http.MethodPost && (r.URL.Path == "/api/proposals" || r.URL.Path == "/api/risk/review" || isSpecPath(r.URL.Path)) &&
			subtle.ConstantTimeCompare([]byte(got), []byte(c.ProposeToken)) == 1
		if propose && !full {
			next.ServeHTTP(w, r)
			return
		}
		if !full && !readOnly {
			fail(w, http.StatusUnauthorized, "missing or wrong admin token")
			return
		}
		if r.Method != http.MethodGet && user(r) == "" {
			fail(w, http.StatusBadRequest, "X-Admin-User is required for changes")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func user(r *http.Request) string {
	if who, ok := r.Context().Value(actorKey{}).(string); ok {
		return who
	}
	return strings.TrimSpace(r.Header.Get("X-Admin-User"))
}

func send(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if s := reflect.ValueOf(v); s.Kind() == reflect.Slice && s.IsNil() {
		v = []struct{}{} // an empty list is [], not null, whatever the store returned
	}
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// failErr maps dispute errors to status codes; anything else is a 500.
func failErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, dispute.ErrNotFound), errors.Is(err, dispute.ErrUnknownTxn):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, dispute.ErrBadState), errors.Is(err, dispute.ErrSamePerson), errors.Is(err, dispute.ErrBadDecision):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, proposal.ErrNotFound), errors.Is(err, incident.ErrNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, proposal.ErrRunFailed):
		fail(w, http.StatusBadGateway, err.Error())
	case errors.Is(err, proposal.ErrInvalid):
		fail(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, proposal.ErrAgentDecider):
		fail(w, http.StatusForbidden, err.Error())
	case errors.Is(err, proposal.ErrRateLimited):
		fail(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, proposal.ErrSubjectGone), errors.Is(err, proposal.ErrConflict), errors.Is(err, proposal.ErrNotPending),
		errors.Is(err, proposal.ErrStale), errors.Is(err, proposal.ErrExpired), errors.Is(err, proposal.ErrAlready):
		fail(w, http.StatusConflict, err.Error())
	default:
		fail(w, http.StatusInternalServerError, err.Error())
	}
}

func newStrictDecoder(r *http.Request) *json.Decoder {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec
}

// readStrictJSON is readJSON that also refuses fields the handler does not know.
func readStrictJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "bad JSON: "+err.Error())
		return false
	}
	return true
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "bad JSON: "+err.Error())
		return false
	}
	return true
}

// txnJSON is a transaction as the console shows it: the state by name.
type txnJSON struct {
	TxnID       string
	State       string
	Seq         int64
	Amount      int64
	Remitter    string
	Beneficiary string
	PSP         string
	Agent       string `json:",omitempty"`
	UpdatedAt   time.Time
}

func present(v reconciliation.View) txnJSON {
	return txnJSON{v.TxnID, v.State.String(), v.Seq, v.Amount, v.Remitter, v.Beneficiary, v.PSP, v.Agent, v.UpdatedAt}
}

func (c *Console) allTxns() []reconciliation.View {
	vs := c.Proj.Between(time.Time{}, c.Now().Add(24*time.Hour))
	sort.Slice(vs, func(i, j int) bool { return vs[i].UpdatedAt.After(vs[j].UpdatedAt) })
	return vs
}

func (c *Console) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	states := map[string]int{}
	vs := c.allTxns()
	for _, v := range vs {
		states[v.State.String()]++
	}
	exc, err := c.Exceptions.List(ctx, reconciliation.StatusOpen)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	disp := map[string]int{}
	ds, err := c.Disputes.List(ctx, "")
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	for _, d := range ds {
		disp[string(d.Status)]++
	}
	cyc, err := c.Cycles.ClosedCycles(ctx, 1000)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	send(w, map[string]any{
		"txns": len(vs), "txnsByState": states,
		"openExceptions": len(exc), "disputesByStatus": disp,
		"closedCycles":  len(cyc),
		"notifyPending": c.Notify.Pending(), "notifyDead": len(c.Notify.DeadLetters()),
	})
}

func (c *Console) txns(w http.ResponseWriter, r *http.Request) {
	state, limit := r.URL.Query().Get("state"), 100
	agentsOnly := r.URL.Query().Get("agent") == "only" // payments AI agents asked for (ADR-093)
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 1000 {
		limit = n
	}
	out := []txnJSON{}
	for _, v := range c.allTxns() {
		if (state == "" || v.State.String() == state) && (!agentsOnly || v.Agent != "") {
			out = append(out, present(v))
			if len(out) == limit {
				break
			}
		}
	}
	send(w, out)
}

func (c *Console) txn(w http.ResponseWriter, r *http.Request) {
	v, ok := c.Proj.Get(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, "no such transaction")
		return
	}
	send(w, present(v))
}

// steps returns a transaction's state changes in order.
func (c *Console) steps(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := c.Proj.Get(id); !ok {
		fail(w, http.StatusNotFound, "no such transaction")
		return
	}
	send(w, c.Proj.Steps(id))
}

func (c *Console) exceptions(w http.ResponseWriter, r *http.Request) {
	out, err := c.Exceptions.List(r.Context(), reconciliation.Status(r.URL.Query().Get("status")))
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	send(w, out)
}

func (c *Console) reconcile(w http.ResponseWriter, r *http.Request) {
	var in struct{ From, To time.Time }
	if r.ContentLength != 0 && !readJSON(w, r, &in) {
		return
	}
	if in.To.IsZero() {
		in.To = c.Now()
	}
	if in.From.IsZero() {
		in.From = in.To.Add(-24 * time.Hour)
	}
	s, err := c.Recon.Run(r.Context(), in.From, in.To)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	send(w, s)
}

func (c *Console) autoResolve(w http.ResponseWriter, r *http.Request) {
	n, err := c.Recon.AutoResolve(r.Context())
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	send(w, map[string]int{"attempted": n})
}

func (c *Console) disputes(w http.ResponseWriter, r *http.Request) {
	out, err := c.Disputes.List(r.Context(), dispute.Status(r.URL.Query().Get("status")))
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, out)
}

func (c *Console) dispute(w http.ResponseWriter, r *http.Request) {
	d, err := c.Disputes.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, d)
}

func (c *Console) raise(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TxnID  string `json:"txnId"`
		Reason string `json:"reason"`
		Note   string `json:"note"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	d, err := c.Disputes.Raise(r.Context(), dispute.RaiseRequest{
		TxnID: in.TxnID, Reason: dispute.Reason(in.Reason), RaisedBy: user(r), Note: in.Note})
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, d)
}

func (c *Console) triage(w http.ResponseWriter, r *http.Request) {
	d, err := c.Disputes.Triage(r.Context(), r.PathValue("id"))
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, d)
}

func (c *Console) decide(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Outcome string `json:"outcome"`
		Remedy  string `json:"remedy"`
		Note    string `json:"note"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	d, err := c.Disputes.Decide(r.Context(), r.PathValue("id"), dispute.Decision{
		Outcome: dispute.Outcome(in.Outcome), Remedy: dispute.Remedy(in.Remedy), By: user(r), Note: in.Note})
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, d)
}

func (c *Console) confirmRefund(w http.ResponseWriter, r *http.Request) {
	d, err := c.Disputes.ConfirmRefund(r.Context(), r.PathValue("id"), user(r))
	if err != nil {
		failErr(w, err)
		return
	}
	send(w, d)
}

func (c *Console) cycles(w http.ResponseWriter, r *http.Request) {
	out, err := c.Cycles.ClosedCycles(r.Context(), 100)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	send(w, out)
}

func (c *Console) closeCycles(w http.ResponseWriter, r *http.Request) {
	out, err := c.Settle.CloseDue(context.WithoutCancel(r.Context()))
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	send(w, out)
}

func (c *Console) dead(w http.ResponseWriter, _ *http.Request) { send(w, c.Notify.DeadLetters()) }
