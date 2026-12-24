package workflow_test

import (
	"testing"

	"github.com/ayushks1ngh/npci/core/workflow"
	"github.com/ayushks1ngh/npci/core/workflow/enginetest"
)

func TestLocalMeetsTheEngineContract(t *testing.T) {
	enginetest.Run(t, func(_ *testing.T, p workflow.RecoveryPolicy) workflow.Engine { return workflow.NewLocal(p, 64) }, enginetest.Fast)
}

func TestRecoveryPolicyBacksOffAndCaps(t *testing.T) {
	p := workflow.RecoveryPolicy{}.Normalised()
	if p.FirstRetry != 2*1e9 || p.MaxRetry != 300*1e9 {
		t.Fatalf("defaults: %+v", p)
	}
	prev := p.Next(1)
	for n := 2; n < 20; n++ {
		d := p.Next(n)
		if d < prev || d > p.MaxRetry {
			t.Fatalf("attempt %d waits %s after %s (cap %s)", n, d, prev, p.MaxRetry)
		}
		prev = d
	}
	if p.Next(100) != p.MaxRetry {
		t.Fatalf("never reaches the cap: %s", p.Next(100))
	}
}
