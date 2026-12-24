// Package runbook is the catalogue of operational procedures an incident can
// be handled with, and the executor that runs one (ADR-027). A runbook is
// reviewed data in a file; its steps come from a closed set of operations that
// code defines and validates, so a runbook can only ever do what the operations
// allow, and an agent cannot invent a step. Running one is always the act of a
// named person; this package has no idea what an agent is.
package runbook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Step is one operation with its parameters.
type Step struct {
	Op     string            `json:"op"`
	Params map[string]string `json:"params,omitempty"`
}

// Runbook is one procedure.
type Runbook struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	AppliesTo []string `json:"appliesTo"` // incident kinds it is meant for
	// Subjects, if set, narrows it to incidents about those subjects (for a
	// SERVICE_DOWN incident, the service): a runbook that restarts switch-1 is
	// not offered for an incident about the cell router.
	Subjects []string `json:"subjects,omitempty"`
	// Approvals is how many different people must approve a run: 1 (default) or 2.
	Approvals int    `json:"approvals,omitempty"`
	Steps     []Step `json:"steps"`
	// AutoRunnable marks a runbook that, once an agent has earned it, may be
	// approved without a person (ADR-030). It is only allowed on a runbook that
	// needs one approver and whose steps never restart anything or touch a
	// workload; the validator enforces that.
	AutoRunnable bool `json:"autoRunnable,omitempty"`
}

// Catalogue is the reviewed file.
type Catalogue struct {
	Version int `json:"version"`
	// Restartable lists the workloads a restart step may name. A runbook cannot
	// restart anything that is not here.
	Restartable []string  `json:"restartable"`
	Runbooks    []Runbook `json:"runbooks"`
}

// Env is what a running step can touch. Everything the system can be made to do
// goes through it, so a deployment decides what exists (ADR-006).
type Env interface {
	Reconcile(ctx context.Context) (string, error)
	AutoResolveExceptions(ctx context.Context) (string, error)
	Restart(ctx context.Context, workload string) (string, error)
	// Verify reports whether the incident's signal is clear now.
	Verify(ctx context.Context, incidentKind string) (clear bool, detail string, err error)
	Note(ctx context.Context, text string) error
	Escalate(ctx context.Context, to string) error
}

type op struct {
	validate func(cat *Catalogue, p map[string]string) error
	run      func(ctx context.Context, env Env, incidentKind string, p map[string]string) (string, error)
}

var workloadRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func none(p map[string]string) error {
	if len(p) != 0 {
		return errors.New("takes no parameters")
	}
	return nil
}

// autoSafe is the operations an autoRunnable runbook may use.
var autoSafe = map[string]bool{"reconcile": true, "auto_resolve_exceptions": true, "verify_signal": true, "note": true, "escalate": true}

