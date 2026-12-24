// Package audit records every agent tool call, allowed or denied (ADR-021).
// It stores a digest of the arguments, never the arguments or the result.
package audit

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"
)

// Record is one call.
type Record struct {
	At         time.Time `json:"at"`
	Agent      string    `json:"agent"`
	Tool       string    `json:"tool"`
	ArgsSHA256 string    `json:"argsSha256"`
	Outcome    string    `json:"outcome"` // ok, denied, error
	Reason     string    `json:"reason,omitempty"`
}

// Sink receives records. If it fails, the call returns an error and no result:
// nothing unaudited leaves the server. (Read-only tools may already have run;
// a tool that changes things will need its record written first.)
type Sink interface{ Write(Record) error }

// Digest is the hex SHA-256 of the raw arguments.
func Digest(args []byte) string { return fmt.Sprintf("%x", sha256.Sum256(args)) }

// Lines writes one JSON object per line.
type Lines struct {
	mu sync.Mutex
	w  io.Writer
}

func NewLines(w io.Writer) *Lines { return &Lines{w: w} }

func (l *Lines) Write(r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err = l.w.Write(append(b, '\n'))
	return err
}

// Memory keeps records for tests.
type Memory struct {
	mu   sync.Mutex
	Recs []Record
}

func (m *Memory) Write(r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Recs = append(m.Recs, r)
	return nil
}
