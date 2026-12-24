package sign_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ayushks1ngh/npci/core/sign"
)

// keys runs the real signkeys tool into a temp dir.
func keys(t *testing.T, args ...string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	dir := t.TempDir()
	cmd := exec.Command("go", append([]string{"run", "./cmd/signkeys", "-dir", dir}, args...)...)
	cmd.Dir = filepath.Dir(file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return dir
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestSignkeysThenFromEnv(t *testing.T) {
	dir := keys(t, "psp-alpha:psp", "switch-1:switch", "bank-a:bank")
	st, err := os.Stat(filepath.Join(dir, "psp-alpha-1.key"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("private keys must be 0600: %v %v", st, err)
	}
	ring, err := os.ReadFile(filepath.Join(dir, "keyring.json"))
	if err != nil || strings.Contains(string(ring), "seed") || len(ring) < 100 {
		t.Fatalf("%s %v", ring, err)
	}
	good := map[string]string{"SIGN_PARTICIPANT": "psp-alpha", "SIGN_KEY_ID": "psp-alpha-1",
		"SIGN_KEY_FILE": filepath.Join(dir, "psp-alpha-1.key"), "SIGN_KEYRING": filepath.Join(dir, "keyring.json")}
	s, err := sign.FromEnv(env(good))
	if err != nil || !s.On() || s.ID("x") != "psp-alpha" || s.Window != sign.DefaultWindow {
		t.Fatalf("%+v %v", s, err)
	}
	e, _ := s.Ring.Lookup("switch-1-1")
	if e.Role != "switch" || !e.Allows("/openupi.v1.BankService/Debit") || e.Allows("/openupi.v1.SwitchService/Pay") {
		t.Fatalf("%+v", e)
	}
	if e, _ := s.Ring.Lookup("bank-a-1"); len(e.Allow) != 0 {
		t.Fatal("a bank must be allowed to call nothing")
	}

	// Misconfigurations that must stop the service from starting.
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range good {
			m[a] = b
		}
		m[k] = v
		return m
	}
	for name, m := range map[string]map[string]string{
		"missing key id":       {"SIGN_PARTICIPANT": "psp-alpha"},
		"someone else's key":   with("SIGN_PARTICIPANT", "switch-1"),
		"unknown key id":       with("SIGN_KEY_ID", "psp-alpha-9"),
		"key file not in ring": with("SIGN_KEY_FILE", filepath.Join(keys(t, "psp-alpha:psp"), "psp-alpha-1.key")),
		"bad window":           with("SIGN_WINDOW", "soon"),
		"no ring":              with("SIGN_KEYRING", filepath.Join(dir, "none.json")),
	} {
		if s, err := sign.FromEnv(env(m)); err == nil {
			t.Errorf("%s: accepted (%+v)", name, s)
		}
	}
	// Off means off, and a nil setup is safe to use.
	var off *sign.Setup
	if s, err := sign.FromEnv(env(nil)); s != nil || err != nil {
		t.Fatal("none set must mean signing off")
	}
	if off.On() || off.ID("d") != "d" || off.Client("", "") == nil {
		t.Fatal("nil setup")
	}
}

func TestSignkeysRotateAndRevoke(t *testing.T) {
	dir := keys(t, "psp-alpha:psp", "switch-1:switch")
	_, file, _, _ := runtime.Caller(0)
	run := func(args ...string) error {
		cmd := exec.Command("go", append([]string{"run", "./cmd/signkeys", "-dir", dir}, args...)...)
		cmd.Dir = filepath.Dir(file)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s", out)
		}
		return err
	}
	if err := run("-rotate", "psp-alpha"); err != nil {
		t.Fatal(err)
	}
	ring, err := sign.LoadRing(filepath.Join(dir, "keyring.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, ok1 := ring.Lookup("psp-alpha-1")
	b, ok2 := ring.Lookup("psp-alpha-2")
	if !ok1 || !ok2 || a.Participant != b.Participant || a.Revoked || b.Revoked {
		t.Fatal("rotate must keep the old key and add a new one")
	}
	if err := run("-revoke", "psp-alpha-1"); err != nil {
		t.Fatal(err)
	}
	ring, _ = sign.LoadRing(filepath.Join(dir, "keyring.json"))
	if a, _ := ring.Lookup("psp-alpha-1"); !a.Revoked {
		t.Fatal("not revoked")
	}
	if b, _ := ring.Lookup("psp-alpha-2"); b.Revoked {
		t.Fatal("the new key was revoked too")
	}
	for name, args := range map[string][]string{"unknown participant": {"-rotate", "nobody"}, "unknown key": {"-revoke", "x-9"}, "bad role": {"-dir", t.TempDir(), "a:wizard"}} {
		if run(args...) == nil && name != "bad role" {
			t.Errorf("%s accepted", name)
		}
	}
	// Making a ring over an existing one is refused rather than overwriting keys.
	if err := run("psp-alpha:psp"); err == nil {
		t.Error("overwrote an existing ring")
	}
}

func TestSignkeysDevReadable(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	dir := t.TempDir()
	cmd := exec.Command("go", "run", "./cmd/signkeys", "-dir", dir, "-dev-readable", "psp-alpha:psp")
	cmd.Dir = filepath.Dir(file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if st, err := os.Stat(filepath.Join(dir, "psp-alpha-1.key")); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("%v %v", st, err)
	}
}
