package mcp

import (
	"context"
	"testing"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
)

type seesSystem struct{ system string }

func (s *seesSystem) Generate(_ context.Context, r model.Request) (model.Reply, error) {
	s.system = r.System
	return model.Reply{Stop: model.StopEnd, Message: model.Message{Role: model.Assistant, Blocks: []model.Block{{Text: "ok"}}}}, nil
}

func TestAnAgentWithAProfileIsAskedUnderItsOwnInstruction(t *testing.T) {
	pol, err := policy.New(policy.File{Agents: []policy.AgentConfig{
		{ID: "author", TokenSHA256: policy.HashToken("a"), Level: policy.L2, Tools: []string{AskTool}, Profile: "risk-author"},
		{ID: "plain", TokenSHA256: policy.HashToken("p"), Level: policy.L1, Tools: []string{AskTool}},
		{ID: "unknown-profile", TokenSHA256: policy.HashToken("u"), Level: policy.L1, Tools: []string{AskTool}, Profile: "nope"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Tools: tools.NewRegistry(), Policy: pol, Audit: &audit.Memory{}, Instructions: map[string]string{"risk-author": "WRITE RISK RULES"}}
	ctx := context.Background()
	for token, want := range map[string]string{"a": "WRITE RISK RULES", "p": runtime.System, "u": runtime.System} {
		id, err := pol.Authenticate(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		m := &seesSystem{}
		if _, err := srv.Ask(ctx, id, m, "hello", runtime.Limits{}); err != nil {
			t.Fatal(err)
		}
		if m.system != want {
			t.Errorf("%s: system %q, want %q", token, m.system, want)
		}
	}
}
