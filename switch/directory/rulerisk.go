package directory

import (
	"context"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

// RuleRisk is risk-limits driven by a versioned rule set (core/risk). It maps
// a rule outcome to the protocol's response code.
type RuleRisk struct{ Engine *risk.Engine }

var _ orchestrator.Risk = RuleRisk{}

func (r RuleRisk) Check(ctx context.Context, in orchestrator.RiskInput) openupiv1.ResponseCode {
	switch r.Engine.Decide(ctx, r.Engine.Now(), in.PayerVPA, in.PayeeVPA, in.Amount.GetMinorUnits()).Outcome {
	case risk.Allow:
		return openupiv1.ResponseCode_RESPONSE_CODE_OK
	case risk.LimitExceeded:
		return openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED
	default:
		return openupiv1.ResponseCode_RESPONSE_CODE_RISK_DECLINED
	}
}
