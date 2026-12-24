package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/agent/policy"
)

// ProposalError is a refusal from the back office that is safe to show the
// model as it is: its text is written by the back office, not by a customer.
type ProposalError struct{ Msg string }

func (e *ProposalError) Error() string { return e.Msg }

// ProposalRequest is what a propose tool sends. Agent is always the
// authenticated agent's id, taken from the call context, never from the model.
type ProposalRequest struct {
	Agent     string `json:"agent"`
	Kind      string `json:"kind"`
	SubjectID string `json:"subjectId"`
	Action    string `json:"action"`
	Remedy    string `json:"remedy,omitempty"`
	Advice    string `json:"advice,omitempty"`
	Runbook   string `json:"runbook,omitempty"`
	Payload   string `json:"payload,omitempty"`
	Rationale string `json:"rationale"`
	// Fingerprint is the agent's configuration, from the server, not the model.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// ProposalResult is what the back office answers.
type ProposalResult struct {
	ID      string `json:"proposalId"`
	Status  string `json:"status"`
	Rules   string `json:"rulesBasedTriage"` // AGREES, DIFFERS or NONE
	Created bool   `json:"created"`          // false: the same suggestion was already waiting
	Note    string `json:"note"`
}

// Proposer submits a proposal. It is a different interface from Console on
// purpose: Console can only read, and only this can write, and only the one
// thing: add a suggestion that waits for a person.
type Proposer interface {
	Propose(ctx context.Context, r ProposalRequest) (ProposalResult, error)
}

// HTTPProposer posts to the back office with the proposal token, which the
// back office accepts for POST /api/proposals and nothing else.
type HTTPProposer struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

func (h HTTPProposer) Propose(ctx context.Context, r ProposalRequest) (ProposalResult, error) {
	body, _ := json.Marshal(r)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.BaseURL, "/")+"/api/proposals", bytes.NewReader(body))
	if err != nil {
		return ProposalResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	req.Header.Set("Content-Type", "application/json")
	cl := h.Client
	if cl == nil {
		cl = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := cl.Do(req)
	if err != nil {
		return ProposalResult{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var p struct{ ID, Status, Rules string }
		if err := json.Unmarshal(raw, &p); err != nil {
			return ProposalResult{}, err
		}
		res := ProposalResult{ID: p.ID, Status: p.Status, Rules: p.Rules, Created: resp.StatusCode == http.StatusCreated}
		res.Note = "recorded; a person must approve it before anything happens"
		if !res.Created {
			res.Note = "the same suggestion was already waiting for a person; nothing new was recorded"
		}
		return res, nil
	case http.StatusBadRequest, http.StatusConflict, http.StatusNotFound, http.StatusTooManyRequests:
		var e struct{ Error string }
		json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return ProposalResult{}, &ProposalError{Msg: "not recorded: " + e.Error}
	}
	return ProposalResult{}, fmt.Errorf("back office answered %d", resp.StatusCode)
}

const rationaleSchema = `{"type":"string","minLength":1,"maxLength":600}`

// Proposing returns the tools that record suggestions through p.
func Proposing(p Proposer) []Tool {
	return []Tool{
		{
			Name: "propose_dispute_decision", Effect: policy.Propose,
			Schema:      json.RawMessage(`{"type":"object","properties":{"disputeId":{"type":"string"},"decision":{"type":"string","enum":["UPHOLD","REJECT"]},"remedy":{"type":"string","enum":["SETTLEMENT_ADJUSTMENT","REMITTER_REFUND"]},"rationale":` + rationaleSchema + `},"required":["disputeId","decision","rationale"],"additionalProperties":false}`),
			Description: "Suggest a ruling on a dispute that has already been triaged (status INVESTIGATING). This only records a suggestion: a person decides, and nothing happens until they approve. Give the evidence you relied on in the rationale, and say so plainly if you disagree with the rules-based recommendation. Omit remedy to use the one triage found.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					DisputeID string `json:"disputeId"`
					Decision  string `json:"decision"`
					Remedy    string `json:"remedy"`
					Rationale string `json:"rationale"`
				}
				if err := decode(args, &in); err != nil || in.DisputeID == "" {
					return nil, ErrBadArgs
				}
				action := map[string]string{"UPHOLD": "DECIDE_UPHOLD", "REJECT": "DECIDE_REJECT"}[in.Decision]
				if action == "" {
					return nil, fmt.Errorf("%w: decision must be UPHOLD or REJECT", ErrBadArgs)
				}
				return p.Propose(ctx, ProposalRequest{Agent: AgentFrom(ctx), Fingerprint: FingerprintFrom(ctx), Kind: "dispute", SubjectID: in.DisputeID,
					Action: action, Remedy: in.Remedy, Rationale: in.Rationale})
			},
		},
		{
			Name: "propose_runbook", Effect: policy.Propose,
			Schema:      json.RawMessage(`{"type":"object","properties":{"incidentId":{"type":"string"},"runbookId":{"type":"string"},"rationale":` + rationaleSchema + `},"required":["incidentId","runbookId","rationale"],"additionalProperties":false}`),
			Description: "Suggest running one catalogued runbook for an open incident. This only records a suggestion: a person approves it (two different people if it restarts something) and the system runs the runbook's fixed steps. You cannot create or change runbooks. Use list_runbooks with the incident id to see which ones fit.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					IncidentID string `json:"incidentId"`
					RunbookID  string `json:"runbookId"`
					Rationale  string `json:"rationale"`
				}
				if err := decode(args, &in); err != nil || in.IncidentID == "" || in.RunbookID == "" {
					return nil, ErrBadArgs
				}
				return p.Propose(ctx, ProposalRequest{Agent: AgentFrom(ctx), Fingerprint: FingerprintFrom(ctx), Kind: "incident", SubjectID: in.IncidentID,
					Action: "RUN_RUNBOOK", Runbook: in.RunbookID, Rationale: in.Rationale})
			},
		},
		{
			Name: "propose_risk_rules", Effect: policy.Propose,
			Schema:      json.RawMessage(`{"type":"object","properties":{"rules":{"type":"string","minLength":2,"maxLength":65536,"description":"the complete next rule set as a JSON document in a string, with version one higher than the one in force"},"rationale":` + rationaleSchema + `},"required":["rules","rationale"],"additionalProperties":false}`),
			Description: "Suggest the next version of the risk rules. The back office tests it on replayed past payments itself (so test it first with backtest_risk_rules), refuses it if it would have stopped too many payments that succeeded or breaks a limit, and otherwise records it for two people to approve. Nothing changes until they do. Give the evidence you relied on in the rationale.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					Rules     string `json:"rules"`
					Rationale string `json:"rationale"`
				}
				if err := decode(args, &in); err != nil || in.Rules == "" {
					return nil, ErrBadArgs
				}
				return p.Propose(ctx, ProposalRequest{Agent: AgentFrom(ctx), Fingerprint: FingerprintFrom(ctx), Kind: "risk", SubjectID: "risk-rules", Action: "PUBLISH_RISK_RULES",
					Payload: in.Rules, Rationale: in.Rationale})
			},
		},
		{
			Name: "propose_exception_advice", Effect: policy.Propose,
			Schema:      json.RawMessage(`{"type":"object","properties":{"exceptionId":{"type":"string"},"advice":{"type":"string","enum":["WAIT","CONTACT_BANK","ESCALATE","LIKELY_BENIGN","NEEDS_INFO"]},"rationale":` + rationaleSchema + `},"required":["exceptionId","advice","rationale"],"additionalProperties":false}`),
			Description: "Suggest what a person should do about an open reconciliation exception. This changes nothing: it adds a note for a person to read. Choose WAIT only if the switch or banks will resolve it by themselves.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					ExceptionID string `json:"exceptionId"`
					Advice      string `json:"advice"`
					Rationale   string `json:"rationale"`
				}
				if err := decode(args, &in); err != nil || in.ExceptionID == "" {
					return nil, ErrBadArgs
				}
				return p.Propose(ctx, ProposalRequest{Agent: AgentFrom(ctx), Fingerprint: FingerprintFrom(ctx), Kind: "exception", SubjectID: in.ExceptionID,
					Action: "ADVISE", Advice: in.Advice, Rationale: in.Rationale})
			},
		},
	}
}

