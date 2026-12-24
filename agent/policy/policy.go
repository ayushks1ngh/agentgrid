// Package policy decides who an agent is and what it may call (ADR-021). The
// Policy interface is the seam where OPA can replace the static file.
package policy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
)

// Level is the autonomy level of ADR-007.
type Level int

const (
	L0 Level = iota // manual: no tool access
	L1              // suggest: read and explain
	L2              // act with review
	L3              // autonomous for narrow low-risk classes
)

// Effect is what a tool can do.
type Effect string

const (
	Read    Effect = "read"
	Propose Effect = "propose"
	Act     Effect = "act"
)

// Identity is an authenticated agent.
type Identity struct {
	ID    string
	Level Level
	// Profile names the standing instruction this agent works under when it is
	// asked something, if it has one besides the default.
	Profile string
}

var (
	ErrUnauthenticated = errors.New("policy: unknown agent or wrong credential")
	ErrKilled          = errors.New("policy: agents are switched off")
	ErrDenied          = errors.New("policy: not allowed")
)

// Policy authenticates a credential and authorises one tool call.
type Policy interface {
	Authenticate(ctx context.Context, credential string) (Identity, error)
	Authorize(ctx context.Context, id Identity, tool string, effect Effect) error
}

// AgentConfig is one agent in the policy file. TokenSHA256 is the hex SHA-256
// of the bearer credential, so the file holds no usable secret.
type AgentConfig struct {
	ID          string   `json:"id"`
	TokenSHA256 string   `json:"tokenSha256"`
	Level       Level    `json:"level"`
	Tools       []string `json:"tools"`
	Profile     string   `json:"profile,omitempty"`
}

// File is the policy file.
type File struct {
	Agents []AgentConfig `json:"agents"`
}

// Static is a Policy from a File, with a kill switch that is checked on every call.
type Static struct {
	agents map[string]AgentConfig // by id
	order  []AgentConfig
	// KillFile, if it exists, switches every agent off.
	KillFile string
	all      atomic.Bool
	one      map[string]*atomic.Bool
}

// New checks the file and builds the policy.
func New(f File) (*Static, error) {
	s := &Static{agents: map[string]AgentConfig{}, one: map[string]*atomic.Bool{}}
	for _, a := range f.Agents {
		if a.ID == "" {
			return nil, errors.New("policy: an agent has no id")
		}
		if len(a.TokenSHA256) != 64 {
			return nil, fmt.Errorf("policy: agent %q needs tokenSha256 (64 hex characters)", a.ID)
		}
		if _, dup := s.agents[a.ID]; dup {
			return nil, fmt.Errorf("policy: agent %q listed twice", a.ID)
		}
		if a.Level < L0 || a.Level > L3 {
			return nil, fmt.Errorf("policy: agent %q has level %d", a.ID, a.Level)
		}
		s.agents[a.ID] = a
		s.order = append(s.order, a)
		s.one[a.ID] = new(atomic.Bool)
	}
	return s, nil
}

// Load reads a policy file; unknown fields are errors.
func Load(path string) (*Static, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("policy: %s: %w", path, err)
	}
	return New(f)
}

// ToolsFor returns the tools an agent's policy lists, in the file's order.
func (s *Static) ToolsFor(id string) []string {
	a, ok := s.agents[id]
	if !ok {
		return nil
	}
	return append([]string(nil), a.Tools...)
}

// AgentIDs lists the agents in the file, in order.
func (s *Static) AgentIDs() []string {
	var out []string
	for _, a := range s.order {
		out = append(out, a.ID)
	}
	return out
}

// Identify returns an agent's identity (without authenticating anyone), for
// reporting its configuration.
func (s *Static) Identify(id string) (Identity, bool) {
	a, ok := s.agents[id]
	if !ok {
		return Identity{}, false
	}
	return Identity{ID: a.ID, Level: a.Level, Profile: a.Profile}, true
}

// HashToken returns the value to put in TokenSHA256 for a credential.
func HashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", h)
}

// KillAll switches every agent off; Resume undoes it.
func (s *Static) KillAll()   { s.all.Store(true) }
func (s *Static) ResumeAll() { s.all.Store(false) }

// Kill switches one agent off; Resume undoes it. Unknown ids are ignored.
func (s *Static) Kill(id string) {
	if b := s.one[id]; b != nil {
		b.Store(true)
	}
}
func (s *Static) Resume(id string) {
	if b := s.one[id]; b != nil {
		b.Store(false)
	}
}

func (s *Static) killed(id string) bool {
	if s.all.Load() {
		return true
	}
	if s.KillFile != "" {
		if _, err := os.Stat(s.KillFile); err == nil {
			return true
		}
	}
	if b := s.one[id]; b != nil {
		return b.Load()
	}
	return false
}

// Authenticate finds the agent whose hashed credential matches. Every agent is
// compared, so timing does not reveal which one matched.
func (s *Static) Authenticate(_ context.Context, credential string) (Identity, error) {
	want := HashToken(credential)
	var found *AgentConfig
	for i := range s.order {
		if subtle.ConstantTimeCompare([]byte(want), []byte(s.order[i].TokenSHA256)) == 1 {
			found = &s.order[i]
		}
	}
	if credential == "" || found == nil {
		return Identity{}, ErrUnauthenticated
	}
	if s.killed(found.ID) {
		return Identity{}, ErrKilled
	}
	return Identity{ID: found.ID, Level: found.Level, Profile: found.Profile}, nil
}

// Authorize allows a tool only if the agent is on, listed for it, and at a
// level that covers the tool's effect (read needs L1, propose and act need L2).
func (s *Static) Authorize(_ context.Context, id Identity, tool string, effect Effect) error {
	a, ok := s.agents[id.ID]
	if !ok {
		return ErrUnauthenticated
	}
	if s.killed(id.ID) {
		return ErrKilled
	}
	need := L1
	if effect != Read {
		need = L2
	}
	if a.Level < need {
		return fmt.Errorf("%w: %s is level %d, %s needs %d", ErrDenied, a.ID, a.Level, tool, need)
	}
	for _, t := range a.Tools {
		if t == tool {
			return nil
		}
	}
	return fmt.Errorf("%w: %s may not call %s", ErrDenied, a.ID, tool)
}
