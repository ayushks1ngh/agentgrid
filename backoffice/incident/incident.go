// Package incident turns measurements into incidents (ADR-027). Detection is
// deterministic: thresholds on numbers the back office already has, and health
// checks. An agent never decides that an incident exists; it only reads one and
// may suggest a runbook for it, which a person approves.
package incident

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kind says what is wrong. The set is closed: runbooks name these.
type Kind string

const (
	KindDeemedBacklog  Kind = "DEEMED_BACKLOG"  // payments stuck in DEEMED beyond the grace period
	KindExceptionSpike Kind = "EXCEPTION_SPIKE" // many open reconciliation exceptions
	KindNotifyDead     Kind = "NOTIFY_DEAD"     // notifications a PSP never accepted
	KindServiceDown    Kind = "SERVICE_DOWN"    // a service's health check fails; Subject names it
)

// Kinds lists every kind, for validating runbooks.
func Kinds() []string {
	return []string{string(KindDeemedBacklog), string(KindExceptionSpike), string(KindNotifyDead), string(KindServiceDown)}
}

type Status string

const (
	StatusOpen     Status = "OPEN"
	StatusResolved Status = "RESOLVED"
)

type Severity string

const (
	SevMinor Severity = "MINOR"
	SevMajor Severity = "MAJOR"
)

// Entry is one line of an incident's timeline.
type Entry struct {
	At   time.Time
	By   string // "monitor", a person, or "runbook"
	What string
}

// Incident is one problem. Summary and Signals are written by the monitor from
// measurements, never from text a customer typed.
type Incident struct {
	ID          string
	Kind        Kind
	Subject     string // for SERVICE_DOWN the service; otherwise empty
	Severity    Severity
	Summary     string
	Signals     map[string]string
	Status      Status
	OpenedAt    time.Time
	ResolvedAt  time.Time
	Escalated   bool
	EscalatedTo string
	Timeline    []Entry
}

var (
	ErrNotFound = errors.New("incident: not found")
	ErrClosed   = errors.New("incident: already resolved")
)

// Store persists incidents.
type Store interface {
	// Open stores i unless an open incident with the same kind and subject
	// exists, in which case that one is returned with created false.
	Open(ctx context.Context, i Incident) (Incident, bool, error)
	Get(ctx context.Context, id string) (Incident, error)
	Save(ctx context.Context, i Incident) error
	// List returns incidents, newest first; an empty status means all.
	List(ctx context.Context, status Status) ([]Incident, error)
}

// Memory is an in-memory Store.
type Memory struct {
	mu sync.Mutex
	m  map[string]Incident
}

func NewMemory() *Memory { return &Memory{m: map[string]Incident{}} }

func (s *Memory) Open(_ context.Context, i Incident) (Incident, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.m {
		if old.Status == StatusOpen && old.Kind == i.Kind && old.Subject == i.Subject {
			return old, false, nil
		}
	}
	s.m[i.ID] = i
	return i, true, nil
}

func (s *Memory) Get(_ context.Context, id string) (Incident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, ok := s.m[id]
	if !ok {
		return Incident{}, ErrNotFound
	}
	return i, nil
}

func (s *Memory) Save(_ context.Context, i Incident) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[i.ID]; !ok {
		return ErrNotFound
	}
	s.m[i.ID] = i
	return nil
}

func (s *Memory) List(_ context.Context, st Status) ([]Incident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Incident
	for _, i := range s.m {
		if st == "" || i.Status == st {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].OpenedAt.Equal(out[b].OpenedAt) {
			return out[a].OpenedAt.After(out[b].OpenedAt)
		}
		return out[a].ID < out[b].ID
	})
	return out, nil
}

// Snapshot is what the monitor measures at one moment.
type Snapshot struct {
	// DeemedStuck is how many payments have been DEEMED longer than the grace period.
	DeemedStuck    int
	OpenExceptions int
	NotifyDead     int
	// Health maps a service name to whether its health check passed.
	Health map[string]bool
}

// Config sets the thresholds.
type Config struct {
	DeemedMin     int // DEEMED payments beyond grace that make an incident (default 5)
	ExceptionsMin int // open exceptions that make an incident (default 25)
	NotifyDeadMin int // dead-lettered notifications (default 1)
	// ClearAfter is how many checks in a row must find the problem gone before
	// the incident resolves (default 2), so a flapping signal does not open and
	// close an incident every minute.
	ClearAfter int
}

func (c Config) withDefaults() Config {
	if c.DeemedMin <= 0 {
		c.DeemedMin = 5
	}
	if c.ExceptionsMin <= 0 {
		c.ExceptionsMin = 25
	}
	if c.NotifyDeadMin <= 0 {
		c.NotifyDeadMin = 1
	}
	if c.ClearAfter <= 0 {
		c.ClearAfter = 2
	}
	return c
}

// Monitor opens and resolves incidents from snapshots.
type Monitor struct {
	cfg   Config
	store Store
	now   func() time.Time

	mu    sync.Mutex
	clear map[string]int // consecutive clear checks per kind/subject
}

func NewMonitor(cfg Config, store Store, now func() time.Time) *Monitor {
	if now == nil {
		now = time.Now
	}
	return &Monitor{cfg: cfg.withDefaults(), store: store, now: now, clear: map[string]int{}}
}

