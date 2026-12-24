package authn

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheAuditLogRecordsEachStepAndNoSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signins.jsonl")
	audit, err := OpenAuditFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.s.cfg.Audit = audit
	mux := http.NewServeMux()
	f.s.Routes(mux)
	ua := map[string]string{"User-Agent": "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36 Chrome/130.0 Mobile Safari/537.36"}

	sw := post(mux, "/auth/signup", `{"email":"a@x.io","password":"a long enough password","shopId":"shop-1","apiKey":"sk_good"}`, nil, ua)
	secret := between(sw.Body.String(), `"secret":"`, `"`)
	enrol := between(sw.Body.String(), `"token":"`, `"`)
	post(mux, "/auth/enrol", `{"token":"`+enrol+`","code":"`+f.code("a@x.io")+`"}`, nil, ua)
	f.now = f.now.Add(31e9)
	post(mux, "/auth/login", `{"email":"a@x.io","password":"wrong password here"}`, nil, ua)
	lw := post(mux, "/auth/login", `{"email":"a@x.io","password":"a long enough password"}`, nil, ua)
	ch := between(lw.Body.String(), `"challenge":"`, `"`)
	post(mux, "/auth/verify", `{"token":"`+ch+`","code":"000000"}`, nil, ua)
	vw := post(mux, "/auth/verify", `{"token":"`+ch+`","code":"`+f.code("a@x.io")+`"}`, nil, ua)
	post(mux, "/auth/login", `{"email":"nobody@x.io","password":"whatever it is"}`, nil, ua)

	evs := f.s.cfg.Audit.ForAccount("a@x.io", 50)
	var kinds []string
	for i := len(evs) - 1; i >= 0; i-- {
		kinds = append(kinds, evs[i].Kind+"/"+evs[i].Factor)
	}
	want := "signup/password enrolled/code signin_failed/password first_step/password signin_failed/code signin/code"
	if strings.Join(kinds, " ") != want {
		t.Fatalf("events:\n got %s\nwant %s", strings.Join(kinds, " "), want)
	}
	last := evs[0]
	if !last.OK || last.Agent != "Chrome on Android" || last.Addr == "" {
		t.Fatalf("last event: %+v", last)
	}
	if got := f.s.cfg.Audit.ForAccount("nobody@x.io", 5); len(got) != 1 || got[0].OK {
		t.Fatalf("an unknown email's failed try: %+v", got)
	}

	raw, _ := os.ReadFile(path)
	csrf := between(vw.Body.String(), `"csrf":"`, `"`)
	session := cookieNamed(vw, CookieName).Value
	for name, secretText := range map[string]string{"password": "a long enough password", "wrong password": "wrong password here", "totp secret": secret, "challenge": ch, "enrol token": enrol, "csrf": csrf, "session": session} {
		if secretText != "" && strings.Contains(string(raw), secretText) {
			t.Errorf("the audit file holds the %s", name)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("audit file mode %v", fi.Mode().Perm())
	}
	if n := strings.Count(string(raw), "\n"); n != 7 {
		t.Errorf("file lines: %d", n)
	}

	// The account sees its own events, and only its own.
	aw := get(mux, "/auth/activity", cookieNamed(vw, CookieName))
	if aw.Code != 200 || strings.Contains(aw.Body.String(), "nobody@x.io") || !strings.Contains(aw.Body.String(), `"kind":"signin"`) {
		t.Fatalf("activity: %d %s", aw.Code, aw.Body)
	}
	if w := get(mux, "/auth/activity"); w.Code != 401 {
		t.Fatalf("activity without a session: %d", w.Code)
	}
}

func TestALockIsRecordedAsALock(t *testing.T) {
	f := newFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	f.register("a@x.io")
	for i := 0; i < 5; i++ {
		post(mux, "/auth/login", `{"email":"a@x.io","password":"wrong password here"}`, nil, nil)
	}
	if evs := f.s.RecentEvents(1); len(evs) != 1 || evs[0].Kind != "locked" {
		t.Fatalf("last event: %+v", evs)
	}
}

func TestTheMemoryLogKeepsTheNewest(t *testing.T) {
	m := &MemAudit{Keep: 3}
	for _, e := range []string{"1@x.io", "2@x.io", "3@x.io", "4@x.io"} {
		m.Record(Event{Email: e})
	}
	got := m.Recent(10)
	if len(got) != 3 || got[0].Email != "4@x.io" || got[2].Email != "2@x.io" {
		t.Fatalf("recent: %+v", got)
	}
	m.Record(Event{Email: strings.Repeat("x", 300) + "\x1b[31m"})
	if e := m.Recent(1)[0]; len(e.Email) > 120 || strings.ContainsRune(e.Email, 0x1b) {
		t.Fatalf("unclipped: %q", e.Email)
	}
}

func TestAgentNamesCommonBrowsers(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36 Edg/130.0": "Edge on Windows",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Version/17.0 Mobile/15E148 Safari/604.1":   "Safari on iPhone",
		"Mozilla/5.0 (X11; Linux x86_64; rv:131.0) Gecko/20100101 Firefox/131.0":                                                "Firefox on Linux",
		"curl/8.5": "Other", "": "",
	} {
		if got := Agent(ua); got != want {
			t.Errorf("%q: %q, want %q", ua, got, want)
		}
	}
}
