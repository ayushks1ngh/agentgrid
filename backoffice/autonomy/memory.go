package autonomy

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Memory is an in-memory Store.
type Memory struct {
	mu      sync.Mutex
	states  map[string]State
	events  map[string][]Event
	evals   []EvalReport
	actions []Action
	nextID  int64
}

func NewMemory() *Memory { return &Memory{states: map[string]State{}, events: map[string][]Event{}} }

func (m *Memory) State(_ context.Context, capability string) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.states[capability]; ok {
		return s, nil
	}
	return State{Capability: capability, Level: Review}, nil
}

func (m *Memory) SwapState(_ context.Context, s State) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.states[s.Capability]
	if ok && cur.Version != s.Version {
		return false, nil
	}
	if !ok && s.Version != 0 {
		return false, nil
	}
	s.Version++
	m.states[s.Capability] = s
	return true, nil
}

func (m *Memory) States(context.Context) ([]State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []State
	for _, s := range m.states {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Capability < out[j].Capability })
	return out, nil
}

func (m *Memory) AddEvent(_ context.Context, capability string, e Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events[capability] = append(m.events[capability], e)
	return nil
}

func (m *Memory) Events(_ context.Context, capability string, limit int) ([]Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Event
	if capability == "" {
		for _, es := range m.events {
			out = append(out, es...)
		}
	} else {
		out = append(out, m.events[capability]...)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 { // newest appended first, so ties come out newest first
		out[i], out[j] = out[j], out[i]
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) AddEval(_ context.Context, r EvalReport) (EvalReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	r.ID = m.nextID
	m.evals = append([]EvalReport{r}, m.evals...)
	sort.SliceStable(m.evals, func(i, j int) bool { return m.evals[i].At.After(m.evals[j].At) })
	return r, nil
}

func (m *Memory) Evals(context.Context) ([]EvalReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]EvalReport(nil), m.evals...), nil
}

func (m *Memory) AddAction(_ context.Context, a Action) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.actions = append(m.actions, a)
	return nil
}

func (m *Memory) Actions(_ context.Context, capability string, since time.Time) ([]Action, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Action
	for _, a := range m.actions {
		if (capability == "" || a.Capability == capability) && !a.At.Before(since) {
			out = append(out, a)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out, nil
}

func (m *Memory) Flag(_ context.Context, proposalID, by, note string) (Action, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.actions {
		if m.actions[i].ProposalID == proposalID {
			m.actions[i].Flagged, m.actions[i].FlaggedBy, m.actions[i].FlagNote = true, by, note
			return m.actions[i], nil
		}
	}
	return Action{}, ErrNotFound
}
