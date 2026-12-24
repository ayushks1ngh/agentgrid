// Package tools is the registry of things an agent can do (ADR-021, ADR-026).
// Each tool declares its effect. Read tools look things up; propose tools record
// a suggestion that a person must approve; nothing here can act on its own.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/ayushks1ngh/npci/agent/policy"
)

// Tool is one callable capability. Schema is a JSON Schema for its arguments.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
	Effect      policy.Effect
	Run         func(ctx context.Context, args json.RawMessage) (any, error)
}

var (
	ErrUnknownTool = errors.New("tools: no such tool")
	ErrBadArgs     = errors.New("tools: bad arguments")
)

// Registry holds tools by name.
type Registry struct{ byName map[string]Tool }

func NewRegistry() *Registry { return &Registry{byName: map[string]Tool{}} }

// Register adds a tool. Read and propose tools are accepted. A tool that acts
// by itself is refused: it needs its own ADR, because nothing in this registry
// puts a person between the agent and the effect.
func (r *Registry) Register(t Tool) error {
	if t.Name == "" || t.Run == nil || len(t.Schema) == 0 {
		return errors.New("tools: a tool needs a name, a schema and a Run")
	}
	if t.Effect != policy.Read && t.Effect != policy.Propose {
		return fmt.Errorf("tools: %s has effect %q; only read and propose tools are allowed (ADR-021, ADR-026)", t.Name, t.Effect)
	}
	if _, dup := r.byName[t.Name]; dup {
		return fmt.Errorf("tools: %s registered twice", t.Name)
	}
	r.byName[t.Name] = t
	return nil
}

// RegisterUnderMandate adds a tool that acts, but only inside a mandate the payer gave their own
// bank, with their PIN, which the bank holds and checks on every use (ADR-087, ADR-091): an AI
// agent paying from its reserve. The person is not asked again per call because they already
// decided the limits, and the bank, not this registry or the agent, enforces them. Nothing else
// may use this: a tool that acts with no such mandate still needs its own ADR.
func (r *Registry) RegisterUnderMandate(t Tool, mandate string) error {
	if t.Effect != policy.Act || mandate == "" {
		return errors.New("tools: RegisterUnderMandate is for act tools bounded by a named bank-held mandate")
	}
	if t.Name == "" || t.Run == nil || len(t.Schema) == 0 {
		return errors.New("tools: a tool needs a name, a schema and a Run")
	}
	if _, dup := r.byName[t.Name]; dup {
		return fmt.Errorf("tools: %s registered twice", t.Name)
	}
	t.Description += " (Acts only within " + mandate + ".)"
	r.byName[t.Name] = t
	return nil
}

func (r *Registry) Get(name string) (Tool, error) {
	t, ok := r.byName[name]
	if !ok {
		return Tool{}, ErrUnknownTool
	}
	return t, nil
}

// List returns the tools in name order.
func (r *Registry) List() []Tool {
	out := make([]Tool, 0, len(r.byName))
	for _, t := range r.byName {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// decode reads arguments strictly: unknown fields are errors.
func decode(args json.RawMessage, v any) error {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytesReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %v", ErrBadArgs, err)
	}
	return nil
}
