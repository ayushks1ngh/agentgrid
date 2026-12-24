package app_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The OpenAPI description is the docs site's and the SDKs' source (ADR-060). Every /gw/v1 route
// the server registers must be in it, and nothing in it may be a route that does not exist.
func TestTheOpenAPIDescriptionMatchesTheRoutes(t *testing.T) {
	raw, err := os.ReadFile("web/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("openapi.json: %v", err)
	}
	norm := regexp.MustCompile(`\{[^}]+\}`)
	inSpec := map[string]bool{}
	for p, ops := range spec.Paths {
		for m := range ops {
			if m == "parameters" {
				continue
			}
			inSpec[strings.ToUpper(m)+" "+norm.ReplaceAllString(p, "{}")] = true
		}
	}
	re := regexp.MustCompile(`mux\.HandleFunc\("((GET|POST) /gw/v1/[^"]+)"`)
	files, _ := filepath.Glob("*.go")
	registered := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f)
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			registered[norm.ReplaceAllString(m[1], "{}")] = true
		}
	}
	for r := range registered {
		if !inSpec[r] {
			t.Errorf("%s is not in web/openapi.json", r)
		}
	}
	for r := range inSpec {
		if !registered[r] {
			t.Errorf("web/openapi.json describes %s, which the server does not have", r)
		}
	}
}

// Every operation with a body carries an example, so the docs page's Send works as written.
func TestEveryBodyHasAnExample(t *testing.T) {
	raw, _ := os.ReadFile("web/openapi.json")
	var spec struct {
		Paths map[string]map[string]json.RawMessage
	}
	json.Unmarshal(raw, &spec)
	for p, ops := range spec.Paths {
		for m, o := range ops {
			var op struct {
				RequestBody *struct {
					Content map[string]struct {
						Example json.RawMessage
					}
				}
			}
			if json.Unmarshal(o, &op) != nil || op.RequestBody == nil {
				continue
			}
			if len(op.RequestBody.Content["application/json"].Example) == 0 {
				t.Errorf("%s %s has a body without an example", m, p)
			}
		}
	}
}
