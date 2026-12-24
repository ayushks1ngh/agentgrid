// Package txnid defines the transaction id format (ADR-011).
//
// An ID is 128 bits: 4 bits version, 16 bits cell, 44 bits unix milliseconds,
// 64 bits random. The cell is the shard key, so routing a message to its cell
// needs no lookup. The canonical string form is 32 lowercase hex characters.
package txnid

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	// Version is the only format version defined so far.
	Version = 1
	// StringLen is the length of the canonical string form.
	StringLen = 32

	maxMillis = 1<<44 - 1
)

var (
	ErrLength  = errors.New("txnid: want 32 lowercase hex characters")
	ErrVersion = errors.New("txnid: unsupported version")
	ErrTime    = errors.New("txnid: time outside the 44-bit millisecond range")
)

// Cell identifies the shard that owns a transaction.
type Cell uint16

// ID is a transaction id. The zero value is not valid.
type ID [16]byte

// New builds an ID for the given cell and time using rnd for the random part.
// Pass crypto/rand.Reader in production.
func New(cell Cell, now time.Time, rnd io.Reader) (ID, error) {
	ms := now.UnixMilli()
	if ms < 0 || ms > maxMillis {
		return ID{}, ErrTime
	}
	var lo [8]byte
	if _, err := io.ReadFull(rnd, lo[:]); err != nil {
		return ID{}, fmt.Errorf("txnid: reading randomness: %w", err)
	}
	hi := uint64(Version)<<60 | uint64(cell)<<44 | uint64(ms)
	var id ID
	binary.BigEndian.PutUint64(id[:8], hi)
	copy(id[8:], lo[:])
	return id, nil
}

// Parse reads the canonical string form. Uppercase hex is rejected so that
// every id has exactly one spelling, which matters for idempotency keys.
func Parse(s string) (ID, error) {
	if len(s) != StringLen {
		return ID{}, ErrLength
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ID{}, ErrLength
		}
	}
	var id ID
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return ID{}, ErrLength
	}
	if id.Version() != Version {
		return ID{}, ErrVersion
	}
	return id, nil
}

func (id ID) hi() uint64 { return binary.BigEndian.Uint64(id[:8]) }

// Version returns the format version.
func (id ID) Version() int { return int(id.hi() >> 60) }

// Cell returns the shard key.
func (id ID) Cell() Cell { return Cell(id.hi() >> 44) }

// Time returns the creation time, to millisecond precision.
func (id ID) Time() time.Time { return time.UnixMilli(int64(id.hi() & maxMillis)).UTC() }

// String returns the canonical form.
func (id ID) String() string { return hex.EncodeToString(id[:]) }
