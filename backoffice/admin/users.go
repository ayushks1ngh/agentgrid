package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
)

// A Users directory gives each person of the console a credential of their own
// (ADR-031). The person is who the credential says, never a name the caller
// types, so a rule that needs two different people can be met only by two
// credentials.
type Users struct {
	users []account
}

type account struct {
	id   string
	hash [sha256.Size]byte
}

// UserEntry is one person in the users file. The token itself is never stored:
// only its SHA-256, as for agent tokens.
type UserEntry struct {
	ID          string `json:"id"`
	TokenSHA256 string `json:"tokenSha256"`
}

var userIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,31}$`)

// HashUserToken is the digest a users file holds for a token.
func HashUserToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// NewUsers validates the entries. It refuses a name an agent or the autonomy
// controller could be recorded under, two people with one name (ignoring case)
// or one token, and a digest that is not a SHA-256.
func NewUsers(entries []UserEntry) (*Users, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("users: no users")
	}
	u := &Users{}
	names, hashes := map[string]bool{}, map[string]bool{}
	for i, e := range entries {
		if !userIDRe.MatchString(e.ID) {
			return nil, fmt.Errorf("users: entry %d: id %q must be 2 to 32 lowercase letters, digits, dot, dash or underscore", i, e.ID)
		}
		if strings.HasPrefix(e.ID, "agent") || strings.HasPrefix(e.ID, "autonomy") || strings.HasPrefix(e.ID, "psp-") || strings.HasPrefix(e.ID, "system") {
			return nil, fmt.Errorf("users: entry %d: id %q looks like an agent, a participant or the system", i, e.ID)
		}
		if names[e.ID] {
			return nil, fmt.Errorf("users: %q appears twice", e.ID)
		}
		names[e.ID] = true
		raw, err := hex.DecodeString(strings.ToLower(e.TokenSHA256))
		if err != nil || len(raw) != sha256.Size {
			return nil, fmt.Errorf("users: %q: tokenSha256 must be 64 hex characters", e.ID)
		}
		if hashes[string(raw)] {
			return nil, fmt.Errorf("users: %q has the same token as another user", e.ID)
		}
		hashes[string(raw)] = true
		var d [sha256.Size]byte
		copy(d[:], raw)
		u.users = append(u.users, account{id: e.ID, hash: d})
	}
	return u, nil
}

// LoadUsers reads a users file: a JSON array of {"id", "tokenSha256"}.
func LoadUsers(path string) (*Users, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entries []UserEntry
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return nil, fmt.Errorf("users: %s: %w", path, err)
	}
	return NewUsers(entries)
}

// Who returns the person a token belongs to. Every user is compared, with no
// early exit, so the time taken does not say which one matched.
func (u *Users) Who(token string) (string, bool) {
	if u == nil || token == "" {
		return "", false
	}
	h := sha256.Sum256([]byte(token))
	found := ""
	for _, x := range u.users {
		if subtle.ConstantTimeCompare(h[:], x.hash[:]) == 1 {
			found = x.id
		}
	}
	return found, found != ""
}

type actorKey struct{}

// withActor records the authenticated person for the handlers.
func withActor(r *http.Request, who string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), actorKey{}, who))
}
