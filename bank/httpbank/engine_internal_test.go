package httpbank

import (
	"errors"
	"strings"
	"testing"
)

func TestScrubKeepsASecretOutOfAnError(t *testing.T) {
	err := scrub(errors.New(`Get "https://x/?key=s3cr3t-value": boom`), "s3cr3t-value")
	if strings.Contains(err.Error(), "s3cr3t-value") || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatal(err)
	}
	same := errors.New("plain")
	if scrub(same, "s3cr3t-value") != same || scrub(same, "") != same {
		t.Fatal("an error without the secret should pass through unchanged")
	}
}

func TestPointersFollowRFC6901(t *testing.T) {
	doc := map[string]any{"a": map[string]any{"b/c": []any{"x", map[string]any{"~k": 7.0}}}}
	for ptr, want := range map[string]any{"/a/b~1c/0": "x", "/a/b~1c/1/~0k": 7.0} {
		if got, ok := lookup(doc, ptr); !ok || got != want {
			t.Errorf("%s: %v %v", ptr, got, ok)
		}
	}
	for _, ptr := range []string{"/a/zzz", "/a/b~1c/2", "/a/b~1c/-1", "/a/b~1c/x", "/a/b~1c/0/deeper"} {
		if _, ok := lookup(doc, ptr); ok {
			t.Errorf("%s was found", ptr)
		}
	}
}
