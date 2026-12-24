package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/tools"
)

type capture struct {
	agents []string
	reqs   []tools.ProposalRequest
}

func (c *capture) Propose(ctx context.Context, r tools.ProposalRequest) (tools.ProposalResult, error) {
	c.agents = append(c.agents, tools.AgentFrom(ctx))
	c.reqs = append(c.reqs, r)
	return tools.ProposalResult{ID: "P1", Status: "PENDING", Rules: "AGREES", Created: true}, nil
}

// failOn fails the Write of a record with the given outcome.
type failOn struct {
	audit.Memory
	outcome string
}

func (f *failOn) Write(r audit.Record) error {
	if r.Outcome == f.outcome {
		return errors.New("disk full")
	}
	return f.Memory.Write(r)
}

func proposeServer(t *testing.T, sink audit.Sink) (*Server, *capture) {
	t.Helper()
	pol, err := policy.New(policy.File{Agents: []policy.AgentConfig{
		{ID: "triage", TokenSHA256: policy.HashToken("t"), Level: policy.L2, Tools: []string{"propose_dispute_decision"}},
		{ID: "reader", TokenSHA256: policy.HashToken("r"), Level: policy.L1, Tools: []string{"propose_dispute_decision"}},
		{ID: "other", TokenSHA256: policy.HashToken("o"), Level: policy.L2, Tools: []string{"get_transaction"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cap := &capture{}
	reg := tools.NewRegistry()
	for _, tl := range tools.Proposing(cap) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{Tools: reg, Policy: pol, Audit: sink}, cap
}

const proposeArgs = `{"disputeId":"D1","decision":"REJECT","rationale":"both banks agree"}`

func TestAProposeToolNeedsLevelTwoAndAnAllowListEntry(t *testing.T) {
	aud := &audit.Memory{}
	srv, cap := proposeServer(t, aud)
	ctx := context.Background()
	for _, who := range []string{"reader", "other"} { // too low a level / not on the list
		id := policy.Identity{ID: who, Level: map[string]policy.Level{"reader": policy.L1, "other": policy.L2}[who]}
		if _, _, err := srv.Call(ctx, id, "propose_dispute_decision", []byte(proposeArgs)); !errors.Is(err, policy.ErrDenied) {
			t.Errorf("%s: %v", who, err)
		}
	}
	if len(cap.reqs) != 0 {
		t.Fatal("a denied agent's proposal reached the back office")
	}
	text, isErr, err := srv.Call(ctx, policy.Identity{ID: "triage", Level: policy.L2}, "propose_dispute_decision", []byte(proposeArgs))
	if err != nil || isErr || !strings.Contains(text, `"proposalId":"P1"`) {
		t.Fatalf("%q %v %v", text, isErr, err)
	}
	// The agent's name comes from the authenticated identity.
	if cap.agents[0] != "triage" || cap.reqs[0].Agent != "triage" {
		t.Fatalf("%v %+v", cap.agents, cap.reqs)
	}
	// Specs only list what the agent may call.
	if specs := (Session{S: srv, ID: policy.Identity{ID: "reader", Level: policy.L1}}).Specs(ctx); len(specs) != 0 {
		t.Fatalf("a level-1 agent is shown %d propose tools", len(specs))
	}
}

func TestTheAttemptIsOnRecordBeforeAProposeToolRunsAndNoAuditMeansNoRun(t *testing.T) {
	aud := &audit.Memory{}
	srv, cap := proposeServer(t, aud)
	if _, _, err := srv.Call(context.Background(), policy.Identity{ID: "triage", Level: policy.L2}, "propose_dispute_decision", []byte(proposeArgs)); err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, r := range aud.Recs {
		seq = append(seq, r.Outcome)
	}
	if strings.Join(seq, ",") != "started,ok" {
		t.Fatalf("audit order: %v", seq)
	}
	// If the first record cannot be written, the tool must not run.
	bad := &failOn{outcome: "started"}
	srv2, cap2 := proposeServer(t, bad)
	_, _, err := srv2.Call(context.Background(), policy.Identity{ID: "triage", Level: policy.L2}, "propose_dispute_decision", []byte(proposeArgs))
	if !errors.Is(err, ErrAuditUnavailable) || len(cap2.reqs) != 0 {
		t.Fatalf("%v, reached the back office %d times", err, len(cap2.reqs))
	}
	_ = cap
}

func TestTheServerStampsEachProposalWithTheCallingAgentsConfiguration(t *testing.T) {
	srv, cap := proposeServer(t, &audit.Memory{})
	srv.Fingerprinter = func(id policy.Identity) string { return "config-of-" + id.ID }
	if _, _, err := srv.Call(context.Background(), policy.Identity{ID: "triage", Level: policy.L2}, "propose_dispute_decision", []byte(proposeArgs)); err != nil {
		t.Fatal(err)
	}
	if cap.reqs[0].Fingerprint != "config-of-triage" {
		t.Fatalf("%+v", cap.reqs[0])
	}
}
