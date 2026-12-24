package replay_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/core/txnstate"
	"github.com/ayushks1ngh/npci/switch/memstore"
	"github.com/ayushks1ngh/npci/switch/orchestrator"
	"github.com/ayushks1ngh/npci/switch/replay"
)

var t0 = time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC)

func seed(t *testing.T) *memstore.Store {
	st := memstore.New()
	for i, c := range []struct {
		payer, payee string
		amt          int64
		state        txnstate.State
		at           time.Duration
	}{
		{"alice@alpha", "bob@beta", 10_000, txnstate.Success, 0},
		{"alice@alpha", "shop@badbank", 99_000, txnstate.Success, time.Minute},
		{"carol@alpha", "bob@beta", 500, txnstate.Declined, 2 * time.Minute},
		{"alice@alpha", "bob@beta", 700, txnstate.Success, 40 * 24 * time.Hour}, // far outside any window
	} {
		id, err := txnid.New(txnid.Cell(1), t0.Add(c.at), bytes.NewReader(bytes.Repeat([]byte{byte(i + 1)}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = st.Create(context.Background(), &orchestrator.Txn{ID: id, PayMsgID: "m", State: c.state, PayerVPA: c.payer, PayeeVPA: c.payee,
			Amount: &openupiv1.Amount{MinorUnits: c.amt, Currency: "INR"}, CreatedAt: t0.Add(c.at), UpdatedAt: t0.Add(c.at)})
		if err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func get(t *testing.T, h http.Handler, url, token string) (int, map[string]any, string) {
	t.Helper()
	req := httptest.NewRequest("GET", url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func TestPseudonymsAreStableKeyedAndKeepTheHandle(t *testing.T) {
	k1, k2 := []byte("key-one"), []byte("key-two")
	a := replay.Pseudonym(k1, "alice@alpha")
	if a != replay.Pseudonym(k1, "alice@alpha") {
		t.Fatal("not stable")
	}
	if a == replay.Pseudonym(k2, "alice@alpha") || a == replay.Pseudonym(k1, "alice2@alpha") || a == replay.Pseudonym(k1, "alice@beta") {
		t.Fatal("collision across keys, people or handles")
	}
	if !strings.HasSuffix(a, "@alpha") || strings.Contains(a, "alice") || len(strings.TrimSuffix(a, "@alpha")) != 16 {
		t.Fatalf("%q", a)
	}
	if got := replay.Pseudonym(k1, "no-handle"); strings.Contains(got, "@") || strings.Contains(got, "handle") {
		t.Fatalf("%q", got)
	}
	// Two people with the same local part at different handles are different people.
	if replay.Pseudonym(k1, "x@a") == replay.Pseudonym(k1, "x@b") {
		t.Fatal("the handle must be part of the identity")
	}
}

func TestTheHandlerExportsPseudonymisedHistoryToTheTokenHolderOnly(t *testing.T) {
	h := replay.Handler(seed(t), "replay-token", []byte("k"))
	from, to := t0.Add(-time.Hour).Format(time.RFC3339), t0.Add(time.Hour).Format(time.RFC3339)
	url := "/?from=" + from + "&to=" + to

	for _, tok := range []string{"", "wrong", "replay-token "} {
		if code, _, _ := get(t, h, url, tok); code != http.StatusUnauthorized {
			t.Errorf("token %q: %d", tok, code)
		}
	}
	if code, _, _ := get(t, replay.Handler(seed(t), "", []byte("k")), url, ""); code != http.StatusUnauthorized {
		t.Fatalf("an empty configured token must admit nobody: %d", code)
	}
	code, out, body := get(t, h, url, "replay-token")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	for _, raw := range []string{"alice", "bob", "carol", "shop"} {
		if strings.Contains(body, raw) {
			t.Errorf("a raw address part %q left the switch: %s", raw, body)
		}
	}
	samples := out["samples"].([]any)
	if len(samples) != 3 || out["truncated"] != false {
		t.Fatalf("%v", out)
	}
	first, second, third := samples[0].(map[string]any), samples[1].(map[string]any), samples[2].(map[string]any)
	if first["payer"] != second["payer"] || first["payer"] == third["payer"] {
		t.Fatalf("the same payer must group together and different payers apart: %v %v %v", first["payer"], second["payer"], third["payer"])
	}
	if !strings.HasSuffix(second["payee"].(string), "@badbank") || second["amount"] != float64(99000) || first["state"] == "" || third["code"] == nil {
		t.Fatalf("%v", second)
	}
	// Truncation is reported, not hidden.
	_, out, _ = get(t, h, url+"&limit=2", "replay-token")
	if len(out["samples"].([]any)) != 2 || out["truncated"] != true {
		t.Fatalf("%v", out)
	}
	for name, u := range map[string]string{
		"bad from":   "/?from=yesterday",
		"bad to":     "/?to=x",
		"backwards":  "/?from=" + to + "&to=" + from,
		"too wide":   "/?from=" + t0.Add(-40*24*time.Hour).Format(time.RFC3339) + "&to=" + to,
		"bad limit":  url + "&limit=-1",
		"zero limit": url + "&limit=0",
		"junk limit": url + "&limit=lots",
	} {
		if code, _, _ := get(t, h, u, "replay-token"); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", url, nil)
	req.Header.Set("Authorization", "Bearer replay-token")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}
}

type failing struct{}

func (failing) ReplaySamples(context.Context, time.Time, time.Time, int) ([]replay.Sample, error) {
	return nil, context.DeadlineExceeded
}

func TestAFailingStoreIsAnUnavailableAnswerWithoutDetails(t *testing.T) {
	code, _, body := get(t, replay.Handler(failing{}, "tok", []byte("k")), "/", "tok")
	if code != http.StatusServiceUnavailable || strings.Contains(body, "deadline") {
		t.Fatalf("%d %s", code, body)
	}
}
