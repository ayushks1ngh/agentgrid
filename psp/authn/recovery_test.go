package authn

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

type memMailer struct{ sent []string }

func (m *memMailer) Send(_ context.Context, to, subject, body string) error {
	m.sent = append(m.sent, to+"|"+subject+"|"+body)
	return nil
}

func (m *memMailer) link(t *testing.T, kind string) string {
	t.Helper()
	if len(m.sent) == 0 {
		t.Fatal("no email sent")
	}
	got := regexp.MustCompile(`#` + kind + `=([A-Za-z0-9_.-]+)`).FindStringSubmatch(m.sent[len(m.sent)-1])
	if got == nil {
		t.Fatalf("no %s link in %q", kind, m.sent[len(m.sent)-1])
	}
	return got[1]
}

func mailFixture(t *testing.T) (*fixture, *memMailer) {
	f := newFixture(t)
	mm := &memMailer{}
	f.s.cfg.Mailer, f.s.cfg.BaseURL = mm, "https://pay.example"
	return f, mm
}

func TestAnEmailIsVerifiedByItsLinkOnce(t *testing.T) {
	f, mm := mailFixture(t)
	f.register("a@x.io")
	if err := f.s.SendVerification("a@x.io"); err != nil {
		t.Fatal(err)
	}
	tok := mm.link(t, "verify")
	if !strings.HasPrefix(mm.sent[0], "a@x.io|") || !strings.Contains(mm.sent[0], "https://pay.example/login#verify=") {
		t.Fatalf("email: %q", mm.sent[0])
	}
	if err := f.s.VerifyEmail(tok + "x"); !errors.Is(err, ErrBadLink) {
		t.Fatalf("a wrong secret: %v", err)
	}
	if err := f.s.VerifyEmail(tok); err != nil || !f.s.EmailState("a@x.io") {
		t.Fatalf("verify: %v", err)
	}
	if err := f.s.VerifyEmail(tok); !errors.Is(err, ErrBadLink) {
		t.Fatalf("a used link worked again: %v", err)
	}
	a, _, _ := f.st.Get("a@x.io")
	if strings.Contains(a.VerifyHash+a.ResetHash, strings.SplitN(tok, ".", 2)[1]) {
		t.Fatal("a link secret is stored in the clear")
	}
}

func TestAVerificationLinkExpiresAndMailIsSpacedOut(t *testing.T) {
	f, mm := mailFixture(t)
	f.register("a@x.io")
	f.s.SendVerification("a@x.io")
	if err := f.s.SendVerification("a@x.io"); !errors.Is(err, ErrTooSoon) {
		t.Fatalf("two emails a moment apart: %v", err)
	}
	tok := mm.link(t, "verify")
	f.now = f.now.Add(25 * time.Hour)
	if err := f.s.VerifyEmail(tok); !errors.Is(err, ErrBadLink) {
		t.Fatalf("an old link worked: %v", err)
	}
}

func verified(t *testing.T, f *fixture, mm *memMailer, email string) {
	t.Helper()
	f.register(email)
	f.s.SendVerification(email)
	if err := f.s.VerifyEmail(mm.link(t, "verify")); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(3 * time.Minute)
}

func TestForgotPasswordSaysNothingAboutWhoHasAnAccount(t *testing.T) {
	f, mm := mailFixture(t)
	f.register("unverified@x.io")
	f.now = f.now.Add(3 * time.Minute)
	for _, e := range []string{"nobody@x.io", "unverified@x.io"} {
		if err := f.s.ForgotPassword(e); err != nil {
			t.Fatalf("%s: %v", e, err)
		}
	}
	if len(mm.sent) != 0 {
		t.Fatalf("a reset went to an unknown or unconfirmed address: %v", mm.sent)
	}
}

