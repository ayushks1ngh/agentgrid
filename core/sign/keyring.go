package sign

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// Entry is one public key and what its owner may do.
type Entry struct {
	KeyID       string
	Participant string
	Role        string
	Key         ed25519.PublicKey
	NotBefore   time.Time
	NotAfter    time.Time
	Revoked     bool
	// Allow lists the procedures the participant may call: an exact path, or
	// a prefix ending in "*". Empty allows nothing.
	Allow []string
}

// Allows reports whether the participant may call path.
func (e Entry) Allows(path string) bool {
	for _, a := range e.Allow {
		if a == path || (strings.HasSuffix(a, "*") && strings.HasPrefix(path, strings.TrimSuffix(a, "*"))) {
			return true
		}
	}
	return false
}

// KeyRing finds a key by id. A registry service can implement it.
type KeyRing interface {
	Lookup(keyID string) (Entry, bool)
}

// File format.
type FileParticipant struct {
	ID    string    `json:"id"`
	Role  string    `json:"role"`
	Allow []string  `json:"allow"`
	Keys  []FileKey `json:"keys"`
}

type FileKey struct {
	ID        string    `json:"id"`
	PublicKey string    `json:"publicKey"` // base64 (standard) of the 32-byte key
	NotBefore time.Time `json:"notBefore,omitempty"`
	NotAfter  time.Time `json:"notAfter,omitempty"`
	Revoked   bool      `json:"revoked,omitempty"`
}

type File struct {
	Participants []FileParticipant `json:"participants"`
}

// Ring is a KeyRing from a File that can be replaced while running.
type Ring struct {
	m atomic.Pointer[map[string]Entry]
}

// NewRing builds a ring from a parsed file.
func NewRing(f File) (*Ring, error) {
	r := &Ring{}
	if err := r.Replace(f); err != nil {
		return nil, err
	}
	return r, nil
}

// Replace checks f and swaps it in. A bad file changes nothing.
func (r *Ring) Replace(f File) error {
	m := map[string]Entry{}
	seenP := map[string]bool{}
	for _, p := range f.Participants {
		if p.ID == "" {
			return errors.New("sign: a participant has no id")
		}
		if seenP[p.ID] {
			return fmt.Errorf("sign: participant %q listed twice", p.ID)
		}
		seenP[p.ID] = true
		for _, a := range p.Allow {
			if !strings.HasPrefix(a, "/") {
				return fmt.Errorf("sign: %s allows %q, which is not a path", p.ID, a)
			}
		}
		for _, k := range p.Keys {
			if k.ID == "" {
				return fmt.Errorf("sign: %s has a key with no id", p.ID)
			}
			if _, dup := m[k.ID]; dup {
				return fmt.Errorf("sign: key id %q is used twice", k.ID)
			}
			raw, err := base64.StdEncoding.DecodeString(k.PublicKey)
			if err != nil || len(raw) != ed25519.PublicKeySize {
				return fmt.Errorf("sign: key %q of %s is not a base64 Ed25519 public key", k.ID, p.ID)
			}
			m[k.ID] = Entry{KeyID: k.ID, Participant: p.ID, Role: p.Role, Key: ed25519.PublicKey(raw),
				NotBefore: k.NotBefore, NotAfter: k.NotAfter, Revoked: k.Revoked, Allow: p.Allow}
		}
	}
	r.m.Store(&m)
	return nil
}

func (r *Ring) Lookup(keyID string) (Entry, bool) {
	m := r.m.Load()
	if m == nil {
		return Entry{}, false
	}
	e, ok := (*m)[keyID]
	return e, ok
}

// Participants returns the number of keys, for logs.
func (r *Ring) Keys() int {
	if m := r.m.Load(); m != nil {
		return len(*m)
	}
	return 0
}

// ParseFile reads a ring file's bytes; unknown fields are errors.
func ParseFile(b []byte) (File, error) {
	var f File
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return File{}, fmt.Errorf("sign: key ring: %w", err)
	}
	return f, nil
}

// LoadRing reads a ring from a file.
func LoadRing(path string) (*Ring, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := ParseFile(b)
	if err != nil {
		return nil, err
	}
	return NewRing(f)
}

// Reload re-reads path into the ring. An unreadable or invalid file leaves the
// ring as it was and returns the error.
func (r *Ring) Reload(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	f, err := ParseFile(b)
	if err != nil {
		return err
	}
	return r.Replace(f)
}

// EncodePrivateKey and DecodePrivateKey store a private key as base64 of its
// 32-byte seed, which is what a key file holds.
func EncodePrivateKey(k ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(k.Seed())
}

func DecodePrivateKey(s string) (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(raw) != ed25519.SeedSize {
		return nil, errors.New("sign: a private key file holds the base64 of a 32-byte seed")
	}
	return ed25519.NewKeyFromSeed(raw), nil
}

// LoadSigner reads a key file written by signkeys.
func LoadSigner(keyID, path string) (*Signer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k, err := DecodePrivateKey(string(b))
	if err != nil {
		return nil, err
	}
	return NewSigner(keyID, k)
}
