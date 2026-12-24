package directory_test

import (
	"context"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/risk"
	"github.com/ayushks1ngh/npci/switch/directory"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
)

func TestRuleRiskMapsOutcomesToResponseCodes(t *testing.T) {
	rs, err := risk.Parse([]byte(`{"version":1,"rules":[
	  {"id":"cap","match":{"amount_over":1000},"decline":"LIMIT_EXCEEDED"},
	  {"id":"bad","match":{"payee_vpa":"*@bad"},"decline":"RISK_DECLINED"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	r := directory.RuleRisk{Engine: risk.NewEngine(rs, nil)}
	amt := func(n int64) *openupiv1.Amount { return &openupiv1.Amount{MinorUnits: n, Currency: "INR"} }
	for _, c := range []struct {
		payee string
		n     int64
		want  openupiv1.ResponseCode
	}{
		{"b@ok", 500, openupiv1.ResponseCode_RESPONSE_CODE_OK},
		{"b@ok", 5000, openupiv1.ResponseCode_RESPONSE_CODE_LIMIT_EXCEEDED},
		{"b@bad", 500, openupiv1.ResponseCode_RESPONSE_CODE_RISK_DECLINED},
		{"b@ok", 0, openupiv1.ResponseCode_RESPONSE_CODE_RISK_DECLINED},
	} {
		got := r.Check(context.Background(), orchestrator.RiskInput{PayerVPA: "a@x", PayeeVPA: c.payee, Amount: amt(c.n)})
		if got != c.want {
			t.Errorf("%s %d: got %v want %v", c.payee, c.n, got, c.want)
		}
	}
}
