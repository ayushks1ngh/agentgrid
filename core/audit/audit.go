// Package audit is the audit ledger: an append-only, hash-chained record of
// every message the switch sends or receives. Each record commits to the one
// before it, so changing, removing or reordering any record breaks the chain
// from that point on. Checkpoints written to immutable storage catch the one
// thing a chain alone cannot: someone cutting off the end.
//
// A record holds a digest of the message, never its content. PIN blocks, VPAs
// and names do not enter the ledger.
package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Direction is relative to the switch.
type Direction string

const (
	In  Direction = "IN"
	Out Direction = "OUT"
)

// Record is one message.
type Record struct {
	Seq       uint64
	At        time.Time
	Direction Direction
	// Peer is the participant on the other end, when known.
	Peer string
	// Procedure is the RPC, for example "/openupi.v1.SwitchService/Pay".
	Procedure string
	TxnID     string
	MsgID     string
	// Kind is "request" or "response".
	Kind string
	// Code is the response code, for responses.
	Code string
	// Digest is the SHA-256 of the message's canonical bytes, hex encoded.
	Digest string

	PrevHash string
	Hash     string
}

// Genesis is the PrevHash of the first record.
const Genesis = "0000000000000000000000000000000000000000000000000000000000000000"

// hash commits to every field of the record except Hash itself.
func (r Record) hash() string {
	var b bytes.Buffer
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], r.Seq)
	b.Write(n[:])
	binary.BigEndian.PutUint64(n[:], uint64(r.At.UnixNano()))
	b.Write(n[:])
	for _, f := range []string{string(r.Direction), r.Peer, r.Procedure, r.TxnID, r.MsgID, r.Kind, r.Code, r.Digest, r.PrevHash} {
		// Length-prefix each field so that ("ab","c") and ("a","bc") differ.
		binary.BigEndian.PutUint32(n[:4], uint32(len(f)))
		b.Write(n[:4])
		b.WriteString(f)
	}
	sum := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(sum[:])
}

// Digest returns the hex SHA-256 of b.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Store holds the chain. Append must be atomic and strictly ordered.
type Store interface {
	// Append stores r, which must already carry its Seq, PrevHash and Hash.
	// It fails unless r follows the last record.
	Append(ctx context.Context, r Record) error
	// Last returns the last record, or false if the chain is empty.
	Last(ctx context.Context) (Record, bool, error)
	// Range returns records with from <= Seq < to, in order. to == 0 means no upper bound.
	Range(ctx context.Context, from, to uint64) ([]Record, error)
}

// AsyncStore is a Store that can order a record now and make it durable later.
// The Ledger uses it, when the store offers it, to release its lock before
// waiting, so concurrent appends can share one flush (group commit). The
// record is still not acknowledged until wait returns.
type AsyncStore interface {
	Store
	AppendAsync(ctx context.Context, r Record) (wait func() error, err error)
}

// ChainStore is a Store that places each record in the chain itself. It is for
// stores several processes append to: a Ledger in one process cannot know the
// next sequence number if another process may have taken it, so the store
// decides under whatever lock orders the chain (a database row lock, say) and
// calls seal to fill in the record's place. The record is durable when
// AppendNext returns.
type ChainStore interface {
	Store
	AppendNext(ctx context.Context, r Record, seal func(r Record, seq uint64, prev string) Record) (Record, error)
}

// ErrOutOfOrder is returned by a Store when a record does not follow the last one.
var ErrOutOfOrder = errors.New("audit: record does not follow the last record")

// Ledger appends records to a Store, assigning sequence numbers and hashes.
type Ledger struct {
	mu    sync.Mutex
	store Store
	now   func() time.Time
}

func New(store Store, now func() time.Time) *Ledger {
	if now == nil {
		now = time.Now
	}
	return &Ledger{store: store, now: now}
}

