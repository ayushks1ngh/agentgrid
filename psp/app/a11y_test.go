package app_test

import (
	"regexp"
	"strings"
	"testing"
)

// The console is read by keyboard and screen reader too: every table says what it lists,
// every control has a name, and a skip link jumps past the header and sidebar.
func TestTheConsoleIsNamedForAssistiveTechnology(t *testing.T) {
	b, err := webFS.ReadFile("web/console.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	tables := regexp.MustCompile(`<table[^>]*>`).FindAllString(page, -1)
	if len(tables) < 20 {
		t.Fatalf("found only %d tables; the pattern may have stopped matching", len(tables))
	}
	for _, tb := range tables {
		if !strings.Contains(tb, "aria-label=") && !strings.Contains(tb, "aria-labelledby=") {
			t.Errorf("a table has no name: %s", tb)
		}
	}
	for _, id := range []string{"ai-q", "ivm-text", "pal-q"} {
		if !regexp.MustCompile(`id="` + id + `"[^>]*aria-label="[^"]+"`).MatchString(page) {
			t.Errorf("#%s has no accessible name", id)
		}
	}
	if !strings.Contains(page, `<a class="skip" href="#app">`) || !strings.Contains(page, `<main id="app" tabindex="-1">`) {
		t.Error("the console lost its skip link")
	}
}

// Focus outlines and reduced motion live in tokens.css, so every page that links it has them.
func TestEveryPageGetsFocusAndReducedMotionRules(t *testing.T) {
	b, err := webFS.ReadFile("web/tokens.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)
	for _, want := range []string{":focus-visible { outline: 2px solid var(--accent)", "prefers-reduced-motion: reduce", ".skip:focus"} {
		if !strings.Contains(css, want) {
			t.Errorf("tokens.css lacks %q", want)
		}
	}
}
