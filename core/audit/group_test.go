package audit

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func grec(i int) Record {
	return Record{Direction: In, Peer: "psp", Procedure: "/x/Pay", TxnID: "t" + strconv.Itoa(i), MsgID: "m", Kind: "request", Digest: "d"}
}

func TestConcurrentAppendsShareFlushesButEachIsDurableBeforeItIsAcknowledged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	f, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A slow disk, so appends overlap. The flush records what it covered.
	var covered atomic.Uint64
	real := f.sync
	f.sync = func() error {
		f.mu.Lock()
		upTo := f.written
		f.mu.Unlock()
		time.Sleep(3 * time.Millisecond)
		if err := real(); err != nil {
			return err
		}
		covered.Store(upTo)
		return nil
	}
	l := New(f, nil)

	const n = 200
	var wg sync.WaitGroup
	var early atomic.Int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := l.Append(context.Background(), grec(i))
			if err != nil {
				t.Error(err)
				return
			}
			// Acknowledged: the record must already be on disk.
			if covered.Load() < r.Seq {
				early.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if early.Load() != 0 {
		t.Fatalf("%d appends were acknowledged before their record was flushed", early.Load())
	}
	if f.syncs >= n/2 {
		t.Fatalf("%d flushes for %d appends: no grouping", f.syncs, n)
	}
	t.Logf("%d appends, %d flushes", n, f.syncs)
	f.Close()

	// The file reads back as one sound chain of all n records.
	g, err := OpenFile(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer g.Close()
	got, _ := g.Range(context.Background(), 1, 0)
	if len(got) != n {
		t.Fatalf("%d records on disk, want %d", len(got), n)
	}
	if bad, err := Verify(got, Genesis); err != nil {
		t.Fatalf("chain broken at %d: %v", bad, err)
	}
}

func TestAFailedFlushFailsEveryWaiterAndEveryLaterAppend(t *testing.T) {
	f, err := OpenFile(filepath.Join(t.TempDir(), "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	boom := errors.New("disk gone")
	var fail atomic.Bool
	real := f.sync
	f.sync = func() error {
		time.Sleep(5 * time.Millisecond) // let several appends queue behind this flush
		if fail.Load() {
			return boom
		}
		return real()
	}
	l := New(f, nil)
	if _, err := l.Append(context.Background(), grec(0)); err != nil {
		t.Fatal(err)
	}

	fail.Store(true)
	var wg sync.WaitGroup
	var acked atomic.Int32
	for i := 1; i <= 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := l.Append(context.Background(), grec(i)); err == nil {
				acked.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if acked.Load() != 0 {
		t.Fatalf("%d appends were acknowledged although the flush failed", acked.Load())
	}
	// Even once the disk "recovers", the file refuses: it cannot know what reached it.
	fail.Store(false)
	if _, err := l.Append(context.Background(), grec(99)); !errors.Is(err, ErrBroken) {
		t.Fatalf("append after a failed flush: %v", err)
	}
}

func TestAFailedWriteBreaksTheFileToo(t *testing.T) {
	f, err := OpenFile(filepath.Join(t.TempDir(), "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	l := New(f, nil)
	if _, err := l.Append(context.Background(), grec(0)); err != nil {
		t.Fatal(err)
	}
	f.f.Close() // writes now fail
	if _, err := l.Append(context.Background(), grec(1)); err == nil {
		t.Fatal("a write to a closed file succeeded")
	}
	if _, err := l.Append(context.Background(), grec(2)); !errors.Is(err, ErrBroken) {
		t.Fatalf("append after a failed write: %v", err)
	}
}

func TestSequentialAppendsStillFlushEachTime(t *testing.T) {
	f, err := OpenFile(filepath.Join(t.TempDir(), "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	l := New(f, nil)
	for i := 0; i < 5; i++ {
		if _, err := l.Append(context.Background(), grec(i)); err != nil {
			t.Fatal(err)
		}
	}
	if f.syncs != 5 {
		t.Fatalf("%d flushes for 5 sequential appends: a lone append must not skip its flush", f.syncs)
	}
}
