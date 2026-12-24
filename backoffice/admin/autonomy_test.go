package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/autonomy"
	"github.com/ayushks1ngh/npci/backoffice/proposal"
)

const fpA = "fingerprint-aaaaaaaaaaaaaaaaaaaaaaaa"

func autonomyConsole(t *testing.T) (*Console, *httptest.Server, *proposal.Memory) {
	c, _ := newConsole(t)
	ps := proposal.NewMemory()
	svc := proposal.New(proposal.Config{}, ps, c.Disputes, c.Exceptions, c.Now)
	c.Proposals = svc
	c.Autonomy = &autonomy.Controller{Store: autonomy.NewMemory(), Proposals: svc, Disputes: c.Disputes, Now: c.Now,
		Gate: autonomy.Gate{Window: 30 * 24 * time.Hour, MinDecided: 5, MinApproval: 0.8, MinWilsonLower: 0.5, EvalMaxAge: 24 * time.Hour, MinEvalCases: 2, MinEvalRate: 0.9, MinAbstainRate: 1},
		Caps: autonomy.DefaultCaps()}
	c.ProposeToken, c.ReadToken = proposeTok, readTok
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return c, srv, ps
}

func seedDecided(t *testing.T, c *Console, ps *proposal.Memory, n int) {
	for i := 0; i < n; i++ {
		p := proposal.Proposal{ID: fmt.Sprintf("S%d", i), Kind: proposal.SubjectException, SubjectID: fmt.Sprintf("S%d", i), Action: proposal.ActionAdvise, Advice: proposal.AdviceWait,
			ProposedBy: "agent:a", ProposedAt: c.Now().Add(-time.Hour), Status: proposal.StatusPending, Fingerprint: fpA, Rationale: "x", Required: 1}
		ps.Create(context.Background(), p)
		p.Status, p.DecidedBy, p.DecidedAt = proposal.StatusApproved, "asha", c.Now()
		ps.Swap(context.Background(), p, proposal.StatusPending)
	}
}

func TestAutonomyThroughTheConsole(t *testing.T) {
	c, srv, ps := autonomyConsole(t)
	cap := "/api/autonomy/capabilities/exception_advice"
	eval := map[string]any{"fingerprint": fpA, "model": "m", "byCapability": map[string]any{"exception_advice": map[string]any{"cases": 4, "passed": 4, "abstentions": 1, "abstentionsPassed": 1}}}

	// Everything starts at review, with the gate unmet and reasons given.
	code, out := call(t, srv, "GET", "/api/autonomy", "", nil, readTok)
	if code != http.StatusOK {
		t.Fatalf("%d %v", code, out)
	}
	caps := out["capabilities"].([]any)
	first := caps[1].(map[string]any) // dispute_reject, exception_advice, ...
	if first["Level"] == nil || first["Gate"].(map[string]any)["Met"] != false {
		t.Fatalf("%v", caps)
	}
	if code, _ := call(t, srv, "POST", cap+"/promote", "asha", nil, adminTok); code != http.StatusConflict {
		t.Fatalf("promoting with nothing behind it: %d", code)
	}

	// The agent's and the read token cannot do any of it.
	seedDecided(t, c, ps, 8)
	for _, tok := range []string{proposeTok, readTok} {
		for _, p := range []string{cap + "/promote", cap + "/demote", "/api/autonomy/evals", "/api/autonomy/actions/P1/flag"} {
			if code, _ := call(t, srv, "POST", p, "asha", eval, tok); code != http.StatusUnauthorized {
				t.Errorf("%s with %s: %d", p, tok, code)
			}
		}
	}
	// An evaluation: only people register one, and impossible counts are refused.
	if code, _ := call(t, srv, "POST", "/api/autonomy/evals", "agent:x", eval, adminTok); code != http.StatusForbidden {
		t.Fatalf("an agent registering an evaluation: %d", code)
	}
	bad := map[string]any{"fingerprint": fpA, "byCapability": map[string]any{"exception_advice": map[string]any{"cases": 2, "passed": 3}}}
	if code, _ := call(t, srv, "POST", "/api/autonomy/evals", "asha", bad, adminTok); code != http.StatusBadRequest {
		t.Fatalf("passed more than the cases: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/autonomy/evals", "asha", map[string]any{"byCapability": map[string]any{}}, adminTok); code != http.StatusBadRequest {
		t.Fatalf("an empty report: %d", code)
	}
	if code, got := call(t, srv, "POST", "/api/autonomy/evals", "eli", eval, adminTok); code != http.StatusCreated || got["RegisteredBy"] != "eli" {
		t.Fatalf("%d %v", code, got)
	}

	// Two different people promote; one cannot twice; an agent cannot.
	if code, _ := call(t, srv, "POST", cap+"/promote", "agent:x", nil, adminTok); code != http.StatusForbidden {
		t.Fatalf("an agent promoting: %d", code)
	}
	if code, got := call(t, srv, "POST", cap+"/promote", "asha", nil, adminTok); code != http.StatusOK || got["Level"] != float64(2) {
		t.Fatalf("%d %v", code, got)
	}
	if code, _ := call(t, srv, "POST", cap+"/promote", "asha", nil, adminTok); code != http.StatusConflict {
		t.Fatalf("the same person twice: %d", code)
	}
	if code, got := call(t, srv, "POST", cap+"/promote", "ravi", map[string]any{"note": "ok"}, adminTok); code != http.StatusOK || got["Level"] != float64(3) || got["Fingerprint"] != fpA {
		t.Fatalf("%d %v", code, got)
	}
	// What can never be autonomous cannot be promoted, whatever its record.
	if code, _ := call(t, srv, "POST", "/api/autonomy/capabilities/dispute_uphold/promote", "asha", nil, adminTok); code != http.StatusBadRequest {
		t.Fatalf("an ineligible capability: %d", code)
	}
	// One person takes it back.
	if code, got := call(t, srv, "POST", cap+"/demote", "meera", map[string]any{"reason": "no"}, adminTok); code != http.StatusOK || got["Level"] != float64(2) {
		t.Fatalf("%d %v", code, got)
	}
	// Flagging an action that does not exist is a 404.
	if code, _ := call(t, srv, "POST", "/api/autonomy/actions/P-none/flag", "asha", map[string]any{"note": "x"}, adminTok); code != http.StatusNotFound {
		t.Fatalf("%d", code)
	}
	// A body with unknown fields is refused.
	if code, _ := call(t, srv, "POST", cap+"/promote", "asha", map[string]any{"level": 3}, adminTok); code != http.StatusBadRequest {
		t.Fatalf("%d", code)
	}
}

func TestAutonomyPageIsOffWhenNotConfigured(t *testing.T) {
	_, srv := newConsole(t)
	if code, _ := call(t, srv, "GET", "/api/autonomy", "", nil, "s3cret"); code != http.StatusNotFound {
		t.Fatalf("%d", code)
	}
}
