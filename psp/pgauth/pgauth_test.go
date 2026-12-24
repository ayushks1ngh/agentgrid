package pgauth

import (
	"context"
	"encoding/base32"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/psp/authn"
)

// Run with OPENUPI_TEST_PG set to a scratch database (make test-pg).
func connect(t *testing.T) *Store {
	url := os.Getenv("OPENUPI_TEST_PG")
	if url == "" {
		t.Skip("OPENUPI_TEST_PG is not set")
	}
	s, err := Connect(context.Background(), url, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.pool.Exec(context.Background(), `DELETE FROM auth_account; DELETE FROM auth_session`)
		s.Close()
	})
	s.pool.Exec(context.Background(), `DELETE FROM auth_account; DELETE FROM auth_session`)
	return s
}

func TestAccountsRoundTripAndAGoogleAccountBelongsToOne(t *testing.T) {
	s := connect(t)
	a := authn.Account{Email: "a@x.io", ShopID: "shop-1", PassHash: "h", TOTPConfirmed: true, Recovery: []string{"r1"},
		Passkeys: []authn.Passkey{{ID: "k1", X: make([]byte, 32), Y: make([]byte, 32), SignCount: 3, Name: "Laptop"}}}
	if err := s.Put(a); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Get("A@X.io ")
	if err != nil || !ok || got.ShopID != "shop-1" || !got.TOTPConfirmed || len(got.Recovery) != 1 || got.Passkeys[0].SignCount != 3 {
		t.Fatalf("get: %v %v %+v", ok, err, got)
	}
	if _, ok, err := s.Get("nobody@x.io"); ok || err != nil {
		t.Fatalf("unknown: %v %v", ok, err)
	}
	a.GoogleSub = "g-1"
	if err := s.Put(a); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := s.BySub("g-1"); !ok || got.Email != "a@x.io" {
		t.Fatal("by subject")
	}
	if err := s.Put(authn.Account{Email: "b@x.io", GoogleSub: "g-1"}); err == nil {
		t.Fatal("one Google account was stored on two accounts")
	}
	a.GoogleSub = ""
	if err := s.Put(a); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.BySub("g-1"); ok {
		t.Fatal("unlinking left the subject")
	}
}

func TestSessionsAreSharedAndExpire(t *testing.T) {
	s := connect(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := s.PutSession("d1", authn.SessionRecord{Email: "a@x.io", ShopID: "s", CSRF: "c", Created: now, Last: now}); err != nil {
		t.Fatal(err)
	}
	r, ok, err := s.GetSession("d1")
	if err != nil || !ok || r.Email != "a@x.io" || !r.Created.Equal(now) {
		t.Fatalf("get: %v %v %+v", ok, err, r)
	}
	if err := s.PutSession("d1", authn.SessionRecord{Email: "evil@x.io", Created: now, Last: now}); err == nil {
		t.Fatal("a session digest was overwritten")
	}
	later := now.Add(time.Hour)
	s.TouchSession("d1", later)
	if r, _, _ := s.GetSession("d1"); !r.Last.Equal(later) {
		t.Fatalf("touch: %v", r.Last)
	}
	s.DeleteSession("d1")
	if _, ok, _ := s.GetSession("d1"); ok {
		t.Fatal("deleted session still read")
	}
}

// The real service over Postgres: sign up, sign in, and a second service (another
// replica) accepts the session.
func TestTheServiceRunsOnPostgresAcrossReplicas(t *testing.T) {
	s := connect(t)
	now := time.Unix(1_700_000_000, 0)
	cfg := authn.Config{Key: make([]byte, 32), Iterations: 1000, Sessions: s, Now: func() time.Time { return now },
		ShopOK: func(id, k string) bool { return id == "shop-1" && k == "sk" }}
	one, _ := authn.New(cfg, s)
	two, _ := authn.New(cfg, s)
	e, err := one.Signup("a@x.io", "a long enough password", "shop-1", "sk")
	if err != nil {
		t.Fatal(err)
	}
	sec := strings.ReplaceAll(e.Secret, " ", "")
	code := func() string {
		b, _ := b32(sec)
		return authn.TOTPCode(b, authn.TOTPStep(now))
	}
	if _, _, _, err := one.Confirm(e.Token, code()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(31 * time.Second)
	ch, err := one.Login("a@x.io", "a long enough password")
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := one.Verify(ch, code())
	if err != nil {
		t.Fatal(err)
	}
	if sess, ok := two.Session(tok); !ok || sess.ShopID != "shop-1" {
		t.Fatal("the other replica did not accept the session")
	}
}

func b32(s string) ([]byte, error) {
	return base32NoPad.DecodeString(s)
}

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)
