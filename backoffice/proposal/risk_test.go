package proposal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

type fakeRisk struct {
	mu         sync.Mutex
	version    int
	violations []string
	reviewErr  error
	reviews    int
	published  []string
	publishErr error
}

func (f *fakeRisk) Review(_ context.Context, rules []byte) (string, []string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reviews++
	if f.reviewErr != nil {
		return "", nil, 0, f.reviewErr
	}
	return fmt.Sprintf(`{"Replayed":500,"bytes":%d}`, len(rules)), f.violations, f.version, nil
}
func (f *fakeRisk) CurrentVersion(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.version, nil
}
func (f *fakeRisk) Publish(_ context.Context, rules []byte, who []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.publishErr != nil {
		return "", f.publishErr
	}
	f.published = append(f.published, string(rules)+"|"+strings.Join(who, "+"))
	f.version++
	return "published", nil
}

func riskEnv(t *testing.T) (*env, *fakeRisk) {
	e := newEnv()
	fr := &fakeRisk{version: 3}
	e.svc.WithRisk(fr)
	return e, fr
}

const rules4 = `{"version":4,"rules":[{"id":"b","match":{"payee_vpa":"*@badbank"},"decline":"RISK_DECLINED"}]}`

func proposeRisk(e *env, payload string) (Proposal, bool, error) {
	return e.svc.Propose(context.Background(), Request{Agent: "risk-1", Kind: SubjectRisk, SubjectID: RiskSubject, Action: ActionPublishRiskRules, Payload: payload, Rationale: "badbank is where the fraud goes"})
}

func TestARiskProposalCarriesTheBackOfficesOwnEvidenceAndNeedsTwoPeople(t *testing.T) {
	e, fr := riskEnv(t)
	ctx := context.Background()
	p, created, err := proposeRisk(e, rules4)
	if err != nil || !created || p.Required != 2 || p.Basis != "version=3" || p.Payload != rules4 || !strings.Contains(p.Evidence, `"Replayed":500`) {
		t.Fatalf("%+v %v %v", p, created, err)
	}
	if again, created, _ := proposeRisk(e, rules4); created || again.ID != p.ID {
		t.Fatal("the same change again should return the waiting one")
	}
	if _, _, err := proposeRisk(e, strings.Replace(rules4, "badbank", "otherbank", 1)); !errors.Is(err, ErrConflict) {
		t.Fatalf("a different change while one waits: %v", err)
	}
	before := fr.reviews
	first, err := e.svc.Approve(ctx, p.ID, "asha", "")
	if err != nil || first.Status != StatusPending || len(fr.published) != 0 {
		t.Fatalf("%+v %v", first, err)
	}
	if fr.reviews != before { // no re-test on a first approval
		t.Fatalf("%d reviews after the first approval, was %d", fr.reviews, before)
	}
	done, err := e.svc.Approve(ctx, p.ID, "ravi", "")
	if err != nil || done.Status != StatusApproved || len(fr.published) != 1 || fr.published[0] != rules4+"|asha+ravi" || done.Result != "published" {
		t.Fatalf("%+v %v %v", done, err, fr.published)
	}
	if fr.reviews != before+1 { // re-tested once, on the final approval
		t.Fatalf("%d reviews, want %d", fr.reviews, before+1)
	}
}

func TestARiskProposalThatBreaksALimitOrDoesNotParseIsNeverRecorded(t *testing.T) {
	e, fr := riskEnv(t)
	fr.violations = []string{"the change would have stopped 9 of 100 payments that succeeded"}
	if _, _, err := proposeRisk(e, rules4); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "stopped 9 of 100") {
		t.Fatalf("%v", err)
	}
	fr.violations = nil
	fr.reviewErr = errors.New("riskreview: invalid rules: risk: rule b has no conditions")
	if _, _, err := proposeRisk(e, `{"version":4,"rules":[{"id":"b"}]}`); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no conditions") {
		t.Fatalf("%v", err)
	}
	fr.reviewErr = nil
	for name, req := range map[string]Request{
		"wrong subject": {Agent: "a", Kind: SubjectRisk, SubjectID: "something-else", Action: ActionPublishRiskRules, Payload: rules4, Rationale: "x"},
		"wrong kind":    {Agent: "a", Kind: SubjectDispute, SubjectID: RiskSubject, Action: ActionPublishRiskRules, Payload: rules4, Rationale: "x"},
		"empty payload": {Agent: "a", Kind: SubjectRisk, SubjectID: RiskSubject, Action: ActionPublishRiskRules, Rationale: "x"},
		"huge payload":  {Agent: "a", Kind: SubjectRisk, SubjectID: RiskSubject, Action: ActionPublishRiskRules, Payload: strings.Repeat("x", 70<<10), Rationale: "x"},
	} {
		if _, _, err := e.svc.Propose(context.Background(), req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if pend, _ := e.svc.List(context.Background(), StatusPending); len(pend) != 0 {
		t.Fatalf("%d proposals recorded", len(pend))
	}
	// Without risk wired in, no one can propose rules.
	e2 := newEnv()
	if _, _, err := proposeRisk(e2, rules4); err == nil {
		t.Fatal("accepted with risk review turned off")
	}
}

func TestARiskChangeIsNotPublishedOnceTheRulesOrTheHistoryHaveMovedOn(t *testing.T) {
	ctx := context.Background()
	// The rules in force changed after the proposal: stale.
	e, fr := riskEnv(t)
	p, _, _ := proposeRisk(e, rules4)
	fr.version = 4
	if got, err := e.svc.Approve(ctx, p.ID, "asha", ""); !errors.Is(err, ErrStale) || got.Status != StatusStale || len(fr.published) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	// History changed so the change no longer passes: the second approver is told so, nothing is published.
	e2, fr2 := riskEnv(t)
	p2, _, _ := proposeRisk(e2, rules4)
	e2.svc.Approve(ctx, p2.ID, "asha", "")
	fr2.violations = []string{"the change would have stopped 40 of 300 payments that succeeded"}
	got, err := e2.svc.Approve(ctx, p2.ID, "ravi", "")
	if !errors.Is(err, ErrStale) || got.Status != StatusStale || !strings.Contains(got.Result, "no longer passes") || !strings.Contains(got.Result, "40 of 300") || len(fr2.published) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	// Publication failing is a failed proposal, reported.
	e3, fr3 := riskEnv(t)
	p3, _, _ := proposeRisk(e3, rules4)
	e3.svc.Approve(ctx, p3.ID, "asha", "")
	fr3.publishErr = errors.New("the rules file is read-only")
	got, err = e3.svc.Approve(ctx, p3.ID, "ravi", "")
	if !errors.Is(err, ErrRunFailed) || got.Status != StatusFailed || !strings.Contains(got.Result, "read-only") {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestManyApproversPublishARiskChangeOnce(t *testing.T) {
	for round := 0; round < 10; round++ {
		e, fr := riskEnv(t)
		p, _, _ := proposeRisk(e, rules4)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				e.svc.Approve(context.Background(), p.ID, fmt.Sprintf("person-%d", i), "")
			}(i)
		}
		wg.Wait()
		if len(fr.published) != 1 {
			t.Fatalf("round %d: published %d times", round, len(fr.published))
		}
	}
}
