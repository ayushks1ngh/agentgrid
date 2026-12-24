package admin

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/backoffice/onboarding"
	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/foreignbank"
	"github.com/ayushks1ngh/npci/bank/ledger"
)

func onboardingConsole(t *testing.T) (*Console, *httptest.Server, *httptest.Server, string) {
	t.Helper()
	c, _ := newConsole(t)
	l := ledger.New("S")
	l.Open("acct-rich", "Rich", 1_000_000)
	l.Open("acct-poor", "Poor", 10)
	l.Open("acct-pin", "Pin", 1_000_000)
	l.Open("acct-payee", "Payee", 0)
	sandbox := httptest.NewServer(foreignbank.Handler(bank.New("bank-s", l, bank.StaticPIN("1234"), bank.Profile{})))
	t.Cleanup(sandbox.Close)
	out := filepath.Join(t.TempDir(), "pkg")
	c.Onboarding = onboarding.New(onboarding.Config{
		AllowSandbox: func(h string) bool { return h == "127.0.0.1" },
		Secret:       func(n string) (string, bool) { return foreignbank.APIKey, n == "ONBOARD_SANDBOX_BANKC" },
		OutDir:       out,
	}, onboarding.NewMemory(), c.Now)
	c.ProposeToken, c.ReadToken = proposeTok, readTok
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return c, srv, sandbox, out
}

func fileBody(sandbox string) map[string]any {
	return map[string]any{"bankId": "bank-c", "name": "Bank C Ltd", "sandboxUrl": sandbox, "credentialRef": "ONBOARD_SANDBOX_BANKC", "notes": "API notes",
		"fixtures": map[string]any{"richAccount": "acct-rich", "poorAccount": "acct-poor", "pinAccount": "acct-pin", "payeeAccount": "acct-payee",
			"payeeName": "Payee", "unknownAccount": "acct-nobody", "amount": 1000, "pin": "1234", "wrongPin": "0000"}}
}

func TestBankOnboardingThroughTheConsole(t *testing.T) {
	_, srv, sandbox, out := onboardingConsole(t)
	spec := strings.Replace(foreignbank.Spec("bank-c"), "FOREIGN_BANK_API_KEY", "ONBOARD_SANDBOX_BANKC", 1)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	key := base64.StdEncoding.EncodeToString(pub)

	// Only a person files a request.
	for _, tok := range []string{proposeTok, readTok} {
		if code, _ := call(t, srv, "POST", "/api/onboarding", "asha", fileBody(sandbox.URL), tok); code != http.StatusUnauthorized {
			t.Errorf("filing with %s: %d", tok, code)
		}
	}
	if code, _ := call(t, srv, "POST", "/api/onboarding", "agent:x", fileBody(sandbox.URL), adminTok); code != http.StatusForbidden {
		t.Fatalf("an agent filing: %d", code)
	}
	bad := fileBody("https://evil.example")
	if code, _ := call(t, srv, "POST", "/api/onboarding", "asha", bad, adminTok); code != http.StatusBadRequest {
		t.Fatalf("a sandbox off the allow-list: %d", code)
	}
	code, req := call(t, srv, "POST", "/api/onboarding", "asha", fileBody(sandbox.URL), adminTok)
	if code != http.StatusCreated || req["Status"] != "SUBMITTED" {
		t.Fatalf("%d %v", code, req)
	}
	id := req["ID"].(string)
	if code, _ := call(t, srv, "POST", "/api/onboarding", "asha", fileBody(sandbox.URL), adminTok); code != http.StatusConflict {
		t.Fatalf("a second request for the same bank: %d", code)
	}

	// The agent's token reads nothing but can submit a spec; the read token reads.
	if code, _ := call(t, srv, "GET", "/api/onboarding", "", nil, proposeTok); code != http.StatusUnauthorized {
		t.Fatalf("propose token reading: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/api/onboarding/"+id, "", nil, readTok); code != http.StatusOK {
		t.Fatalf("read token: %d", code)
	}
	wrong := strings.Replace(spec, `"query": {"fence": "{fence}"}`, `"query": {"fence": "false"}`, 1)
	code, at := call(t, srv, "POST", "/api/onboarding/"+id+"/specs", "", map[string]any{"agent": "onboarder-1", "spec": wrong}, proposeTok)
	if code != http.StatusOK || at["By"] != "agent:onboarder-1" || at["Report"] == nil || at["Report"].(map[string]any)["Passed"] != false {
		t.Fatalf("%d %v", code, at)
	}
	// The body cannot name its own approver or status.
	if code, _ := call(t, srv, "POST", "/api/onboarding/"+id+"/specs", "", map[string]any{"agent": "o", "spec": spec, "status": "APPROVED"}, proposeTok); code != http.StatusBadRequest {
		t.Fatalf("a smuggled field: %d", code)
	}
	code, at = call(t, srv, "POST", "/api/onboarding/"+id+"/specs", "", map[string]any{"agent": "onboarder-1", "spec": spec}, proposeTok)
	if code != http.StatusOK || at["Report"].(map[string]any)["Passed"] != true {
		t.Fatalf("%d %v", code, at)
	}

	// The agent's tokens cannot approve; one person is not enough; two are.
	for _, tok := range []string{proposeTok, readTok} {
		if code, _ := call(t, srv, "POST", "/api/onboarding/"+id+"/approve", "asha", map[string]any{"publicKey": key}, tok); code != http.StatusUnauthorized {
			t.Errorf("%s approved: %d", tok, code)
		}
	}
	if code, _ := call(t, srv, "POST", "/api/onboarding/"+id+"/approve", "agent:o", map[string]any{"publicKey": key}, adminTok); code != http.StatusForbidden {
		t.Fatalf("an agent name approving: %d", code)
	}
	if code, got := call(t, srv, "POST", "/api/onboarding/"+id+"/approve", "ravi", map[string]any{"publicKey": key}, adminTok); code != http.StatusOK || got["Status"] != "READY" {
		t.Fatalf("%d %v", code, got)
	}
	if code, _ := call(t, srv, "POST", "/api/onboarding/"+id+"/approve", "ravi", map[string]any{"publicKey": key}, adminTok); code != http.StatusConflict {
		t.Fatalf("the same person twice: %d", code)
	}
	code, got := call(t, srv, "POST", "/api/onboarding/"+id+"/approve", "meera", map[string]any{"publicKey": key, "note": "ok"}, adminTok)
	if code != http.StatusOK || got["Status"] != "APPROVED" || got["PackageDir"] != filepath.Join(out, "bank-c") {
		t.Fatalf("%d %v", code, got)
	}
	if code, _ := call(t, srv, "POST", "/api/onboarding/"+id+"/specs", "", map[string]any{"agent": "o", "spec": spec}, proposeTok); code != http.StatusConflict {
		t.Fatalf("a spec after approval: %d", code)
	}
}

func TestOnboardingPagesAreOffWhenNotConfigured(t *testing.T) {
	_, srv := newConsole(t)
	if code, _ := call(t, srv, "GET", "/api/onboarding", "", nil, "s3cret"); code != http.StatusNotFound {
		t.Fatalf("%d", code)
	}
}
