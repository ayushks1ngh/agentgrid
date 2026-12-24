// Package riskreview tests proposed risk rules on replayed history and publishes
// approved ones (ADR-029). The back office computes the evidence itself, so what
// an agent says about a change does not count, only what the change would have
// done to real past payments; and it publishes through one narrow door: a new
// version of the rules file, written atomically with the old version archived.
package riskreview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/core/risk"
)

// Replay returns past attempts, oldest first, with pseudonymised addresses.
type Replay interface {
	Samples(ctx context.Context) ([]risk.Sample, error)
}

// HTTPReplay reads /replay from each switch (one per cell).
type HTTPReplay struct {
	URLs   []string // each switch's replay URL, for example http://switch-1:8080/replay
	Token  string
	Window time.Duration // how far back to look; default 24h
	Limit  int           // per switch; default 50,000
	Client *http.Client
	Now    func() time.Time
}

type replayAnswer struct {
	Samples []struct {
		TxnID  string    `json:"txnId"`
		At     time.Time `json:"at"`
		Payer  string    `json:"payer"`
		Payee  string    `json:"payee"`
		Amount int64     `json:"amount"`
		State  string    `json:"state"`
		Code   string    `json:"code"`
	} `json:"samples"`
	Truncated bool `json:"truncated"`
}