// ProposalOut is a proposal as an agent may see it. The rationale (an agent's
// own earlier text) is left out so that one agent's words are never another
// agent's instructions.
type ProposalOut struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	SubjectID  string    `json:"subjectId"`
	Action     string    `json:"action"`
	Advice     string    `json:"advice,omitempty"`
	Runbook    string    `json:"runbook,omitempty"`
	Required   int       `json:"approvalsRequired,omitempty"`
	Approved   int       `json:"approvalsSoFar,omitempty"`
	Status     string    `json:"status"`
	Rules      string    `json:"rulesBasedTriage"`
	ProposedBy string    `json:"proposedBy"`
	ProposedAt time.Time `json:"proposedAt"`
}

type proposalView struct {
	ID, Kind, SubjectID, Action, Advice, Runbook, Status, Rules, ProposedBy string
	Required                                                                int
	Approvals                                                               []string
	ProposedAt                                                              time.Time
}

// ProposalViews lists proposals through the console (read only).
func ProposalViews(ctx context.Context, c Console, status string) ([]ProposalOut, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	var vs []proposalView
	if err := c.Get(ctx, "/api/proposals", q, &vs); err != nil {
		return nil, err
	}
	out := make([]ProposalOut, 0, len(vs))
	for _, v := range vs {
		out = append(out, ProposalOut{ID: v.ID, Kind: v.Kind, SubjectID: v.SubjectID, Action: v.Action, Advice: v.Advice, Runbook: v.Runbook,
			Required: v.Required, Approved: len(v.Approvals), Status: v.Status, Rules: v.Rules, ProposedBy: v.ProposedBy, ProposedAt: v.ProposedAt})
	}
	return out, nil
}

// ListProposals is the read tool that shows what is already waiting or decided,
// so an agent does not repeat itself.
func ListProposals(c Console) Tool {
	return Tool{
		Name: "list_proposals", Effect: policy.Read,
		Schema:      json.RawMessage(`{"type":"object","properties":{"status":{"type":"string","enum":["PENDING","APPROVED","REJECTED","EXPIRED","STALE","FAILED"]}},"additionalProperties":false}`),
		Description: "List proposals agents have made and what people decided. Check this before proposing, so you do not repeat a suggestion that is waiting or was refused.",
		Run: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				Status string `json:"status"`
			}
			if err := decode(args, &in); err != nil {
				return nil, err
			}
			return ProposalViews(ctx, c, in.Status)
		},
	}
}
