package authn

import (
	"testing"
	"time"
)

// Changing the password from the console needs the current password and a code, ends every other
// session and leaves the caller on a fresh one (ADR-098).
func TestChangingThePasswordNeedsBothProofsAndEndsOtherSessions(t *testing.T) {
	f, mm := mailFixture(t)
	verified(t, f, mm, "a@x.io")
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	_, other, _ := f.s.Verify(ch, f.code("a@x.io"))
	f.now = f.now.Add(31 * time.Second)

	if _, err := f.s.ChangePassword("a@x.io", "the wrong password", "brand new password", f.code("a@x.io")); err == nil {
		t.Fatal("changed without the current password")
	}
	f.now = f.now.Add(31 * time.Second)
	if _, err := f.s.ChangePassword("a@x.io", "a long enough password", "brand new password", "000000"); err == nil {
		t.Fatal("changed without a code")
	}
	f.now = f.now.Add(31 * time.Second)
	if _, err := f.s.ChangePassword("a@x.io", "a long enough password", "short", f.code("a@x.io")); err == nil {
		t.Fatal("a weak password was set")
	}
	f.now = f.now.Add(31 * time.Second)
	fresh, err := f.s.ChangePassword("a@x.io", "a long enough password", "brand new password", f.code("a@x.io"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.s.Session(other); ok {
		t.Fatal("another browser is still signed in after the change")
	}
	if _, ok := f.s.Session(fresh); !ok {
		t.Fatal("the caller was not left signed in")
	}
	if _, err := f.s.Login("a@x.io", "brand new password"); err != nil {
		t.Fatalf("the new password: %v", err)
	}
}

func TestSigningOutOtherBrowsersNeedsACodeAndKeepsThisOne(t *testing.T) {
	f, mm := mailFixture(t)
	verified(t, f, mm, "a@x.io")
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	_, other, _ := f.s.Verify(ch, f.code("a@x.io"))
	f.now = f.now.Add(31 * time.Second)
	if _, err := f.s.EndOtherSessions("a@x.io", "000000"); err == nil {
		t.Fatal("ended sessions without a code")
	}
	if _, ok := f.s.Session(other); !ok {
		t.Fatal("a refused request still ended a session")
	}
	fresh, err := f.s.EndOtherSessions("a@x.io", f.code("a@x.io"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.s.Session(other); ok {
		t.Fatal("the other browser is still signed in")
	}
	if _, ok := f.s.Session(fresh); !ok {
		t.Fatal("this browser was signed out too")
	}
}

func TestAProfileKeepsAShortPrintableName(t *testing.T) {
	f, mm := mailFixture(t)
	verified(t, f, mm, "a@x.io")
	p, err := f.s.SetProfile("a@x.io", Profile{Name: "  Asha\u0007 Rao ", Lang: "en", Use: "shop"})
	if err != nil || p.Name != "Asha Rao" {
		t.Fatalf("name %q, %v", p.Name, err)
	}
	long := ""
	for len(long) < 61 {
		long += "a"
	}
	if _, err := f.s.SetProfile("a@x.io", Profile{Name: long, Lang: "en", Use: "shop"}); err == nil {
		t.Fatal("a 61-character name was kept")
	}
}
