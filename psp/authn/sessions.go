package authn

import (
	"sync"
	"time"
)

// SessionRecord is a signed-in session as kept by a SessionStore, under the
// SHA-256 of its token (the token itself is never stored).
type SessionRecord struct {
	Email   string    `json:"email"`
	ShopID  string    `json:"shopId"`
	CSRF    string    `json:"csrf"`
	Created time.Time `json:"created"`
	Last    time.Time `json:"last"`
	Long    bool      `json:"long,omitempty"` // "keep me signed in": the longer limits (ADR-085)
}

// SessionStore keeps sessions. It is a port: the memory store serves one PSP
// process; a shared store (Postgres) lets several replicas accept one cookie.
type SessionStore interface {
	PutSession(digest string, r SessionRecord) error
	GetSession(digest string) (SessionRecord, bool, error)
	TouchSession(digest string, last time.Time) error
	DeleteSession(digest string) error
	DeleteSessionsFor(email string) error // every session of an account, after its password changes
}

// MemSessions is the in-process SessionStore.
type MemSessions struct {
	mu sync.Mutex
	m  map[string]SessionRecord
}

func NewMemSessions() *MemSessions { return &MemSessions{m: map[string]SessionRecord{}} }

func (m *MemSessions) PutSession(d string, r SessionRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.m) > 10000 { // forget sessions nobody has used for a day (a kept one: a month)
		for k, v := range m.m {
			if idle := time.Since(v.Last); (idle > 24*time.Hour && !v.Long) || idle > 30*24*time.Hour {
				delete(m.m, k)
			}
		}
	}
	m.m[d] = r
	return nil
}

func (m *MemSessions) GetSession(d string) (SessionRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.m[d]
	return r, ok, nil
}

func (m *MemSessions) TouchSession(d string, last time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.m[d]; ok {
		r.Last = last
		m.m[d] = r
	}
	return nil
}

func (m *MemSessions) DeleteSession(d string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.m, d)
	return nil
}

func (m *MemSessions) DeleteSessionsFor(email string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, v := range m.m {
		if v.Email == normEmail(email) {
			delete(m.m, k)
		}
	}
	return nil
}
