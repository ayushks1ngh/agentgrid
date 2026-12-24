package app_test

import (
	"regexp"
	"strings"
	"testing"
)

// The sidebar, the loaders and the sections must agree (ADR-064): a tab with no loader
// or section would throw when chosen, and a shortcut letter used twice would jump to
// only one of its tabs.
func TestEverySidebarTabHasASectionALoaderAndItsOwnShortcut(t *testing.T) {
	b, err := webFS.ReadFile("web/console.html")
	if err != nil {
		t.Fatal(err)
	}
	page := withScripts(t, string(b))
	loaders := regexp.MustCompile(`const loaders = \{([^}]*)\}`).FindStringSubmatch(page)
	if loaders == nil {
		t.Fatal("the loaders table was not found")
	}
	tabs := regexp.MustCompile(`data-tab="([a-z]+)" data-key="([a-z])"`).FindAllStringSubmatch(page, -1)
	if len(tabs) < 10 {
		t.Fatalf("found %d sidebar tabs; the pattern may have stopped matching", len(tabs))
	}
	keys := map[string]string{}
	seen := map[string]bool{}
	for _, m := range tabs {
		tab, key := m[1], m[2]
		seen[tab] = true
		if !regexp.MustCompile(`\b` + tab + `: load`).MatchString(loaders[1]) {
			t.Errorf("tab %s has no loader", tab)
		}
		if !strings.Contains(page, `<section id="`+tab+`"`) {
			t.Errorf("tab %s has no section", tab)
		}
		if other, dup := keys[key]; dup {
			t.Errorf("shortcut g %s is used by %s and %s", key, other, tab)
		}
		keys[key] = tab
	}
	for _, m := range regexp.MustCompile(`\b([a-z]+): load`).FindAllStringSubmatch(loaders[1], -1) {
		if !seen[m[1]] {
			t.Errorf("loader %s has no sidebar tab", m[1])
		}
	}
}
