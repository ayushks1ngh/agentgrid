package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/agent/policy"
)

// RiskTester tests a proposed rule set on replayed history. It changes nothing.
type RiskTester interface {
	Test(ctx context.Context, rules string) (json.RawMessage, error)
}

// HTTPRiskTester posts to the back office with the proposal token, which the
// back office accepts for this one compute-only call.
type HTTPRiskTester struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

func (h HTTPRiskTester) Test(ctx context.Context, rules string) (json.RawMessage, error) {
	body, _ := json.Marshal(map[string]string{"rules": rules})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.BaseURL, "/")+"/api/risk/review", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	req.Header.Set("Content-Type", "application/json")
	cl := h.Client
	if cl == nil {
		cl = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusOK:
		return raw, nil
	case http.StatusBadRequest:
		var e struct{ Error string }
		json.Unmarshal(raw, &e)
		return nil, &ProposalError{Msg: "the rules do not parse: " + clip(e.Error, 600)}
	}
	return nil, &ProposalError{Msg: "the back office could not test the rules right now"}
}

// Risk returns the tools for drafting risk rules: two that read, one that tests
// a draft on replayed history (it changes nothing), and, through Proposing, the
// one that suggests it.
func Risk(c Console, t RiskTester) []Tool {
	return []Tool{
		{
			Name: "get_risk_rules", Effect: policy.Read,
			Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			Description: "The risk rules in force: their version and each rule. A proposal must be exactly one version higher.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				if err := decode(args, &struct{}{}); err != nil {
					return nil, err
				}
				var out struct {
					Version int
					Rules   json.RawMessage
				}
				if err := c.Get(ctx, "/api/risk/rules", nil, &out); err != nil {
					return nil, err
				}
				return map[string]any{"version": out.Version, "rules": out.Rules}, nil
			},
		},
		{
			Name: "get_replay_stats", Effect: policy.Read,
			Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			Description: "A summary of recent payments: how many, amount percentiles, which payee handles are busiest, and the most attempts one payer made in a minute. Addresses are pseudonymised: a rule can match a handle (\"*@badbank\") but not a particular person.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				if err := decode(args, &struct{}{}); err != nil {
					return nil, err
				}
				var out json.RawMessage
				if err := c.Get(ctx, "/api/risk/replay-stats", nil, &out); err != nil {
					return nil, err
				}
				return out, nil
			},
		},
		{
			Name: "backtest_risk_rules", Effect: policy.Read,
			Schema:      json.RawMessage(`{"type":"object","properties":{"rules":{"type":"string","minLength":2,"maxLength":65536,"description":"a complete rule set as a JSON document in a string"}},"required":["rules"],"additionalProperties":false}`),
			Description: "Test a draft rule set on replayed past payments without proposing it. Returns what it would have declined, how many payments that succeeded it would have stopped, which rules did it, examples, and any limit it breaks. The back office repeats this test when you propose.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					Rules string `json:"rules"`
				}
				if err := decode(args, &in); err != nil || in.Rules == "" {
					return nil, ErrBadArgs
				}
				return t.Test(ctx, in.Rules)
			},
		},
	}
}
