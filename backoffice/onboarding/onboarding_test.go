package onboarding

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/bank"
	"github.com/ayushks1ngh/npci/bank/foreignbank"
	"github.com/ayushks1ngh/npci/bank/ledger"
)

const secretName = "ONBOARD_SANDBOX_FOREIGN"

func freshSandbox(t *testing.T) *httptest.Server {
	l := ledger.New("S")
	l.Open("acct-rich", "Rich", 1_000_000)
	l.Open("acct-poor", "Poor", 10)
	l.Open("acct-pin", "Pin", 1_000_000)
	l.Open("acct-payee", "Payee", 0)
	srv := httptest.NewServer(foreignbank.Handler(bank.New("bank-s", l, bank.StaticPIN("1234"), bank.Profile{})))
	t.Cleanup(srv.Close)
	return srv
}

func filing(url string) Filing {
	return Filing{BankID: "bank-c", Name: "Bank C Ltd", SandboxURL: url, CredentialRef: secretName, By: "asha", Notes: "POST /v2/holds creates a hold ...",
		Fixtures: Fixtures{RichAccount: "acct-rich", PoorAccount: "acct-poor", PINAccount: "acct-pin", PayeeAccount: "acct-payee", PayeeName: "Payee",
			UnknownAccount: "acct-nobody", Amount: 1000, PIN: "1234", WrongPIN: "0000"}}
}

type rig struct {
	svc *Service
	out string
	sb  *httptest.Server
	now time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{out: filepath.Join(t.TempDir(), "packages"), sb: freshSandbox(t), now: time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)}
	r.svc = New(Config{
		AllowSandbox: func(h string) bool { return h == "127.0.0.1" },
		Secret:       func(n string) (string, bool) { return foreignbank.APIKey, n == secretName },
		OutDir:       r.out, MaxAttempts: 12, RunTimeout: 30 * time.Second,
	}, NewMemory(), func() time.Time { return r.now })
	return r
}

func (r *rig) file(t *testing.T) Request {
	t.Helper()
	req, err := r.svc.File(context.Background(), filing(r.sb.URL))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func goodSpec() string {
	return strings.Replace(foreignbank.Spec("bank-c"), "FOREIGN_BANK_API_KEY", secretName, 1)
}

func pubKey(t *testing.T) string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pub)
}

