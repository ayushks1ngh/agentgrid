package admin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUsersAreValidated(t *testing.T) {
	good := HashUserToken("t1")
	other := HashUserToken("t2")
	for name, entries := range map[string][]UserEntry{
		"none":                  nil,
		"upper case":            {{ID: "Alice", TokenSHA256: good}},
		"too short":             {{ID: "a", TokenSHA256: good}},
		"looks like an agent":   {{ID: "agent-1", TokenSHA256: good}},
		"looks like autonomy":   {{ID: "autonomy-x", TokenSHA256: good}},
		"looks like a psp":      {{ID: "psp-alpha", TokenSHA256: good}},
		"twice":                 {{ID: "alice", TokenSHA256: good}, {ID: "alice", TokenSHA256: other}},
		"one token for two":     {{ID: "alice", TokenSHA256: good}, {ID: "bob", TokenSHA256: good}},
		"not a digest":          {{ID: "alice", TokenSHA256: "abc"}},
		"a token, not a digest": {{ID: "alice", TokenSHA256: "t1"}},
	} {
		if _, err := NewUsers(entries); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewUsers([]UserEntry{{ID: "alice", TokenSHA256: good}, {ID: "bob.k", TokenSHA256: other}}); err != nil {
		t.Fatal(err)
	}
}

func TestUsersFileRefusesUnknownFields(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "users.json")
	os.WriteFile(p, []byte(`[{"id":"alice","tokenSha256":"`+HashUserToken("x")+`","admin":true}]`), 0o600)
	if _, err := LoadUsers(p); err == nil {
		t.Fatal("a field nothing reads was accepted")
	}
	os.WriteFile(p, []byte(`[{"id":"alice","tokenSha256":"`+HashUserToken("x")+`"}]`), 0o600)
	u, err := LoadUsers(p)
	if err != nil {
		t.Fatal(err)
	}
	if who, ok := u.Who("x"); !ok || who != "alice" {
		t.Fatalf("%q %v", who, ok)
	}
	if _, ok := u.Who("y"); ok {
		t.Fatal("wrong token matched")
	}
	if _, ok := u.Who(""); ok {
		t.Fatal("empty token matched")
	}
}

// The credential decides who acts. A header naming someone else changes nothing,
// and the shared token is not accepted when users are configured.
func TestTheCredentialIsTheActor(t *testing.T) {
	users, err := NewUsers([]UserEntry{{ID: "alice", TokenSHA256: HashUserToken("alice-tok")}, {ID: "bob", TokenSHA256: HashUserToken("bob-tok")}})
	if err != nil {
		t.Fatal(err)
	}
	c := &Console{Users: users, Token: "shared"}
	h := c.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(user(r))) }))
	do := func(method, token, header string) (int, string) {
		req := httptest.NewRequest(method, "/api/x", strings.NewReader(""))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if header != "" {
			req.Header.Set("X-Admin-User", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	for _, c := range []struct {
		name, method, token, header, want string
		code                              int
	}{
		{"alice", "POST", "alice-tok", "", "alice", 200},
		{"alice claims to be bob", "POST", "alice-tok", "bob", "alice", 200},
		{"bob claims to be alice", "POST", "bob-tok", " ALICE ", "bob", 200},
		{"a read needs no header", "GET", "bob-tok", "", "bob", 200},
		{"the shared token is off", "POST", "shared", "alice", "", 401},
		{"no token", "POST", "", "alice", "", 401},
		{"a wrong token", "GET", "nope", "", "", 401},
	} {
		code, body := do(c.method, c.token, c.header)
		if code != c.code || (c.code == 200 && body != c.want) {
			t.Errorf("%s: %d %q, want %d %q", c.name, code, body, c.code, c.want)
		}
	}
}

// Two approvals by one credential are one person, however the header is spelled.
func TestOneCredentialIsOneActorAcrossHeaders(t *testing.T) {
	users, _ := NewUsers([]UserEntry{{ID: "alice", TokenSHA256: HashUserToken("alice-tok")}})
	c := &Console{Users: users}
	var seen []string
	h := c.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = append(seen, user(r)) }))
	for _, name := range []string{"alice", "bob", "carol"} {
		req := httptest.NewRequest("POST", "/api/x", strings.NewReader(""))
		req.Header.Set("Authorization", "Bearer alice-tok")
		req.Header.Set("X-Admin-User", name)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	for _, s := range seen {
		if s != "alice" {
			t.Fatalf("actors %v", seen)
		}
	}
}
