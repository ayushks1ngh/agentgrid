// Package mcp serves the tool registry as a Model Context Protocol server:
// JSON-RPC 2.0 with initialize, ping, tools/list and tools/call, over HTTP
// (one POST per request, bearer credential) or stdio (newline-delimited).
// Every call is authenticated, authorised and audited before it runs.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/model"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/runtime"
	"github.com/ayushks1ngh/npci/agent/tools"
)

const protocolVersion = "2025-03-26"

// Server ties a registry to a policy and an audit sink.
type Server struct {
	Tools  *tools.Registry
	Policy policy.Policy
	Audit  audit.Sink
	Now    func() time.Time
	// Timeout bounds one tool call.
	Timeout time.Duration
	// Instructions maps an agent's Profile to the standing instruction it works
	// under when asked something. The limits that matter are enforced by code.
	Instructions map[string]string
	// Fingerprinter names the configuration an agent is running (model,
	// instructions, tools), and every propose call carries it, so a proposal
	// says which configuration made it (ADR-030). Nil leaves it empty.
	Fingerprinter func(id policy.Identity) string
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const (
	errParse    = -32700
	errInvalid  = -32600
	errMethod   = -32601
	errParams   = -32602
	errInternal = -32603
)

// ServeHTTP takes one JSON-RPC request per POST. The credential is the bearer token.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	cred := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, err := s.Policy.Authenticate(r.Context(), cred)
	if err != nil {
		code := http.StatusUnauthorized
		if errors.Is(err, policy.ErrKilled) {
			code = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), code)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	out := s.handle(r.Context(), id, body)
	if out == nil { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

// ServeStdio serves one agent on a pipe. The credential is checked once, at
// start; the kill switch is still checked on every call by Authorize.
func (s *Server) ServeStdio(ctx context.Context, credential string, in io.Reader, out io.Writer) error {
	id, err := s.Policy.Authenticate(ctx, credential)
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if b := s.handle(ctx, id, []byte(line)); b != nil {
			if _, err := out.Write(append(b, '\n')); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

func (s *Server) handle(ctx context.Context, id policy.Identity, body []byte) []byte {
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		return marshal(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{errParse, "parse error"}})
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		return marshal(response{JSONRPC: "2.0", ID: nullID(req.ID), Error: &rpcError{errInvalid, "invalid request"}})
	}
	if len(req.ID) == 0 { // notification: no reply
		return nil
	}
	res := response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		res.Result = map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": "openupi-agent", "version": "0.1.0"},
		}
	case "ping":
		res.Result = map[string]any{}
	case "tools/list":
		res.Result = map[string]any{"tools": s.list(ctx, id)}
	case "tools/call":
		res.Result, res.Error = s.call(ctx, id, req.Params)
	default:
		res.Error = &rpcError{errMethod, "no such method"}
	}
	return marshal(res)
}

// list shows only the tools this agent may call.
func (s *Server) list(ctx context.Context, id policy.Identity) []map[string]any {
	out := []map[string]any{}
	for _, t := range s.Tools.List() {
		if s.Policy.Authorize(ctx, id, t.Name, t.Effect) != nil {
			continue
		}
		out = append(out, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.Schema})
	}
	return out
}

func (s *Server) call(ctx context.Context, id policy.Identity, params json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
		return nil, &rpcError{errParams, "tools/call needs a name"}
	}
	text, isErr, err := s.Call(ctx, id, p.Name, p.Arguments)
	switch {
	case errors.Is(err, ErrNoSuchTool):
		return nil, &rpcError{errParams, "no such tool"}
	case errors.Is(err, ErrAuditUnavailable):
		return nil, &rpcError{errInternal, "audit unavailable"}
	case err != nil:
		return nil, &rpcError{errInvalid, err.Error()}
	}
	return textResult(text, isErr), nil
}

var (
	ErrNoSuchTool       = errors.New("mcp: no such tool")
	ErrAuditUnavailable = errors.New("mcp: audit unavailable")
)

