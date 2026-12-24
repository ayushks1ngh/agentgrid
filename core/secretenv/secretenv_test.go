package secretenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestASecretComesFromItsFile(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "auth_key")
	os.WriteFile(f, []byte("s3cret-value\n"), 0o600)
	t.Setenv("DEMO_KEY", "")
	t.Setenv("DEMO_KEY_FILE", f)
	t.Setenv("OTHER_TOKEN", "from-env")
	if err := Load("DEMO_KEY", "OTHER_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DEMO_KEY") != "s3cret-value" {
		t.Fatalf("DEMO_KEY = %q", os.Getenv("DEMO_KEY"))
	}
	if os.Getenv("OTHER_TOKEN") != "from-env" {
		t.Fatal("a secret without a file was changed")
	}
	if os.Getenv("DEMO_KEY_FILE") != "" {
		t.Fatal("the file's path stays in the environment for child processes to find")
	}
}

func TestAmbiguousMissingEmptyOrHugeFilesStopStartUp(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	os.WriteFile(empty, []byte("\n"), 0o600)
	huge := filepath.Join(dir, "huge")
	os.WriteFile(huge, []byte(strings.Repeat("x", maxSecret+1)), 0o600)
	ok := filepath.Join(dir, "ok")
	os.WriteFile(ok, []byte("v"), 0o600)
	for name, set := range map[string][2]string{
		"both set": {"set-in-env", ok},
		"missing":  {"", filepath.Join(dir, "nope")},
		"empty":    {"", empty},
		"huge":     {"", huge},
		"a folder": {"", dir},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DEMO_KEY", set[0])
			t.Setenv("DEMO_KEY_FILE", set[1])
			if err := Load("DEMO_KEY"); err == nil {
				t.Fatalf("%s: started anyway", name)
			}
		})
	}
}