// Append adds a record. The caller fills the message fields; the ledger sets
// Seq, At, PrevHash and Hash. It returns the stored record.
func (l *Ledger) Append(ctx context.Context, r Record) (Record, error) {
	if cs, ok := l.store.(ChainStore); ok {
		// Several processes may append, so the store orders the chain; the ledger
		// only says how a record is sealed.
		return cs.AppendNext(ctx, r, func(r Record, seq uint64, prev string) Record {
			r.Seq, r.PrevHash = seq, prev
			r.At = l.now().UTC().Truncate(time.Microsecond)
			r.Hash = r.hash()
			return r
		})
	}
	l.mu.Lock()
	last, ok, err := l.store.Last(ctx)
	if err != nil {
		l.mu.Unlock()
		return Record{}, err
	}
	r.Seq, r.PrevHash = 1, Genesis
	if ok {
		r.Seq, r.PrevHash = last.Seq+1, last.Hash
	}
	r.At = l.now().UTC().Truncate(time.Microsecond)
	r.Hash = r.hash()
	if as, ok := l.store.(AsyncStore); ok {
		// Order under the lock, wait for durability outside it.
		wait, err := as.AppendAsync(ctx, r)
		l.mu.Unlock()
		if err != nil {
			return Record{}, err
		}
		if err := wait(); err != nil {
			return Record{}, err
		}
		return r, nil
	}
	defer l.mu.Unlock()
	if err := l.store.Append(ctx, r); err != nil {
		return Record{}, err
	}
	return r, nil
}

// Verify checks a run of records: sequence numbers are consecutive, each record
// names the hash of the one before it, and each hash matches its content. prev
// is the hash that must precede the first record (Genesis for a whole chain).
// It returns the Seq of the first bad record, or 0 if the run is sound.
func Verify(records []Record, prev string) (badSeq uint64, err error) {
	var want uint64
	for i, r := range records {
		if i > 0 && r.Seq != want {
			return r.Seq, fmt.Errorf("audit: seq %d follows %d", r.Seq, want-1)
		}
		if r.PrevHash != prev {
			return r.Seq, fmt.Errorf("audit: record %d does not follow the previous record's hash", r.Seq)
		}
		if r.Hash != r.hash() {
			return r.Seq, fmt.Errorf("audit: record %d has been altered", r.Seq)
		}
		prev, want = r.Hash, r.Seq+1
	}
	return 0, nil
}

// VerifyAll checks the whole stored chain from the start.
func (l *Ledger) VerifyAll(ctx context.Context) error {
	recs, err := l.store.Range(ctx, 0, 0)
	if err != nil {
		return err
	}
	if len(recs) > 0 && recs[0].Seq != 1 {
		return fmt.Errorf("audit: the chain starts at seq %d, records before it are missing", recs[0].Seq)
	}
	_, err = Verify(recs, Genesis)
	return err
}

// Memory is an in-memory Store.
type Memory struct {
	mu   sync.Mutex
	recs []Record
}

func NewMemory() *Memory { return &Memory{} }

func (m *Memory) Append(_ context.Context, r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := uint64(len(m.recs)) + 1
	if r.Seq != next || (next > 1 && r.PrevHash != m.recs[len(m.recs)-1].Hash) {
		return ErrOutOfOrder
	}
	m.recs = append(m.recs, r)
	return nil
}

func (m *Memory) Last(_ context.Context) (Record, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.recs) == 0 {
		return Record{}, false, nil
	}
	return m.recs[len(m.recs)-1], true, nil
}

func (m *Memory) Range(_ context.Context, from, to uint64) ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Record
	for _, r := range m.recs {
		if r.Seq >= from && (to == 0 || r.Seq < to) {
			out = append(out, r)
		}
	}
	return out, nil
}

// Tamper replaces the stored records. Tests use it to simulate an attacker
// with write access to the database.
func (m *Memory) Tamper(f func([]Record) []Record) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = f(append([]Record(nil), m.recs...))
}
