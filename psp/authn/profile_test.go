package authn

import (
	"strings"
	"testing"
)

func TestTheWelcomeAnswersAreCheckedAndKept(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	if p := f.s.ProfileOf("a@x.io"); !p.Onboarded.IsZero() {
		t.Fatal("a new account is already onboarded")
	}
	for name, p := range map[string]Profile{
		"language":  {Lang: "fr", Use: "shop"},
		"use":       {Lang: "hi", Use: "bank"},
		"agent":     {Lang: "hi", Use: "build", Agent: "skynet"},
		"long name": {Lang: "hi", Use: "shop", Business: strings.Repeat("a", 81)},
	} {
		if _, err := f.s.SetProfile("a@x.io", p); err == nil {
			t.Errorf("%s: an answer off the list was saved", name)
		}
	}
	p, err := f.s.SetProfile("a@x.io", Profile{Lang: "ta", Use: "agent", Agent: "claude-code", Business: "  Chai\u0007 Corner "})
	if err != nil {
		t.Fatal(err)
	}
	got := f.s.ProfileOf("a@x.io")
	if got.Lang != "ta" || got.Agent != "claude-code" || got.Business != "Chai Corner" || got.Onboarded.IsZero() || !got.Onboarded.Equal(p.Onboarded) {
		t.Fatalf("saved: %+v", got)
	}
	first := got.Onboarded
	f.now = f.now.Add(1000)
	if _, err := f.s.SetProfile("a@x.io", Profile{Lang: "en", Use: "shop"}); err != nil {
		t.Fatal(err)
	}
	if again := f.s.ProfileOf("a@x.io"); again.Lang != "en" || !again.Onboarded.Equal(first) {
		t.Fatalf("changing an answer moved the onboarding time: %+v", again)
	}
}