func autoSafeList() []string {
	var out []string
	for k := range autoSafe {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ops is the closed set. Adding one is a code change with review.
var ops = map[string]op{
	"reconcile": {
		validate: func(_ *Catalogue, p map[string]string) error { return none(p) },
		run: func(ctx context.Context, e Env, _ string, _ map[string]string) (string, error) {
			return e.Reconcile(ctx)
		},
	},
	"auto_resolve_exceptions": {
		validate: func(_ *Catalogue, p map[string]string) error { return none(p) },
		run: func(ctx context.Context, e Env, _ string, _ map[string]string) (string, error) {
			return e.AutoResolveExceptions(ctx)
		},
	},
	"restart_workload": {
		validate: func(c *Catalogue, p map[string]string) error {
			w := p["workload"]
			if len(p) != 1 || !workloadRe.MatchString(w) {
				return errors.New("needs exactly one parameter, workload, a plain name")
			}
			for _, ok := range c.Restartable {
				if ok == w {
					return nil
				}
			}
			return fmt.Errorf("workload %q is not in the catalogue's restartable list", w)
		},
		run: func(ctx context.Context, e Env, _ string, p map[string]string) (string, error) {
			return e.Restart(ctx, p["workload"])
		},
	},
	"verify_signal": {
		validate: func(_ *Catalogue, p map[string]string) error { return none(p) },
		run: func(ctx context.Context, e Env, kind string, _ map[string]string) (string, error) {
			clear, detail, err := e.Verify(ctx, kind)
			if err != nil {
				return "", err
			}
			if !clear {
				return detail, ErrNotCleared
			}
			return detail, nil
		},
	},
	"note": {
		validate: func(_ *Catalogue, p map[string]string) error {
			t := p["text"]
			if len(p) != 1 || t == "" || len(t) > 300 || strings.ContainsFunc(t, func(r rune) bool { return r < ' ' }) {
				return errors.New("needs one parameter, text, up to 300 characters")
			}
			return nil
		},
		run: func(ctx context.Context, e Env, _ string, p map[string]string) (string, error) {
			return "noted", e.Note(ctx, p["text"])
		},
	},
	"escalate": {
		validate: func(_ *Catalogue, p map[string]string) error {
			if len(p) != 1 || (p["to"] != "oncall" && p["to"] != "owner") {
				return errors.New("needs one parameter, to, either oncall or owner")
			}
			return nil
		},
		run: func(ctx context.Context, e Env, _ string, p map[string]string) (string, error) {
			return "escalated to " + p["to"], e.Escalate(ctx, p["to"])
		},
	},
}

// Ops lists the operation names.
func Ops() []string {
	var out []string
	for k := range ops {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ErrNotCleared is returned by a verify step when the problem is still there.
var ErrNotCleared = errors.New("the incident's signal is not clear")

var idRe = regexp.MustCompile(`^RB-[A-Z0-9-]{2,40}$`)

// Validate checks the whole catalogue; it returns every problem.
func (c *Catalogue) Validate(kinds []string) error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if c.Version != 1 {
		add("version must be 1")
	}
	for _, w := range c.Restartable {
		if !workloadRe.MatchString(w) {
			add("restartable %q is not a plain workload name", w)
		}
	}
	known := map[string]bool{}
	for _, k := range kinds {
		known[k] = true
	}
	seen := map[string]bool{}
	for _, r := range c.Runbooks {
		if !idRe.MatchString(r.ID) {
			add("runbook id %q must look like RB-NAME", r.ID)
		}
		if seen[r.ID] {
			add("%s: listed twice", r.ID)
		}
		seen[r.ID] = true
		if strings.TrimSpace(r.Title) == "" {
			add("%s: needs a title", r.ID)
		}
		if r.Approvals != 0 && r.Approvals != 1 && r.Approvals != 2 {
			add("%s: approvals must be 1 or 2", r.ID)
		}
		if len(r.AppliesTo) == 0 {
			add("%s: appliesTo names no incident kind", r.ID)
		}
		for _, k := range r.AppliesTo {
			if kinds != nil && !known[k] {
				add("%s: unknown incident kind %q", r.ID, k)
			}
		}
		for _, s := range r.Subjects {
			if !workloadRe.MatchString(s) {
				add("%s: subject %q is not a plain name", r.ID, s)
			}
		}
		if len(r.Steps) == 0 || len(r.Steps) > 12 {
			add("%s: needs between 1 and 12 steps", r.ID)
		}
		restarts := 0
		for i, s := range r.Steps {
			o, ok := ops[s.Op]
			if !ok {
				add("%s step %d: unknown operation %q (known: %s)", r.ID, i+1, s.Op, strings.Join(Ops(), ", "))
				continue
			}
			if err := o.validate(c, s.Params); err != nil {
				add("%s step %d (%s): %v", r.ID, i+1, s.Op, err)
			}
			if s.Op == "restart_workload" {
				restarts++
			}
		}
		if r.AutoRunnable {
			if r.Approvals > 1 {
				add("%s: autoRunnable needs approvals of 1", r.ID)
			}
			// A closed allowlist, not a ban on restarts: an operation added later is
			// not autonomous until someone puts it here on purpose. These only look
			// (verify_signal), re-drive in-doubt payments through the switch's own
			// fenced resume (reconcile, auto_resolve_exceptions), or leave words
			// (note, escalate); none moves money by itself or touches a workload.
			for _, s := range r.Steps {
				if !autoSafe[s.Op] {
					add("%s: autoRunnable may not include %s (allowed: %s)", r.ID, s.Op, strings.Join(autoSafeList(), ", "))
				}
			}
		}
		// A runbook that restarts something must say which incidents it is for, so
		// that it cannot be offered for an unrelated one.
		if restarts > 0 && len(r.Subjects) == 0 {
			add("%s: a runbook that restarts a workload must name its subjects", r.ID)
		}
		// Anything that restarts a workload needs two people.
		if restarts > 0 && r.Approvals != 2 {
			add("%s: a runbook that restarts a workload needs approvals: 2", r.ID)
		}
	}
	if len(errs) > 0 {
		return errors.New("runbooks: " + strings.Join(errs, "; "))
	}
	return nil
}

// Load reads and validates a catalogue; unknown fields are errors.
func Load(path string, kinds []string) (*Catalogue, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b, kinds)
}

// Parse reads and validates a catalogue.
func Parse(b []byte, kinds []string) (*Catalogue, error) {
	var c Catalogue
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("runbooks: %w", err)
	}
	for i := range c.Runbooks {
		if c.Runbooks[i].Approvals == 0 {
			c.Runbooks[i].Approvals = 1
		}
	}
	if err := c.Validate(kinds); err != nil {
		return nil, err
	}
	return &c, nil
}

// Fits reports whether the runbook is meant for an incident of this kind and subject.
func (r Runbook) Fits(kind, subject string) bool {
	ok := false
	for _, k := range r.AppliesTo {
		if k == kind {
			ok = true
		}
	}
	if !ok {
		return false
	}
	if len(r.Subjects) == 0 {
		return true
	}
	for _, s := range r.Subjects {
		if s == subject {
			return true
		}
	}
	return false
}

// Get returns a runbook by id.
func (c *Catalogue) Get(id string) (Runbook, bool) {
	for _, r := range c.Runbooks {
		if r.ID == id {
			return r, true
		}
	}
	return Runbook{}, false
}

// ForKind lists the runbooks meant for an incident kind.
func (c *Catalogue) ForKind(kind string) []Runbook {
	var out []Runbook
	for _, r := range c.Runbooks {
		for _, k := range r.AppliesTo {
			if k == kind {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// For lists the runbooks that fit an incident's kind and subject.
func (c *Catalogue) For(kind, subject string) []Runbook {
	var out []Runbook
	for _, r := range c.Runbooks {
		if r.Fits(kind, subject) {
			out = append(out, r)
		}
	}
	return out
}

// StepResult is what one step did.
type StepResult struct {
	Op     string
	Detail string
	Error  string
	At     time.Time
}

// Result is a whole run. It stops at the first failing step.
type Result struct {
	Runbook string
	Steps   []StepResult
	OK      bool
}

// Run executes a runbook against env for an incident of the given kind. Steps
// run in order and the run stops at the first one that fails; nothing is
// retried or skipped on the way.
func (c *Catalogue) Run(ctx context.Context, env Env, rb Runbook, incidentKind string, now func() time.Time) Result {
	if now == nil {
		now = time.Now
	}
	res := Result{Runbook: rb.ID}
	for _, s := range rb.Steps {
		o, ok := ops[s.Op]
		sr := StepResult{Op: s.Op, At: now()}
		if !ok || o.validate(c, s.Params) != nil { // re-checked: a catalogue is data
			sr.Error = "step is not valid"
			res.Steps = append(res.Steps, sr)
			return res
		}
		if err := ctx.Err(); err != nil {
			sr.Error = err.Error()
			res.Steps = append(res.Steps, sr)
			return res
		}
		detail, err := o.run(ctx, env, incidentKind, s.Params)
		sr.Detail = detail
		if err != nil {
			sr.Error = err.Error()
			res.Steps = append(res.Steps, sr)
			return res
		}
		res.Steps = append(res.Steps, sr)
	}
	res.OK = true
	return res
}

// Summary renders a result in one line for a timeline.
func (r Result) Summary() string {
	var parts []string
	for _, s := range r.Steps {
		x := s.Op
		if s.Error != "" {
			x += " FAILED: " + s.Error
			if s.Detail != "" {
				x += " (" + s.Detail + ")"
			}
		} else if s.Detail != "" {
			x += " (" + s.Detail + ")"
		}
		parts = append(parts, x)
	}
	state := "completed"
	if !r.OK {
		state = "stopped"
	}
	return r.Runbook + " " + state + ": " + strings.Join(parts, "; ") + " [" + strconv.Itoa(len(r.Steps)) + " steps run]"
}