func TestAResetNeedsTheLinkAndASecondFactorAndEndsEverySession(t *testing.T) {
	f, mm := mailFixture(t)
	verified(t, f, mm, "a@x.io")
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	_, oldSession, _ := f.s.Verify(ch, f.code("a@x.io"))
	f.now = f.now.Add(31 * time.Second)

	if err := f.s.ForgotPassword("a@x.io"); err != nil {
		t.Fatal(err)
	}
	tok := mm.link(t, "reset")
	if err := f.s.ResetPassword(tok, "brand new password", "000000"); err == nil {
		t.Fatal("reset without the second factor")
	}
	if err := f.s.ResetPassword(tok, "short", f.code("a@x.io")); err == nil {
		t.Fatal("a weak password was set")
	}
	if err := f.s.ResetPassword(strings.Replace(tok, ".", ".x", 1), "brand new password", f.code("a@x.io")); !errors.Is(err, ErrBadLink) {
		t.Fatalf("a forged secret: %v", err)
	}
	if err := f.s.ResetPassword(tok, "brand new password", f.code("a@x.io")); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.s.Session(oldSession); ok {
		t.Fatal("a session from before the reset still works")
	}
	if _, err := f.s.Login("a@x.io", "a long enough password"); err == nil {
		t.Fatal("the old password still works")
	}
	if _, err := f.s.Login("a@x.io", "brand new password"); err != nil {
		t.Fatalf("the new password: %v", err)
	}
	f.now = f.now.Add(31 * time.Second)
	if err := f.s.ResetPassword(tok, "another new password", f.code("a@x.io")); !errors.Is(err, ErrBadLink) {
		t.Fatalf("a reset link worked twice: %v", err)
	}
	if !strings.Contains(mm.sent[len(mm.sent)-1], "password was changed") {
		t.Fatal("no notice that the password changed")
	}
}

func TestAResetLinkExpiresAndALockedAccountWaits(t *testing.T) {
	f, mm := mailFixture(t)
	verified(t, f, mm, "a@x.io")
	f.s.ForgotPassword("a@x.io")
	tok := mm.link(t, "reset")
	f.now = f.now.Add(31 * time.Minute)
	if err := f.s.ResetPassword(tok, "brand new password", f.code("a@x.io")); !errors.Is(err, ErrBadLink) {
		t.Fatalf("an old reset link: %v", err)
	}
	f.s.ForgotPassword("a@x.io")
	tok = mm.link(t, "reset")
	for i := 0; i < 5; i++ {
		f.s.ResetPassword(tok, "brand new password", "000000")
	}
	if err := f.s.ResetPassword(tok, "brand new password", f.code("a@x.io")); !errors.Is(err, ErrLocked) {
		t.Fatalf("a locked account reset: %v", err)
	}
}

func TestWithoutAMailerThereAreNoLinks(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	if err := f.s.ForgotPassword("a@x.io"); !errors.Is(err, ErrNoMail) {
		t.Fatalf("forgot: %v", err)
	}
}

func TestForgotPasswordGivesEveryoneTheSameAnswer(t *testing.T) {
	f, mm := mailFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	verified(t, f, mm, "a@x.io")
	var answers []string
	for _, e := range []string{"a@x.io", "a@x.io", "nobody@x.io"} { // the second is "too soon" for a real account
		w := post(mux, "/auth/password/forgot", `{"email":"`+e+`"}`, nil, nil)
		answers = append(answers, w.Body.String()+string(rune(w.Code)))
	}
	if answers[0] != answers[1] || answers[1] != answers[2] {
		t.Fatalf("answers differ:\n%s", strings.Join(answers, "\n"))
	}
	tok := mm.link(t, "reset")
	w := post(mux, "/auth/password/reset", `{"token":"`+tok+`","password":"brand new password","code":"`+f.code("a@x.io")+`"}`, nil, nil)
	if w.Code != 200 {
		t.Fatalf("reset: %d %s", w.Code, w.Body)
	}
	if evs := f.s.RecentEvents(1); evs[0].Kind != "password_reset" || !evs[0].OK {
		t.Fatalf("audit: %+v", evs)
	}
}
