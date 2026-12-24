// Package ops connects the runbook catalogue and the incident monitor to the
// running system (ADR-027): it measures, it carries out the operations a
// runbook may name, and it records what happened on the incident. Everything
// that touches infrastructure sits behind a small port (Restarter, Prober), so
// no core logic depends on a particular platform (ADR-006).
package ops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/backoffice/incident"
	"github.com/ayushks1ngh/npci/backoffice/reconciliation"
	"github.com/ayushks1ngh/npci/core/runbook"
)

// Restarter restarts one named workload and waits until it is back. The names
// a runbook may use are listed in the catalogue; an adapter must also refuse
// anything that is not a plain name.
type Restarter interface {
	Restart(ctx context.Context, workload string) (string, error)
}

// Prober reports which services answer their health check.
type Prober interface {
	Probe(ctx context.Context) map[string]bool
}

// HTTPProber checks `GET <url>` for each named service.
type HTTPProber struct {
	Targets map[string]string
	Client  *http.Client
}

func (h HTTPProber) Probe(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	cl := h.Client
	if cl == nil {
		cl = &http.Client{Timeout: 2 * time.Second}
	}
	for name, url := range h.Targets {
		wg.Add(1)
		go func(name, url string) {
			defer wg.Done()
			ok := false
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err == nil {
				if resp, err := cl.Do(req); err == nil {
					ok = resp.StatusCode/100 == 2
					resp.Body.Close()
				}
			}
			mu.Lock()
			out[name] = ok
			mu.Unlock()
		}(name, url)
	}
	wg.Wait()
	return out
}

// Collector measures the system for the incident monitor.
type Collector struct {
	Proj       *reconciliation.Projection
	Exceptions reconciliation.ExceptionStore
	// NotifyDead returns how many notifications were given up on.
	NotifyDead func() int
	Prober     Prober
	// DeemedAfter is how long a payment may be DEEMED before it counts as stuck.
	DeemedAfter time.Duration
	Now         func() time.Time
}

func (c *Collector) Snapshot(ctx context.Context) (incident.Snapshot, error) {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	after := c.DeemedAfter
	if after <= 0 {
		after = 10 * time.Minute
	}
	var s incident.Snapshot
	cutoff := now().Add(-after)
	for _, v := range c.Proj.Between(time.Time{}, now().Add(24*time.Hour)) {
		if v.State == openupiv1.TxnState_TXN_STATE_DEEMED && v.UpdatedAt.Before(cutoff) {
			s.DeemedStuck++
		}
	}
	open, err := c.Exceptions.List(ctx, reconciliation.StatusOpen)
	if err != nil {
		return s, err
	}
	s.OpenExceptions = len(open)
	if c.NotifyDead != nil {
		s.NotifyDead = c.NotifyDead()
	}
	if c.Prober != nil {
		s.Health = c.Prober.Probe(ctx)
	}
	return s, nil
}

// Runner implements proposal.Runner: it runs a runbook for an incident and
// writes the outcome, and who approved it, on the incident's timeline.
type Runner struct {
	Recon     *reconciliation.Reconciler
	Incidents *incident.Service
	Monitor   *incident.Monitor
	Collector *Collector
	Restarter Restarter // nil: restart steps fail with a clear message
	Catalogue *runbook.Catalogue
	Now       func() time.Time
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) RunRunbook(ctx context.Context, incidentID string, rb runbook.Runbook, approvers []string) (string, bool, error) {
	inc, err := r.Incidents.Get(ctx, incidentID)
	if err != nil {
		return "", false, err
	}
	if inc.Status != incident.StatusOpen {
		return "", false, incident.ErrClosed
	}
	env := &runEnv{r: r, inc: inc}
	if err := r.Incidents.Note(ctx, incidentID, "runbook", fmt.Sprintf("starting %s, approved by %s", rb.ID, strings.Join(approvers, " and "))); err != nil {
		return "", false, err
	}
	res := r.Catalogue.Run(ctx, env, rb, string(inc.Kind), r.now)
	summary := res.Summary()
	if err := r.Incidents.Note(ctx, incidentID, "runbook", summary); err != nil {
		return summary, res.OK, err
	}
	return summary, res.OK, nil
}

type runEnv struct {
	r   *Runner
	inc incident.Incident
}

func (e *runEnv) Reconcile(ctx context.Context) (string, error) {
	now := e.r.now()
	s, err := e.r.Recon.Run(ctx, now.Add(-24*time.Hour), now)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d checked, %d exceptions, %d cleared", s.Checked, s.Exceptions, s.Cleared), nil
}

func (e *runEnv) AutoResolveExceptions(ctx context.Context) (string, error) {
	n, err := e.r.Recon.AutoResolve(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d resumed", n), nil
}

var workloadRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (e *runEnv) Restart(ctx context.Context, workload string) (string, error) {
	if e.r.Restarter == nil {
		return "", errors.New("restarting is not configured in this deployment")
	}
	if !workloadRe.MatchString(workload) {
		return "", errors.New("not a plain workload name")
	}
	return e.r.Restarter.Restart(ctx, workload)
}

func (e *runEnv) Verify(ctx context.Context, _ string) (bool, string, error) {
	snap, err := e.r.Collector.Snapshot(ctx)
	if err != nil {
		return false, "", err
	}
	ok, why := e.r.Monitor.Clear(snap, e.inc.Kind, e.inc.Subject)
	return ok, why, nil
}

func (e *runEnv) Note(ctx context.Context, text string) error {
	return e.r.Incidents.Note(ctx, e.inc.ID, "runbook", text)
}

func (e *runEnv) Escalate(ctx context.Context, to string) error {
	return e.r.Incidents.Escalate(ctx, e.inc.ID, "runbook", to)
}

// Loop measures every interval and lets the monitor open and resolve incidents.
// A failed measurement is reported and the loop carries on: monitoring being
// down costs visibility, never a payment.
func Loop(ctx context.Context, every time.Duration, c *Collector, m *incident.Monitor, report func(opened []incident.Incident, err error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		snap, err := c.Snapshot(ctx)
		var opened []incident.Incident
		if err == nil {
			opened, err = m.Check(ctx, snap)
		}
		if report != nil {
			report(opened, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SortedNames is a helper for stable output of a health map.
func SortedNames(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
