package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/backoffice/riskreview"
	"github.com/ayushks1ngh/npci/core/risk"
)

type fixedReplay []risk.Sample

func (f fixedReplay) Samples(context.Context) ([]risk.Sample, error) { return f, nil }

func riskConsole(t *testing.T) (*Console, *httptest.Server) {
	c, _ := newConsole(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "r.json")
	os.WriteFile(path, []byte(`{"version":1,"rules":[]}`), 0o644)
	var ss []risk.Sample
	for i := 0; i < 300; i++ {
		ss = append(ss, risk.Sample{TxnID: "t", At: t0.Add(time.Duration(i) * time.Second), Payer: "p@a", Payee: "x@beta", Amount: 1000, Succeeded: true})
	}
	c.RiskReview = &riskreview.Reviewer{RulesPath: path, Replay: fixedReplay(ss), Guard: risk.DefaultGuard()}
	c.RiskPublisher = &riskreview.Publisher{Path: path, HistoryDir: filepath.Join(dir, "h")}
	c.ProposeToken, c.ReadToken = proposeTok, readTok
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return c, srv
}

func TestRiskReviewEndpointsAndWhoMayCallThem(t *testing.T) {
	_, srv := riskConsole(t)
	body := map[string]any{"rules": `{"version":2,"rules":[{"id":"x","match":{"payee_vpa":"*@zzz"},"decline":"RISK_DECLINED"}]}`}

	// The proposal token may run a test (it changes nothing) but not read stats or history.
	code, ev := call(t, srv, "POST", "/api/risk/review", "", body, proposeTok)
	if code != http.StatusOK || ev["Replayed"] != float64(300) || ev["ProposedVersion"] != float64(2) {
		t.Fatalf("%d %v", code, ev)
	}
	for _, p := range []string{"/api/risk/replay-stats", "/api/risk/history"} {
		if code, _ := call(t, srv, "GET", p, "", nil, proposeTok); code != http.StatusUnauthorized {
			t.Errorf("%s with the proposal token: %d", p, code)
		}
		if code, _ := call(t, srv, "GET", p, "", nil, readTok); code != http.StatusOK {
			t.Errorf("%s with the read token: %d", p, code)
		}
	}
	// The read token cannot run a test (it is a POST); nobody can publish through these paths.
	if code, _ := call(t, srv, "POST", "/api/risk/review", "bo", body, readTok); code != http.StatusUnauthorized {
		t.Fatalf("read token POST: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/risk/review", "", map[string]any{"rules": `{"version":2,"rules":[{"id":"x"}]}`}, proposeTok); code != http.StatusBadRequest {
		t.Fatalf("rules that do not parse: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/api/risk/review", "", map[string]any{"rules": "{}", "publish": true}, proposeTok); code != http.StatusBadRequest {
		t.Fatalf("a smuggled field: %d", code)
	}
}

func TestRiskReviewPagesAreOffWhenNotConfigured(t *testing.T) {
	_, srv := newConsole(t)
	for _, r := range [][2]string{{"POST", "/api/risk/review"}, {"GET", "/api/risk/replay-stats"}, {"GET", "/api/risk/history"}} {
		if code, _ := call(t, srv, r[0], r[1], "bo", map[string]any{"rules": "{}"}, "s3cret"); code != http.StatusNotFound {
			t.Errorf("%s %s: %d", r[0], r[1], code)
		}
	}
}