type finding struct {
	kind     Kind
	subject  string
	severity Severity
	summary  string
	signals  map[string]string
}

func (m *Monitor) findings(s Snapshot) []finding {
	var out []finding
	if s.DeemedStuck >= m.cfg.DeemedMin {
		out = append(out, finding{KindDeemedBacklog, "", SevMajor,
			fmt.Sprintf("%d payments have been DEEMED longer than the grace period", s.DeemedStuck),
			map[string]string{"deemedStuck": fmt.Sprint(s.DeemedStuck), "threshold": fmt.Sprint(m.cfg.DeemedMin)}})
	}
	if s.OpenExceptions >= m.cfg.ExceptionsMin {
		out = append(out, finding{KindExceptionSpike, "", SevMinor,
			fmt.Sprintf("%d reconciliation exceptions are open", s.OpenExceptions),
			map[string]string{"openExceptions": fmt.Sprint(s.OpenExceptions), "threshold": fmt.Sprint(m.cfg.ExceptionsMin)}})
	}
	if s.NotifyDead >= m.cfg.NotifyDeadMin {
		out = append(out, finding{KindNotifyDead, "", SevMinor,
			fmt.Sprintf("%d notifications were never accepted by a PSP", s.NotifyDead),
			map[string]string{"notifyDead": fmt.Sprint(s.NotifyDead)}})
	}
	var names []string
	for n := range s.Health {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !s.Health[n] {
			out = append(out, finding{KindServiceDown, n, SevMajor, n + " is not answering its health check",
				map[string]string{"service": n, "healthy": "false"}})
		}
	}
	return out
}

func key(k Kind, subject string) string { return string(k) + "/" + subject }

func newID(now time.Time) string {
	var b [4]byte
	rand.Read(b[:])
	return "INC-" + now.UTC().Format("20060102") + "-" + hex.EncodeToString(b[:])
}

// Check opens an incident for each finding that has none, refreshes the signals
// of those already open, and resolves open incidents whose signal has been
// clear for ClearAfter checks in a row. It returns what it opened.
func (m *Monitor) Check(ctx context.Context, s Snapshot) (opened []Incident, err error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	present := map[string]bool{}
	for _, f := range m.findings(s) {
		present[key(f.kind, f.subject)] = true
		delete(m.clear, key(f.kind, f.subject))
		inc := Incident{ID: newID(now), Kind: f.kind, Subject: f.subject, Severity: f.severity, Summary: f.summary,
			Signals: f.signals, Status: StatusOpen, OpenedAt: now,
			Timeline: []Entry{{At: now, By: "monitor", What: "opened: " + f.summary}}}
		got, created, err := m.store.Open(ctx, inc)
		if err != nil {
			return opened, err
		}
		if created {
			opened = append(opened, got)
			continue
		}
		got.Summary, got.Signals = f.summary, f.signals // keep the numbers current
		if err := m.store.Save(ctx, got); err != nil {
			return opened, err
		}
	}
	open, err := m.store.List(ctx, StatusOpen)
	if err != nil {
		return opened, err
	}
	for _, i := range open {
		k := key(i.Kind, i.Subject)
		if present[k] {
			continue
		}
		m.clear[k]++
		if m.clear[k] < m.cfg.ClearAfter {
			continue
		}
		delete(m.clear, k)
		i.Status, i.ResolvedAt = StatusResolved, now
		i.Timeline = append(i.Timeline, Entry{At: now, By: "monitor", What: fmt.Sprintf("resolved: the signal was clear for %d checks in a row", m.cfg.ClearAfter)})
		if err := m.store.Save(ctx, i); err != nil {
			return opened, err
		}
	}
	return opened, nil
}

// Clear reports whether, in snapshot s, the problem an incident describes is
// gone, for a runbook's verify step.
func (m *Monitor) Clear(s Snapshot, k Kind, subject string) (bool, string) {
	for _, f := range m.findings(s) {
		if f.kind == k && f.subject == subject {
			return false, "still present: " + f.summary
		}
	}
	return true, "the signal is clear"
}

// Service is the part of the incident package the console and runbook runner use.
type Service struct {
	store Store
	now   func() time.Time
}

func NewService(store Store, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{store: store, now: now}
}

func (s *Service) Get(ctx context.Context, id string) (Incident, error) { return s.store.Get(ctx, id) }
func (s *Service) List(ctx context.Context, st Status) ([]Incident, error) {
	return s.store.List(ctx, st)
}

// Note appends a line to the timeline.
func (s *Service) Note(ctx context.Context, id, by, text string) error {
	i, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	i.Timeline = append(i.Timeline, Entry{At: s.now(), By: by, What: strings.TrimSpace(text)})
	return s.store.Save(ctx, i)
}

// Escalate records that a person was asked to take over.
func (s *Service) Escalate(ctx context.Context, id, by, to string) error {
	i, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	i.Escalated, i.EscalatedTo = true, to
	i.Timeline = append(i.Timeline, Entry{At: s.now(), By: by, What: "escalated to " + to})
	return s.store.Save(ctx, i)
}