func (h HTTPReplay) Samples(ctx context.Context) ([]risk.Sample, error) {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	window, limit := h.Window, h.Limit
	if window <= 0 {
		window = 24 * time.Hour
	}
	if limit <= 0 {
		limit = 50000
	}
	cl := h.Client
	if cl == nil {
		cl = &http.Client{Timeout: 30 * time.Second}
	}
	to := now()
	var out []risk.Sample
	for _, base := range h.URLs {
		q := url.Values{"from": {to.Add(-window).UTC().Format(time.RFC3339)}, "to": {to.UTC().Format(time.RFC3339)}, "limit": {fmt.Sprint(limit)}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+h.Token)
		resp, err := cl.Do(req)
		if err != nil {
			return nil, fmt.Errorf("riskreview: a switch's history is unavailable: %w", err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("riskreview: a switch answered %d for its history", resp.StatusCode)
		}
		var a replayAnswer
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		for _, s := range a.Samples {
			out = append(out, risk.Sample{TxnID: s.TxnID, At: s.At, Payer: s.Payer, Payee: s.Payee, Amount: s.Amount, Succeeded: s.State == "SUCCESS"})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

// Example is one payment a change would have stopped.
type Example struct {
	TxnID  string
	Amount int64
	Rule   string
	Went   string // what happened to it in the end
}

// Evidence is what testing a change on history found.
type Evidence struct {
	CurrentVersion         int
	ProposedVersion        int
	Diff                   []risk.RuleChange
	Replayed               int
	Succeeded              int
	DeclinedBefore         int
	DeclinedAfter          int
	NewlyDeclined          int
	NewlyDeclinedSucceeded int
	NewlyAllowed           int
	OutcomeChanged         int
	ByRule                 map[string]int // newly declined payments by the proposed rule that stops them
	Examples               []Example
	Untestable             []string
	WindowFrom, WindowTo   time.Time
	Violations             []string
	GeneratedAt            time.Time
}

// Reviewer tests proposed rules against the rules in force.
type Reviewer struct {
	RulesPath string
	Replay    Replay
	Guard     risk.Guard
	Now       func() time.Time
}

func (r *Reviewer) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Current loads the rules in force from the file the switches load.
func (r *Reviewer) Current() (*risk.RuleSet, error) { return risk.LoadFile(r.RulesPath) }

// CurrentVersion is the version in force.
func (r *Reviewer) CurrentVersion(ctx context.Context) (int, error) {
	cur, err := r.Current()
	if err != nil {
		return 0, err
	}
	return cur.Version, nil
}

// ErrInvalid is returned for rules that do not parse.
var ErrInvalid = errors.New("riskreview: invalid rules")

// Review tests rulesJSON on replayed history. A set that does not parse is an
// error; one that parses but breaks a guard limit returns evidence with
// Violations, so the author can see why.
func (r *Reviewer) Review(ctx context.Context, rulesJSON []byte) (Evidence, error) {
	proposed, err := risk.Parse(rulesJSON)
	if err != nil {
		return Evidence{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	cur, err := r.Current()
	if err != nil {
		return Evidence{}, fmt.Errorf("riskreview: cannot load the rules in force: %w", err)
	}
	samples, err := r.Replay.Samples(ctx)
	if err != nil {
		return Evidence{}, err
	}
	rep := risk.Backtest(cur, proposed, samples)
	ev := Evidence{
		CurrentVersion: cur.Version, ProposedVersion: proposed.Version, Diff: risk.Diff(cur, proposed),
		Replayed: rep.Total, Succeeded: rep.Succeeded, DeclinedBefore: rep.DeclinedBefore, DeclinedAfter: rep.DeclinedAfter,
		NewlyDeclined: len(rep.NewlyDeclined), NewlyDeclinedSucceeded: rep.NewlyDeclinedSucceeded, NewlyAllowed: len(rep.NewlyAllowed),
		OutcomeChanged: len(rep.OutcomeChanged), ByRule: map[string]int{}, Untestable: proposed.Untestable(), GeneratedAt: r.now(),
		Violations: r.Guard.Check(cur, proposed, rep),
	}
	if len(samples) > 0 {
		ev.WindowFrom, ev.WindowTo = samples[0].At, samples[len(samples)-1].At
	}
	for _, c := range rep.NewlyDeclined {
		ev.ByRule[c.After.RuleID]++
		if len(ev.Examples) < 10 {
			went := "did not succeed"
			if c.Succeeded {
				went = "succeeded"
			}
			ev.Examples = append(ev.Examples, Example{TxnID: c.TxnID, Amount: c.Amount, Rule: c.After.RuleID, Went: went})
		}
	}
	return ev, nil
}

// Stats summarises recent history for someone drafting a rule.
type Stats struct {
	Replayed    int
	Succeeded   int
	WindowFrom  time.Time
	WindowTo    time.Time
	AmountP50   int64
	AmountP90   int64
	AmountP99   int64
	AmountMax   int64
	PayeeHandle map[string]int // attempts by payee handle, the most used first (up to 10)
	// MaxAttemptsPerPayerMinute is the most attempts any one payer made in a
	// minute, which is what a velocity rule would have to sit above.
	MaxAttemptsPerPayerMinute int
	PayersOverFiveInAMinute   int
	Note                      string
}

// Stats reads recent history. Nothing in it names a person.
func (r *Reviewer) Stats(ctx context.Context) (Stats, error) {
	samples, err := r.Replay.Samples(ctx)
	if err != nil {
		return Stats{}, err
	}
	st := Stats{Replayed: len(samples), PayeeHandle: map[string]int{}, Note: "Addresses are pseudonymised: a rule can match a handle (\"*@badbank\") but not a particular person."}
	if len(samples) == 0 {
		return st, nil
	}
	st.WindowFrom, st.WindowTo = samples[0].At, samples[len(samples)-1].At
	var amounts []int64
	perPayer := map[string][]time.Time{}
	handles := map[string]int{}
	for _, s := range samples {
		if s.Succeeded {
			st.Succeeded++
		}
		amounts = append(amounts, s.Amount)
		perPayer[s.Payer] = append(perPayer[s.Payer], s.At)
		if _, h, ok := strings.Cut(s.Payee, "@"); ok {
			handles[h]++
		}
	}
	sort.Slice(amounts, func(i, j int) bool { return amounts[i] < amounts[j] })
	pick := func(p float64) int64 { return amounts[min(len(amounts)-1, int(p*float64(len(amounts))))] }
	st.AmountP50, st.AmountP90, st.AmountP99, st.AmountMax = pick(.5), pick(.9), pick(.99), amounts[len(amounts)-1]
	for _, ts := range perPayer {
		most, lo := 0, 0
		for hi := range ts { // ts is in time order: a sliding minute
			for ts[hi].Sub(ts[lo]) >= time.Minute {
				lo++
			}
			if n := hi - lo + 1; n > most {
				most = n
			}
		}
		if most > st.MaxAttemptsPerPayerMinute {
			st.MaxAttemptsPerPayerMinute = most
		}
		if most > 5 {
			st.PayersOverFiveInAMinute++
		}
	}
	type kv struct {
		k string
		n int
	}
	var hs []kv
	for k, n := range handles {
		hs = append(hs, kv{k, n})
	}
	sort.Slice(hs, func(i, j int) bool {
		if hs[i].n != hs[j].n {
			return hs[i].n > hs[j].n
		}
		return hs[i].k < hs[j].k
	})
	for i, h := range hs {
		if i == 10 {
			break
		}
		st.PayeeHandle[h.k] = h.n
	}
	return st, nil
}

// Publisher writes an approved rule set as the next version of the rules file.
type Publisher struct {
	Path       string // the file the switches load
	HistoryDir string // old versions are kept here as rules-v<N>.json
	Now        func() time.Time
}

// Publish writes rulesJSON as the new rules. It refuses unless the version is
// exactly one more than the file's, archives the file it replaces, and replaces
// it atomically, so a switch reloading at any moment sees a whole file.
func (p *Publisher) Publish(_ context.Context, rulesJSON []byte, approvers []string) (string, error) {
	proposed, err := risk.Parse(rulesJSON)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	curRaw, err := os.ReadFile(p.Path)
	if err != nil {
		return "", err
	}
	cur, err := risk.Parse(curRaw)
	if err != nil {
		return "", fmt.Errorf("riskreview: the rules in force are invalid: %w", err)
	}
	if proposed.Version != cur.Version+1 {
		return "", fmt.Errorf("riskreview: the rules in force are now version %d, so this change (version %d) is out of date", cur.Version, proposed.Version)
	}
	if p.HistoryDir == "" {
		return "", errors.New("riskreview: no history directory is configured, so the old version cannot be kept")
	}
	if err := os.MkdirAll(p.HistoryDir, 0o755); err != nil {
		return "", err
	}
	archive := filepath.Join(p.HistoryDir, fmt.Sprintf("rules-v%d.json", cur.Version))
	if _, err := os.Stat(archive); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(archive, curRaw, 0o644); err != nil {
			return "", err
		}
	}
	out, err := json.MarshalIndent(proposed, "", "  ")
	if err != nil {
		return "", err
	}
	out = append(out, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(p.Path), ".rules-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), p.Path); err != nil {
		return "", err
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	line := fmt.Sprintf("%s version %d published, replacing %d, approved by %s\n", now().UTC().Format(time.RFC3339), proposed.Version, cur.Version, strings.Join(approvers, " and "))
	if f, err := os.OpenFile(filepath.Join(p.HistoryDir, "history.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.WriteString(line)
		f.Close()
	}
	return fmt.Sprintf("rules version %d published (version %d archived)", proposed.Version, cur.Version), nil
}

// History lists the archived versions, newest first, and the publication log.
func (p *Publisher) History() (versions []int, log string, err error) {
	entries, err := os.ReadDir(p.HistoryDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil
		}
		return nil, "", err
	}
	for _, e := range entries {
		var v int
		if n, _ := fmt.Sscanf(e.Name(), "rules-v%d.json", &v); n == 1 {
			versions = append(versions, v)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(versions)))
	b, _ := os.ReadFile(filepath.Join(p.HistoryDir, "history.log"))
	return versions, string(bytes.TrimSpace(b)), nil
}

// ForProposals adapts a Reviewer and a Publisher to what the proposal service
// needs (proposal.Risk), keeping that package free of this one.
type ForProposals struct {
	R *Reviewer
	P *Publisher
}

func (f ForProposals) Review(ctx context.Context, rules []byte) (string, []string, int, error) {
	ev, err := f.R.Review(ctx, rules)
	if err != nil {
		return "", nil, 0, err
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return "", nil, 0, err
	}
	return string(b), ev.Violations, ev.CurrentVersion, nil
}

func (f ForProposals) CurrentVersion(ctx context.Context) (int, error) {
	return f.R.CurrentVersion(ctx)
}

func (f ForProposals) Publish(ctx context.Context, rules []byte, approvers []string) (string, error) {
	return f.P.Publish(ctx, rules, approvers)
}
