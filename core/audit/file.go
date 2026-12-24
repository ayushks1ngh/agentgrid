package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

// File is a Store that appends one JSON record per line to a file. A record is
// flushed to disk before its Append returns, but concurrent appends share a
// flush (group commit): records are ordered and written one at a time, then one
// fsync covers everything written so far. The file is only ever opened for
// appending. On open it reads the chain back and refuses to start if it is
// broken.
//
// If a write or a flush ever fails the file cannot say what is on disk, so it
// refuses every later append (fail closed) until the process is restarted and
// has re-read the chain.
type File struct {
	mu      sync.Mutex // orders appends and guards recs, written and failed
	f       *os.File
	recs    []Record
	written uint64 // Seq of the last record written to the file
	failed  error

	// TornBytes is how much of a cut-short last line OpenFile dropped; 0 if none.
	TornBytes int64

	syncMu sync.Mutex // one flusher at a time
	synced uint64     // Seq up to which the file is known to be on disk
	sync   func() error
	syncs  int // flushes performed, for tests and tuning
}

// OpenFile opens or creates the ledger file at path.
//
// A crash in the middle of a write leaves a last line that is cut short, with
// no newline. That record was never acknowledged (Append returns only after the
// flush), so it is dropped and the file is cut back to the last whole record;
// TornBytes says how much was dropped. Anything else that does not parse, or a
// chain that does not verify, is corruption and the file refuses to open.
func OpenFile(path string) (*File, error) {
	fl := &File{}
	var keep int64 // length of the whole records at the start of the file
	var needNewline bool
	if data, err := os.ReadFile(path); err == nil {
		rest := data
		for len(rest) > 0 {
			nl := bytes.IndexByte(rest, '\n')
			if nl < 0 {
				break // an unterminated tail, handled below
			}
			var r Record
			if err := json.Unmarshal(rest[:nl], &r); err != nil {
				return nil, fmt.Errorf("audit: %s line %d: %w", path, len(fl.recs)+1, err)
			}
			fl.recs = append(fl.recs, r)
			keep += int64(nl) + 1
			rest = rest[nl+1:]
		}
		if len(rest) > 0 {
			var r Record
			if err := json.Unmarshal(rest, &r); err != nil {
				fl.TornBytes = int64(len(rest)) // cut short by a crash: never acknowledged
			} else {
				fl.recs = append(fl.recs, r) // whole, only the newline is missing
				keep += int64(len(rest))
				needNewline = true
			}
		}
		if bad, err := Verify(fl.recs, Genesis); err != nil {
			return nil, fmt.Errorf("audit: %s is corrupt at seq %d: %w", path, bad, err)
		}
		if fl.TornBytes > 0 {
			if err := os.Truncate(path, keep); err != nil {
				return nil, fmt.Errorf("audit: cutting the torn tail off %s: %w", path, err)
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return nil, err
	}
	if needNewline {
		if _, err := f.Write([]byte{'\n'}); err != nil {
			f.Close()
			return nil, err
		}
	}
	if fl.TornBytes > 0 || needNewline {
		if err := f.Sync(); err != nil {
			f.Close()
			return nil, err
		}
	}
	fl.f = f
	fl.sync = f.Sync
	fl.written = uint64(len(fl.recs))
	fl.synced = fl.written
	return fl, nil
}

// ErrBroken is returned for every append after a failed write or flush.
var ErrBroken = fmt.Errorf("audit: the ledger file failed a write or flush and is refusing appends")

// Append stores r and returns once it is on disk.
func (f *File) Append(ctx context.Context, r Record) error {
	wait, err := f.AppendAsync(ctx, r)
	if err != nil {
		return err
	}
	return wait()
}

// AppendAsync orders and writes r, and returns a function that blocks until r
// is on disk. A caller that releases its own lock between the two lets other
// appends join the same flush.
func (f *File) AppendAsync(_ context.Context, r Record) (wait func() error, err error) {
	f.mu.Lock()
	if f.failed != nil {
		f.mu.Unlock()
		return nil, fmt.Errorf("%w: %v", ErrBroken, f.failed)
	}
	next := uint64(len(f.recs)) + 1
	if r.Seq != next || (next > 1 && r.PrevHash != f.recs[len(f.recs)-1].Hash) {
		f.mu.Unlock()
		return nil, ErrOutOfOrder
	}
	line, err := json.Marshal(r)
	if err != nil {
		f.mu.Unlock()
		return nil, err
	}
	if _, err := f.f.Write(append(line, '\n')); err != nil {
		f.failed = err
		f.mu.Unlock()
		return nil, err
	}
	f.recs = append(f.recs, r)
	f.written = r.Seq
	f.mu.Unlock()

	return func() error { return f.flush(r.Seq) }, nil
}

// flush returns once the record with this Seq is on disk. The first caller in
// flushes for everyone who has written by then; those queued behind it find
// their record already covered and return at once.
func (f *File) flush(seq uint64) error {
	f.syncMu.Lock()
	defer f.syncMu.Unlock()
	if f.synced >= seq {
		return nil
	}
	f.mu.Lock()
	if f.failed != nil {
		err := f.failed
		f.mu.Unlock()
		return fmt.Errorf("%w: %v", ErrBroken, err)
	}
	upTo := f.written
	f.mu.Unlock()
	if err := f.sync(); err != nil {
		f.mu.Lock()
		f.failed = err
		f.mu.Unlock()
		return err
	}
	f.syncs++
	f.synced = upTo
	return nil
}

func (f *File) Last(_ context.Context) (Record, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.recs) == 0 {
		return Record{}, false, nil
	}
	return f.recs[len(f.recs)-1], true, nil
}

func (f *File) Range(_ context.Context, from, to uint64) ([]Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Record
	for _, r := range f.recs {
		if r.Seq >= from && (to == 0 || r.Seq < to) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *File) Close() error { return f.f.Close() }
