package mcp

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
)

// AskHandler serves POST /ask {"question": "..."} for an agent that has the
// pseudo-tool "ask" on its list. It takes the same bearer credential as the
// MCP endpoint, so identity, policy, kill switch and audit are the same ones.
// At most MaxConcurrent questions run at once; more get 429, because each one
// costs model tokens.
type AskHandler struct {
	Server        *Server
	Model         model.Model
	Limits        runtime.Limits
	MaxConcurrent int

	sem chan struct{}
}

type askRequest struct {
	Question string `json:"question"`
}

type askResponse struct {
	Answer    string   `json:"answer"`
	Steps     int      `json:"steps"`
	ToolCalls []string `json:"toolCalls"`
	Tokens    struct {
		Input  int `json:"input"`
		Output int `json:"output"`
	} `json:"tokens"`
}

func (h *AskHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	cred := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, err := h.Server.Policy.Authenticate(r.Context(), cred)
	if err != nil {
		code := http.StatusUnauthorized
		if errors.Is(err, policy.ErrKilled) {
			code = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), code)
		return
	}
	var in askRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil || strings.TrimSpace(in.Question) == "" {
		http.Error(w, `send {"question": "..."} (at most 8 KB)`, http.StatusBadRequest)
		return
	}
	if h.sem == nil {
		n := h.MaxConcurrent
		if n <= 0 {
			n = 4
		}
		h.sem = make(chan struct{}, n)
	}
	select {
	case h.sem <- struct{}{}:
		defer func() { <-h.sem }()
	default:
		http.Error(w, "too many questions at once; try again shortly", http.StatusTooManyRequests)
		return
	}

	ans, err := h.Server.Ask(r.Context(), id, h.Model, in.Question, h.Limits)
	switch {
	case errors.Is(err, policy.ErrKilled):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	case errors.Is(err, policy.ErrDenied), errors.Is(err, policy.ErrUnauthenticated):
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	case errors.Is(err, ErrAuditUnavailable):
		http.Error(w, "audit unavailable", http.StatusInternalServerError)
		return
	case errors.Is(err, runtime.ErrRefused), errors.Is(err, runtime.ErrTruncated), errors.Is(err, runtime.ErrLimit):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	case err != nil:
		// Do not pass a provider's error text on to the caller.
		http.Error(w, "the model is unavailable", http.StatusBadGateway)
		return
	}
	var out askResponse
	out.Answer, out.Steps, out.ToolCalls = ans.Text, ans.Steps, ans.ToolCalls
	if out.ToolCalls == nil {
		out.ToolCalls = []string{}
	}
	out.Tokens.Input, out.Tokens.Output = ans.Usage.InputTokens, ans.Usage.OutputTokens
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
