package authn

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Account is one person who may open a shop's console.
type Account struct {
	Email         string    `json:"email"`
	ShopID        string    `json:"shopId"`
	SelfServe     bool      `json:"selfServe,omitempty"` // the shop was made for this person at sign-up (ADR-096), not proved with a key
	PassHash      string    `json:"passHash"`            // empty for an account made with Google: it has no password
	GoogleSub     string    `json:"googleSub,omitempty"` // the linked Google account's stable id
	Passkeys      []Passkey `json:"passkeys,omitempty"`  // second factors besides the authenticator app
	EmailVerified bool      `json:"emailVerified,omitempty"`
	VerifyHash    string    `json:"verifyHash,omitempty"` // SHA-256 of the email-verification secret
	VerifyExp     time.Time `json:"verifyExp,omitempty"`
	ResetHash     string    `json:"resetHash,omitempty"` // SHA-256 of the password-reset secret
	ResetExp      time.Time `json:"resetExp,omitempty"`
	LastMail      time.Time `json:"lastMail,omitempty"`   // the last link sent, to space them out
	Role          string    `json:"role,omitempty"`       // owner, admin, finance, support, developer (empty: owner)
	InviteHash    string    `json:"inviteHash,omitempty"` // a pending invite: SHA-256 of its secret
	InviteExp     time.Time `json:"inviteExp,omitempty"`
	InvitedBy     string    `json:"invitedBy,omitempty"`
	TOTPSealed    string    `json:"totpSealed"`
	TOTPConfirmed bool      `json:"totpConfirmed"`
	LastStep      int64     `json:"lastStep"`
	Recovery      []string  `json:"recovery"` // SHA-256 of each unused recovery code
	Failures      int       `json:"failures"`
	LockedUntil   time.Time `json:"lockedUntil"`
	Created       time.Time `json:"created"`
	Profile       Profile   `json:"profile,omitempty"` // the welcome answers (ADR-086)
}

// Store keeps accounts. It is a port: a database adapter can replace the file.
type Store interface {
	Get(email string) (Account, bool, error)
	BySub(googleSub string) (Account, bool, error)
	ByPasskey(credentialID string) (Account, bool, error) // one-tap passkey sign-in (ADR-085)
	ByShop(shopID string) ([]Account, error)
	Put(Account) error
	Delete(email string) error
}

func normEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

// MemStore keeps accounts in memory; with a path it also writes them to a file
// (mode 0600, replaced atomically) on every change and reads it back at start.
type MemStore struct {
	mu   sync.Mutex
	m    map[string]Account
	path string
}

// NewMemStore returns an empty in-memory store.
func NewMemStore() *MemStore { return &MemStore{m: map[string]Account{}} }

// OpenFileStore loads path (absent is fine) and saves back to it.
func OpenFileStore(path string) (*MemStore, error) {
	s := &MemStore{m: map[string]Account{}, path: path}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Account
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("authn: %s: %w", path, err)
	}
	for _, a := range list {
		s.m[normEmail(a.Email)] = a
	}
	return s, nil
}

func (s *MemStore) Get(email string) (Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.m[normEmail(email)]
	a.Recovery = append([]string(nil), a.Recovery...)
	a.Passkeys = append([]Passkey(nil), a.Passkeys...)
	return a, ok, nil
}

func (s *MemStore) ByPasskey(id string) (Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		return Account{}, false, nil
	}
	for _, a := range s.m {
		for _, p := range a.Passkeys {
			if p.ID == id {
				a.Recovery = append([]string(nil), a.Recovery...)
				a.Passkeys = append([]Passkey(nil), a.Passkeys...)
				return a, true, nil
			}
		}
	}
	return Account{}, false, nil
}

func (s *MemStore) BySub(sub string) (Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sub == "" {
		return Account{}, false, nil
	}
	for _, a := range s.m {
		if a.GoogleSub == sub {
			a.Recovery = append([]string(nil), a.Recovery...)
			a.Passkeys = append([]Passkey(nil), a.Passkeys...)
			return a, true, nil
		}
	}
	return Account{}, false, nil
}

func (s *MemStore) ByShop(shopID string) ([]Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Account{}
	for _, a := range s.m {
		if a.ShopID == shopID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *MemStore) Delete(email string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, had := s.m[normEmail(email)]
	delete(s.m, normEmail(email))
	if s.path != "" {
		if err := s.saveLocked(); err != nil {
			if had {
				s.m[normEmail(email)] = old
			}
			return err
		}
	}
	return nil
}

func (s *MemStore) Put(a Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, had := s.m[normEmail(a.Email)]
	s.m[normEmail(a.Email)] = a
	if s.path == "" {
		return nil
	}
	if err := s.saveLocked(); err != nil {
		if had {
			s.m[normEmail(a.Email)] = old
		} else {
			delete(s.m, normEmail(a.Email))
		}
		return err
	}
	return nil
}

func (s *MemStore) saveLocked() error {
	list := make([]Account, 0, len(s.m))
	for _, a := range s.m {
		list = append(list, a)
	}
	raw, err := json.MarshalIndent(list, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".accounts-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}
