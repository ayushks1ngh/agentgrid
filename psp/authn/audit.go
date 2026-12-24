package authn

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Event is one thing that happened to an account's sign-in: who, when, from
// which address, by which factor, and whether it worked. It never holds a
// password, code, token or key.
type Event struct {
	At     time.Time `json:"at"`
	Email  string    `json:"email"`
	Kind   string    `json:"kind"`             // signin, signin_failed, locked, signup, enrolled, signout, google_linked, google_unlinked, passkey_added, passkey_removed
	Factor string    `json:"factor,omitempty"` // password, google, code, recovery, passkey
	Addr   string    `json:"addr,omitempty"`
	Agent  string    `json:"agent,omitempty"` // the browser, shortened
	OK     bool      `json:"ok"`
}

// AuditLog keeps sign-in events. It is a port: the memory log can write
// through to an append-only file; a database adapter can replace both.
type AuditLog interface {
	Record(Event)
	ForAccount(email string, n int) []Event
	Recent(n int) []Event
}

// MemAudit keeps the last events in memory (at most Keep, default 5000) and,
// with a file, appends each as one JSON line (mode 0600) so nothing is lost
// when the oldest fall out of memory.
type MemAudit struct {
	Keep int
	mu   sync.Mutex
	evs  []Event
	f    *os.File
}

// OpenAuditFile appends to path, creating it.
func OpenAuditFile(path string) (*MemAudit, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &MemAudit{f: f}, nil
}

func (m *MemAudit) Record(e Event) {
	e.Email = clip(normEmail(e.Email), 120)
	e.Agent = clip(e.Agent, 120)
	e.Addr = clip(e.Addr, 64)
	m.mu.Lock()
	defer m.mu.Unlock()
	keep := m.Keep
	if keep == 0 {
		keep = 5000
	}
	m.evs = append(m.evs, e)
	if len(m.evs) > keep {
		m.evs = append([]Event(nil), m.evs[len(m.evs)-keep:]...)
	}
	if m.f != nil {
		if b, err := json.Marshal(e); err == nil {
			m.f.Write(append(b, '\n'))
		}
	}
}

func (m *MemAudit) ForAccount(email string, n int) []Event {
	email = normEmail(email)
	return m.pick(n, func(e Event) bool { return e.Email == email })
}

func (m *MemAudit) Recent(n int) []Event { return m.pick(n, func(Event) bool { return true }) }

// pick returns up to n matching events, newest first.
func (m *MemAudit) pick(n int, ok func(Event) bool) []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Event{}
	for i := len(m.evs) - 1; i >= 0 && len(out) < n; i-- {
		if ok(m.evs[i]) {
			out = append(out, m.evs[i])
		}
	}
	return out
}

// clip keeps text printable and short: an event holds what a caller typed (an email
// that may not exist) and a browser's description of itself.
func clip(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return s
}

// Agent shortens a User-Agent to something a person recognises.
func Agent(ua string) string {
	browser, osName := "", ""
	for _, b := range []struct{ key, name string }{{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"}} {
		if strings.Contains(ua, b.key) {
			browser = b.name
			break
		}
	}
	for _, o := range []struct{ key, name string }{{"Android", "Android"}, {"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Windows", "Windows"}, {"Mac OS X", "macOS"}, {"Linux", "Linux"}} {
		if strings.Contains(ua, o.key) {
			osName = o.name
			break
		}
	}
	switch {
	case browser != "" && osName != "":
		return browser + " on " + osName
	case browser != "" || osName != "":
		return browser + osName
	case ua == "":
		return ""
	}
	return "Other"
}
