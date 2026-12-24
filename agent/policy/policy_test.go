package policy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func newPolicy(t *testing.T) *Static {
	t.Helper()
	s, err := New(File{Agents: []AgentConfig{
		{ID: "explainer", TokenSHA256: HashToken("tok-explainer"), Level: L1, Tools: []string{"get_transaction"}},
		{ID: "manual", TokenSHA256: HashToken("tok-manual"), Level: L0, Tools: []string{"get_transaction"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAuthenticate(t *testing.T) {
	s := newPolicy(t)
	ctx := context.Background()
	id, err := s.Authenticate(ctx, "tok-explainer")
	if err != nil || id.ID != "explainer" || id.Level != L1 {
		t.Fatalf("%+v %v", id, err)
	}
	for _, bad := range []string{"", "nope", "tok-explainer "} {
		if _, err := s.Authenticate(ctx, bad); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestAuthorize(t *testing.T) {
	s := newPolicy(t)
	ctx := context.Background()
	ex := Identity{ID: "explainer", Level: L1}
	if err := s.Authorize(ctx, ex, "get_transaction", Read); err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(ctx, ex, "list_disputes", Read); !errors.Is(err, ErrDenied) {
		t.Fatalf("tool not on the list: %v", err)
	}
	// Even if listed, a write-capable tool needs L2.
	if err := s.Authorize(ctx, ex, "get_transaction", Act); !errors.Is(err, ErrDenied) {
		t.Fatalf("act at L1: %v", err)
	}
	if err := s.Authorize(ctx, Identity{ID: "manual", Level: L0}, "get_transaction", Read); !errors.Is(err, ErrDenied) {
		t.Fatalf("L0 must have no tools: %v", err)
	}
	if err := s.Authorize(ctx, Identity{ID: "ghost", Level: L3}, "get_transaction", Read); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("unknown agent: %v", err)
	}
}

// The level comes from the file, not from the identity a caller presents.
func TestAuthorizeIgnoresClaimedLevel(t *testing.T) {
	s := newPolicy(t)
	liar := Identity{ID: "manual", Level: L3}
	if err := s.Authorize(context.Background(), liar, "get_transaction", Read); !errors.Is(err, ErrDenied) {
		t.Fatalf("%v", err)
	}
}

func TestKillSwitches(t *testing.T) {
	s := newPolicy(t)
	ctx := context.Background()
	id := Identity{ID: "explainer", Level: L1}

	s.Kill("explainer")
	if _, err := s.Authenticate(ctx, "tok-explainer"); !errors.Is(err, ErrKilled) {
		t.Fatalf("%v", err)
	}
	if err := s.Authorize(ctx, id, "get_transaction", Read); !errors.Is(err, ErrKilled) {
		t.Fatalf("%v", err)
	}
	s.Resume("explainer")
	if err := s.Authorize(ctx, id, "get_transaction", Read); err != nil {
		t.Fatal(err)
	}

	s.KillAll()
	if err := s.Authorize(ctx, id, "get_transaction", Read); !errors.Is(err, ErrKilled) {
		t.Fatalf("%v", err)
	}
	s.ResumeAll()

	s.KillFile = filepath.Join(t.TempDir(), "stop")
	if err := s.Authorize(ctx, id, "get_transaction", Read); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.KillFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(ctx, id, "get_transaction", Read); !errors.Is(err, ErrKilled) {
		t.Fatalf("kill file: %v", err)
	}
	os.Remove(s.KillFile)
	if err := s.Authorize(ctx, id, "get_transaction", Read); err != nil {
		t.Fatalf("removing the file resumes: %v", err)
	}
}

func TestNewRejectsBadFiles(t *testing.T) {
	good := HashToken("x")
	for name, f := range map[string]File{
		"no id":      {Agents: []AgentConfig{{TokenSHA256: good}}},
		"short hash": {Agents: []AgentConfig{{ID: "a", TokenSHA256: "abc"}}},
		"duplicate":  {Agents: []AgentConfig{{ID: "a", TokenSHA256: good}, {ID: "a", TokenSHA256: good}}},
		"bad level":  {Agents: []AgentConfig{{ID: "a", TokenSHA256: good, Level: 9}}},
	} {
		if _, err := New(f); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "p.json")
	os.WriteFile(p, []byte(`{"agents":[{"id":"a","tokenSha256":"`+HashToken("x")+`","level":1,"tols":["x"]}]}`), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("a misspelt field must not silently drop the allow-list")
	}
}
