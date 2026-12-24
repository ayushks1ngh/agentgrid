package admin

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
)

const inForce = `{"version":3,"rules":[
  {"id":"cap","match":{"amount_over":200000},"decline":"LIMIT_EXCEEDED"},
  {"id":"badbank","match":{"payee_vpa":"*@bad"},"decline":"RISK_DECLINED"}]}`

func withRules(t *testing.T, c *Console) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "rules.json")
	if err := os.WriteFile(file, []byte(inForce), 0o600); err != nil {
		t.Fatal(err)
	}
	c.RulesPath = file
	return file
}

func TestRiskPagesAreOffUntilConfigured(t *testing.T) {
	_, srv := newConsole(t)
	if code, _ := call(t, srv, "GET", "/api/risk/rules", "", nil, "s3cret"); code != http.StatusNotFound {
		t.Fatalf("rules: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/risk/backtest", "ann", map[string]any{"rules": map[string]any{}}, "s3cret"); code != http.StatusNotFound {
		t.Fatalf("backtest: %d", code)
	}
}

func TestRulesInForceAreShown(t *testing.T) {
	c, srv := newConsole(t)
	withRules(t, c)
	code, out := call(t, srv, "GET", "/api/risk/rules", "", nil, "s3cret")
	if code != 200 || out["version"] != float64(3) || len(out["rules"].([]any)) != 2 {
		t.Fatalf("%d %v", code, out)
	}
}

func TestBacktestSaysWhatWouldChangeAndNamesWhatItCannotTest(t *testing.T) {
	c, srv := newConsole(t)
	file := withRules(t, c)
	addTxn(c, "small", openupiv1.TxnState_TXN_STATE_SUCCESS, 100)
	addTxn(c, "medium", openupiv1.TxnState_TXN_STATE_SUCCESS, 60_000)
	addTxn(c, "huge", openupiv1.TxnState_TXN_STATE_DECLINED, 500_000)

	proposed := map[string]any{"version": 4, "rules": []any{
		map[string]any{"id": "cap", "match": map[string]any{"amount_over": 50_000}, "decline": "LIMIT_EXCEEDED"},
		map[string]any{"id": "fast", "match": map[string]any{"velocity": map[string]any{"window": "1m", "count": 3}}, "decline": "RISK_DECLINED"},
	}}
	code, out := call(t, srv, "POST", "/api/risk/backtest", "ann", map[string]any{"rules": proposed}, "s3cret")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if out["replayed"] != float64(3) || out["declinedBefore"] != float64(1) || out["declinedAfter"] != float64(2) {
		t.Fatalf("totals: %v", out)
	}
	nd := out["newlyDeclined"].([]any)
	if out["newlyDeclinedCount"] != float64(1) || len(nd) != 1 || nd[0].(map[string]any)["txnId"] != "medium" || nd[0].(map[string]any)["rule"] != "cap" {
		t.Fatalf("newly declined: %v", out["newlyDeclined"])
	}
	if sc := out["skippedCurrent"].([]any); len(sc) != 1 || sc[0] != "badbank" {
		t.Fatalf("skipped current: %v", sc)
	}
	if sp := out["skippedProposed"].([]any); len(sp) != 1 || sp[0] != "fast" {
		t.Fatalf("skipped proposed: %v", sp)
	}
	// A backtest is read-only: the file the switch loads is untouched.
	if b, _ := os.ReadFile(file); string(b) != inForce {
		t.Fatalf("the rules file was changed: %s", b)
	}
}

func TestBacktestRejectsBadRulesAndNeedsAUser(t *testing.T) {
	c, srv := newConsole(t)
	withRules(t, c)
	bad := map[string]any{"version": 1, "rules": []any{map[string]any{"id": "x", "match": map[string]any{}, "decline": "RISK_DECLINED"}}}
	if code, out := call(t, srv, "POST", "/api/risk/backtest", "ann", map[string]any{"rules": bad}, "s3cret"); code != 400 || out["error"] == nil {
		t.Fatalf("bad rules: %d %v", code, out)
	}
	if code, _ := call(t, srv, "POST", "/api/risk/backtest", "", map[string]any{"rules": bad}, "s3cret"); code != 400 {
		t.Fatalf("no user: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/risk/backtest", "ann", map[string]any{"rules": bad}, ""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
}