func TestFilingIsCheckedAndOnlyAPersonFilesIt(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	f := filing(r.sb.URL)
	for name, edit := range map[string]func(*Filing){
		"an agent":           func(f *Filing) { f.By = "agent:sre-1" },
		"nobody":             func(f *Filing) { f.By = " " },
		"upper-case id":      func(f *Filing) { f.BankID = "Bank C" },
		"odd name":           func(f *Filing) { f.Name = "x<script>" },
		"ftp sandbox":        func(f *Filing) { f.SandboxURL = "ftp://127.0.0.1" },
		"credentials in url": func(f *Filing) { f.SandboxURL = "http://u:p@127.0.0.1" },
		"internal host":      func(f *Filing) { f.SandboxURL = "http://169.254.169.254/latest" },
		"host off the list":  func(f *Filing) { f.SandboxURL = "https://evil.example" },
		"any secret":         func(f *Filing) { f.CredentialRef = "ANTHROPIC_API_KEY" },
		"lower-case secret":  func(f *Filing) { f.CredentialRef = "onboard_sandbox_x" },
		"huge notes":         func(f *Filing) { f.Notes = strings.Repeat("x", MaxNotes+1) },
		"no rich account":    func(f *Filing) { f.Fixtures.RichAccount = "" },
		"odd account":        func(f *Filing) { f.Fixtures.PayeeAccount = "a b;c" },
		"zero amount":        func(f *Filing) { f.Fixtures.Amount = 0 },
		"enormous amount":    func(f *Filing) { f.Fixtures.Amount = 100_000_000 },
		"same pin":           func(f *Filing) { f.Fixtures.WrongPIN = f.Fixtures.PIN },
	} {
		g := f
		edit(&g)
		if _, err := r.svc.File(ctx, g); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	req, err := r.svc.File(ctx, f)
	if err != nil || req.Status != StatusSubmitted || req.Required != 2 || req.FiledBy != "asha" {
		t.Fatalf("%+v %v", req, err)
	}
	// Another request for the same bank is refused and points at the first.
	if got, err := r.svc.File(ctx, f); !errors.Is(err, ErrBankTaken) || got.ID != req.ID {
		t.Fatalf("%v %v", got.ID, err)
	}
}

func TestAGoodSpecIsRunAgainstTheSandboxAndMakesTheRequestReady(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	req := r.file(t)
	at, err := r.svc.Submit(ctx, req.ID, "agent:onboarder", goodSpec())
	if err != nil || at.SpecError != "" || at.Report == nil || !at.Report.Passed || at.By != "agent:onboarder" {
		t.Fatalf("%+v %v", at, err)
	}
	got, _ := r.svc.Get(ctx, req.ID)
	if got.Status != StatusReady || len(got.Attempts) != 1 || got.SpecSHA != at.SpecSHA {
		t.Fatalf("%+v", got)
	}
}

func TestMistakesComeBackWithTheirReasonsAndCanBeFixed(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	req := r.file(t)

	// Not even a spec.
	if at, err := r.svc.Submit(ctx, req.ID, "agent:o", `{"version":1,`); err != nil || at.SpecError == "" || at.Report != nil {
		t.Fatalf("%+v %v", at, err)
	}
	// Valid JSON that breaks the rules: every problem is listed.
	bad := strings.Replace(goodSpec(), `"path": "/v2/accounts/{account_ref}"`, `"path": "https://evil.example/x"`, 1)
	at, _ := r.svc.Submit(ctx, req.ID, "agent:o", bad)
	if !strings.Contains(at.SpecError, "path must be a relative path") || at.Report != nil {
		t.Fatalf("%+v", at)
	}
	// A spec that is well formed but wrong: the suite says which guarantee fails.
	wrong := strings.Replace(goodSpec(), `"query": {"fence": "{fence}"}`, `"query": {"fence": "false"}`, 1)
	at, _ = r.svc.Submit(ctx, req.ID, "agent:o", wrong)
	if at.Report == nil || at.Report.Passed || !strings.Contains(at.Report.Summary(), "C11") {
		t.Fatalf("%+v", at)
	}
	if got, _ := r.svc.Get(ctx, req.ID); got.Status != StatusNeedsWork || len(got.Attempts) != 3 {
		t.Fatalf("%+v", got)
	}
	// The fixed spec passes.
	at, _ = r.svc.Submit(ctx, req.ID, "agent:o", goodSpec())
	if at.Report == nil || !at.Report.Passed {
		t.Fatalf("%+v", at)
	}
	if got, _ := r.svc.Get(ctx, req.ID); got.Status != StatusReady {
		t.Fatalf("%s", got.Status)
	}
	// Attempts are bounded: allow exactly one more, then no more.
	r.svc.cfg.MaxAttempts = 5
	if _, err := r.svc.Submit(ctx, req.ID, "agent:o", goodSpec()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Submit(ctx, req.ID, "agent:o", goodSpec()); !errors.Is(err, ErrTooMany) {
		t.Fatalf("%v", err)
	}
}

func TestASpecCannotChooseAnotherBankOrAnotherCredential(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	req := r.file(t)
	for name, spec := range map[string]string{
		"another bank id":                strings.Replace(goodSpec(), `"bankId": "bank-c"`, `"bankId": "bank-a"`, 1),
		"another credential":             strings.Replace(goodSpec(), secretName, "ONBOARD_SANDBOX_OTHER", 1),
		"a credential not for sandboxes": strings.Replace(goodSpec(), secretName, "ANTHROPIC_API_KEY", 1),
		"no authentication":              strings.Replace(strings.Replace(goodSpec(), `"auth": {"type": "header", "header": "X-Api-Key", "credentialRef": "`+secretName+`"}`, `"auth": {"type": "none"}`, 1), "", "", 0),
		"a base url in the spec":         strings.Replace(goodSpec(), `"timeoutMs": 3000,`, `"timeoutMs": 3000, "baseUrl": "https://evil.example",`, 1),
	} {
		at, err := r.svc.Submit(ctx, req.ID, "agent:o", spec)
		if err != nil || at.SpecError == "" || at.Report != nil {
			t.Errorf("%s: %+v %v", name, at, err)
		}
		// The author is told what to change, not just that it failed.
		if name == "another credential" && !strings.Contains(at.SpecError, "auth.credentialRef must be") {
			t.Errorf("unhelpful reason: %q", at.SpecError)
		}
	}
	// The resolver is never asked for a secret this request did not name.
	asked := []string{}
	r.svc.cfg.Secret = func(n string) (string, bool) { asked = append(asked, n); return foreignbank.APIKey, true }
	r.svc.Submit(ctx, req.ID, "agent:o", goodSpec())
	if len(asked) != 1 || asked[0] != secretName {
		t.Fatalf("secrets read: %v", asked)
	}
}

func TestTwoDifferentPeopleApproveAReadySpecAndAPackageIsExported(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	req := r.file(t)
	key := pubKey(t)

	// Nothing to approve before a spec has passed.
	if _, err := r.svc.Approve(ctx, req.ID, ApproveInput{By: "ravi", PublicKey: key}); !errors.Is(err, ErrNotReady) {
		t.Fatalf("%v", err)
	}
	r.svc.Submit(ctx, req.ID, "agent:o", goodSpec())

	for name, in := range map[string]ApproveInput{
		"an agent":    {By: "agent:o", PublicKey: key},
		"no key":      {By: "ravi"},
		"a short key": {By: "ravi", PublicKey: base64.StdEncoding.EncodeToString([]byte("short"))},
		"not base64":  {By: "ravi", PublicKey: "@@@"},
	} {
		if _, err := r.svc.Approve(ctx, req.ID, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	first, err := r.svc.Approve(ctx, req.ID, ApproveInput{By: "ravi", PublicKey: key})
	if err != nil || first.Status != StatusReady || len(first.Approvals) != 1 {
		t.Fatalf("%+v %v", first, err)
	}
	if _, err := os.Stat(filepath.Join(r.out, "bank-c")); err == nil {
		t.Fatal("a package was written after one approval")
	}
	if _, err := r.svc.Approve(ctx, req.ID, ApproveInput{By: " RAVI ", PublicKey: key}); !errors.Is(err, ErrAlready) {
		t.Fatalf("the same person twice: %v", err)
	}
	if _, err := r.svc.Approve(ctx, req.ID, ApproveInput{By: "meera", PublicKey: pubKey(t)}); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("two approvers who disagree on the key: %v", err)
	}
	done, err := r.svc.Approve(ctx, req.ID, ApproveInput{By: "meera", PublicKey: key, Note: "checked with the bank"})
	if err != nil || done.Status != StatusApproved || done.PackageDir != filepath.Join(r.out, "bank-c") {
		t.Fatalf("%+v %v", done, err)
	}
	for _, f := range []string{"adapter-spec.json", "participant.json", "conformance-report.json", "switch-config.txt", "package.sha256"} {
		b, err := os.ReadFile(filepath.Join(done.PackageDir, f))
		if err != nil || len(b) == 0 {
			t.Errorf("%s: %v", f, err)
		}
	}
	spec, _ := os.ReadFile(filepath.Join(done.PackageDir, "adapter-spec.json"))
	part, _ := os.ReadFile(filepath.Join(done.PackageDir, "participant.json"))
	cfg, _ := os.ReadFile(filepath.Join(done.PackageDir, "switch-config.txt"))
	if string(spec) != goodSpec() || !strings.Contains(string(part), key) || !strings.Contains(string(part), `"id": "bank-c"`) ||
		!strings.Contains(string(cfg), "bank-c=http://bankgw-bank-c:8081") || strings.Contains(string(cfg), foreignbank.APIKey) {
		t.Fatalf("package content: %s / %s / %s", spec, part, cfg)
	}
	// Approved is final: no more specs, approvals or rejections.
	if _, err := r.svc.Submit(ctx, req.ID, "agent:o", goodSpec()); !errors.Is(err, ErrBadState) {
		t.Fatalf("%v", err)
	}
	if _, err := r.svc.Reject(ctx, req.ID, "asha", "too late"); !errors.Is(err, ErrBadState) {
		t.Fatalf("%v", err)
	}
}

func TestANewSpecStartsApprovalAgainAndAPackageIsNeverOverwritten(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	req := r.file(t)
	key := pubKey(t)
	r.svc.Submit(ctx, req.ID, "agent:o", goodSpec())
	r.svc.Approve(ctx, req.ID, ApproveInput{By: "ravi", PublicKey: key})
	// The spec is changed (a harmless edit) after one approval: that approval was for the old one.
	changed := strings.Replace(goodSpec(), `"timeoutMs": 3000`, `"timeoutMs": 4000`, 1)
	if at, _ := r.svc.Submit(ctx, req.ID, "agent:o", changed); at.Report == nil || !at.Report.Passed {
		t.Fatalf("%+v", at)
	}
	got, _ := r.svc.Get(ctx, req.ID)
	if len(got.Approvals) != 0 || got.Status != StatusReady {
		t.Fatalf("%+v", got)
	}
	// And a spec that then fails cannot be approved on the strength of the earlier pass.
	r.svc.Submit(ctx, req.ID, "agent:o", `{"version":1}`)
	if _, err := r.svc.Approve(ctx, req.ID, ApproveInput{By: "meera", PublicKey: key}); !errors.Is(err, ErrNotReady) {
		t.Fatalf("%v", err)
	}

	// An existing package directory is never replaced.
	r2 := newRig(t)
	os.MkdirAll(filepath.Join(r2.out, "bank-c"), 0o755)
	req2 := r2.file(t)
	r2.svc.Submit(ctx, req2.ID, "agent:o", goodSpec())
	r2.svc.Approve(ctx, req2.ID, ApproveInput{By: "ravi", PublicKey: key})
	if _, err := r2.svc.Approve(ctx, req2.ID, ApproveInput{By: "meera", PublicKey: key}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("%v", err)
	}
	if got, _ := r2.svc.Get(ctx, req2.ID); got.Status == StatusApproved {
		t.Fatal("approved without a package")
	}
	// Without an output directory nothing is approved.
	r3 := newRig(t)
	r3.svc.cfg.OutDir = ""
	req3 := r3.file(t)
	r3.svc.Submit(ctx, req3.ID, "agent:o", goodSpec())
	r3.svc.Approve(ctx, req3.ID, ApproveInput{By: "ravi", PublicKey: key})
	if _, err := r3.svc.Approve(ctx, req3.ID, ApproveInput{By: "meera", PublicKey: key}); err == nil {
		t.Fatal("approved with nowhere to write the package")
	}
}

func TestRejectingEndsARequest(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	req := r.file(t)
	if _, err := r.svc.Reject(ctx, req.ID, "agent:o", "no"); !errors.Is(err, ErrAgentPerson) {
		t.Fatalf("%v", err)
	}
	got, err := r.svc.Reject(ctx, req.ID, "asha", "the bank withdrew")
	if err != nil || got.Status != StatusRejected || got.DecisionNote != "the bank withdrew" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := r.svc.Submit(ctx, req.ID, "agent:o", goodSpec()); !errors.Is(err, ErrBadState) {
		t.Fatalf("%v", err)
	}
}

func TestSubmissionsAreSerialisedAndApprovalsRaceSafely(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	var running, maxRunning int
	var mu sync.Mutex
	r.svc.cfg.Run = func(ctx context.Context, _ httpbankSpec, req Request) (reportT, error) {
		mu.Lock()
		running++
		if running > maxRunning {
			maxRunning = running
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return reportT{Passed: true}, nil
	}
	req := r.file(t)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.svc.Submit(ctx, req.ID, "agent:o", goodSpec()) }()
	}
	wg.Wait()
	if maxRunning != 1 {
		t.Fatalf("%d conformance runs overlapped; the sandbox is shared", maxRunning)
	}
	// Many approvers at once: exactly two distinct approvals, one package.
	key := pubKey(t)
	var wg2 sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			r.svc.Approve(ctx, req.ID, ApproveInput{By: string(rune('a'+i)) + "-person", PublicKey: key})
		}(i)
	}
	wg2.Wait()
	got, _ := r.svc.Get(ctx, req.ID)
	if got.Status != StatusApproved || len(got.Approvals) != 2 || got.Approvals[0].By == got.Approvals[1].By {
		t.Fatalf("%+v", got)
	}
}