// Call runs one tool for an authenticated agent: authorise, run, audit. A tool
// that fails is a result (isErr), not an error; an error means the call was
// refused, the tool does not exist, or it could not be audited.
func (s *Server) Call(ctx context.Context, id policy.Identity, name string, args json.RawMessage) (text string, isErr bool, err error) {
	rec := audit.Record{At: s.now(), Agent: id.ID, Tool: name, ArgsSHA256: audit.Digest(args)}
	record := func(outcome, reason string) error {
		rec.Outcome, rec.Reason = outcome, reason
		if err := s.Audit.Write(rec); err != nil {
			return ErrAuditUnavailable
		}
		return nil
	}

	t, gerr := s.Tools.Get(name)
	if gerr != nil {
		if aerr := record("denied", "unknown tool"); aerr != nil {
			return "", false, aerr
		}
		return "", false, ErrNoSuchTool
	}
	if perr := s.Policy.Authorize(ctx, id, t.Name, t.Effect); perr != nil {
		if aerr := record("denied", perr.Error()); aerr != nil {
			return "", false, aerr
		}
		return "", false, perr
	}

	// A tool that records a suggestion must have its attempt on record before it
	// runs: if the audit cannot be written, it does not run at all.
	if t.Effect != policy.Read {
		if aerr := s.Audit.Write(audit.Record{At: rec.At, Agent: id.ID, Tool: name, ArgsSHA256: rec.ArgsSHA256, Outcome: "started"}); aerr != nil {
			return "", false, ErrAuditUnavailable
		}
	}

	timeout := s.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	callCtx := tools.WithAgent(ctx, id.ID)
	if s.Fingerprinter != nil {
		callCtx = tools.WithFingerprint(callCtx, s.Fingerprinter(id))
	}
	cctx, cancel := context.WithTimeout(callCtx, timeout)
	defer cancel()
	v, rerr := t.Run(cctx, args)
	if rerr != nil {
		if aerr := record("error", rerr.Error()); aerr != nil {
			return "", false, aerr
		}
		// A tool failure is a result the model can read, not a protocol error.
		return toolMessage(rerr), true, nil
	}
	if aerr := record("ok", ""); aerr != nil {
		return "", false, aerr
	}
	b, _ := json.Marshal(v)
	return string(b), false, nil
}

// Session is one agent's view of the tools, for the runtime.
type Session struct {
	S  *Server
	ID policy.Identity
}

// Specs lists only the tools this agent may call.
func (a Session) Specs(ctx context.Context) []model.ToolSpec {
	var out []model.ToolSpec
	for _, t := range a.S.Tools.List() {
		if a.S.Policy.Authorize(ctx, a.ID, t.Name, t.Effect) == nil {
			out = append(out, model.ToolSpec{Name: t.Name, Description: t.Description, Schema: t.Schema})
		}
	}
	return out
}

func (a Session) Call(ctx context.Context, name string, args json.RawMessage) (string, bool, error) {
	return a.S.Call(ctx, a.ID, name, args)
}

// Ask runs a question for an authenticated agent and records that it was asked
// (a digest of the question, as for tool arguments).
func (s *Server) Ask(ctx context.Context, id policy.Identity, m model.Model, question string, lim runtime.Limits) (runtime.Answer, error) {
	if err := s.Policy.Authorize(ctx, id, AskTool, policy.Read); err != nil {
		s.Audit.Write(audit.Record{At: s.now(), Agent: id.ID, Tool: AskTool, ArgsSHA256: audit.Digest([]byte(question)), Outcome: "denied", Reason: err.Error()})
		return runtime.Answer{}, err
	}
	if err := s.Audit.Write(audit.Record{At: s.now(), Agent: id.ID, Tool: AskTool, ArgsSHA256: audit.Digest([]byte(question)), Outcome: "ok"}); err != nil {
		return runtime.Answer{}, ErrAuditUnavailable
	}
	if lim.System == "" {
		lim.System = s.Instructions[id.Profile] // empty for no profile: the runtime's default
	}
	return runtime.Run(ctx, m, Session{S: s, ID: id}, question, lim)
}

// AskTool is the pseudo-tool name an agent needs on its list to use Ask.
const AskTool = "ask"

func toolMessage(err error) string {
	switch {
	case errors.Is(err, tools.ErrNotFound):
		return "not found"
	case errors.Is(err, tools.ErrBadArgs):
		return err.Error()
	case errors.As(err, new(*tools.ProposalError)):
		return err.Error() // written by the back office, safe to show
	default:
		return "the tool failed"
	}
}

func textResult(text string, isErr bool) map[string]any {
	return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": isErr}
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func nullID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func marshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":null,"error":{"code":%d,"message":"encode"}}`, errInternal))
	}
	return b
}
