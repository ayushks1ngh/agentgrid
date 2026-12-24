package audit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ayushks1ngh/npci/core/objectstore"
)

var ctx = context.Background()

func rec(i int) Record {
	return Record{Direction: In, Peer: "psp-alpha", Procedure: "/openupi.v1.SwitchService/Pay", TxnID: "t", MsgID: "m", Kind: "request", Digest: Digest([]byte{byte(i)})}
}

func fill(t *testing.T, l *Ledger, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := l.Append(ctx, rec(i)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChainLinksRecordsAndVerifies(t *testing.T) {
	m := NewMemory()
	l := New(m, nil)
	fill(t, l, 5)
	recs, _ := m.Range(ctx, 0, 0)
	if len(recs) != 5 || recs[0].PrevHash != Genesis || recs[0].Seq != 1 || recs[4].Seq != 5 {
		t.Fatalf("%+v", recs)
	}
	for i := 1; i < 5; i++ {
		if recs[i].PrevHash != recs[i-1].Hash {
			t.Fatalf("record %d is not linked", i)
		}
	}
	if err := l.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTamperingIsDetected(t *testing.T) {
	cases := map[string]struct {
		change func([]Record) []Record
		bad    uint64
	}{
		"a field is edited":   {func(r []Record) []Record { r[2].Digest = Digest([]byte("forged")); return r }, 3},
		"a record is deleted": {func(r []Record) []Record { return append(r[:2], r[3:]...) }, 4},
		"two records swap":    {func(r []Record) []Record { r[1], r[2] = r[2], r[1]; return r }, 3},
		"a hash is recomputed after editing": {func(r []Record) []Record {
			r[2].Peer = "someone-else"
			r[2].Hash = r[2].hash() // the edited record looks valid on its own
			return r
		}, 4},
		"the first record is dropped": {func(r []Record) []Record { return r[1:] }, 2},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			m := NewMemory()
			l := New(m, nil)
			fill(t, l, 5)
			m.Tamper(c.change)
			if err := l.VerifyAll(ctx); err == nil {
				t.Fatal("tampering went unnoticed")
			}
			if recs, _ := m.Range(ctx, 0, 0); len(recs) > 0 && recs[0].Seq == 1 {
				if bad, _ := Verify(recs, Genesis); bad != c.bad {
					t.Fatalf("first bad record is %d, want %d", bad, c.bad)
				}
			}
		})
	}
}

func TestFieldBoundariesAreNotAmbiguous(t *testing.T) {
	a, b := Record{TxnID: "ab", MsgID: "c"}, Record{TxnID: "a", MsgID: "bc"}
	if a.hash() == b.hash() {
		t.Fatal(`("ab","c") and ("a","bc") hash the same`)
	}
}

func TestAppendRefusesAnOutOfOrderRecord(t *testing.T) {
	m := NewMemory()
	l := New(m, nil)
	fill(t, l, 2)
	if err := m.Append(ctx, Record{Seq: 5}); err != ErrOutOfOrder {
		t.Fatalf("got %v", err)
	}
}

func TestConcurrentAppendsKeepOneValidChain(t *testing.T) {
	m := NewMemory()
	l := New(m, nil)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if _, err := l.Append(ctx, rec(i)); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if err := l.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
	if last, _, _ := m.Last(ctx); last.Seq != 400 {
		t.Fatalf("seq %d", last.Seq)
	}
}

func TestCheckpointsCatchTruncationAndRewrites(t *testing.T) {
	files := objectstore.Dir{Root: t.TempDir()}
	m := NewMemory()
	l := New(m, nil)
	fill(t, l, 6)
	cp, err := l.WriteCheckpoint(ctx, files)
	if err != nil || cp.Seq != 6 {
		t.Fatalf("%+v %v", cp, err)
	}
	fill(t, l, 4)
	if err := l.VerifyCheckpoints(ctx, []Checkpoint{cp}); err != nil {
		t.Fatalf("a healthy chain: %v", err)
	}
	cp2, _ := l.WriteCheckpoint(ctx, files)
	keys := []string{"audit/checkpoint-000000000006.json", "audit/checkpoint-000000000010.json"}
	loaded, err := LoadCheckpoints(ctx, files, keys)
	if err != nil || len(loaded) != 2 || loaded[1] != cp2 {
		t.Fatalf("%+v %v", loaded, err)
	}

	// Truncate: the chain is internally consistent but ends too early.
	truncated := NewMemory()
	for _, r := range func() []Record { rs, _ := m.Range(ctx, 0, 0); return rs[:8] }() {
		truncated.Append(ctx, r)
	}
	if err := New(truncated, nil).VerifyAll(ctx); err != nil {
		t.Fatalf("a truncated chain is valid on its own: %v", err)
	}
	err = New(truncated, nil).VerifyCheckpoints(ctx, loaded)
	if err == nil || !strings.Contains(err.Error(), "removed from the end") {
		t.Fatalf("truncation went unnoticed: %v", err)
	}

	// Rebuild from scratch with different content: valid chain, wrong hashes.
	forged := New(NewMemory(), nil)
	fill(t, forged, 10)
	if err := forged.VerifyCheckpoints(ctx, loaded); err == nil || !strings.Contains(err.Error(), "rewritten") {
		t.Fatalf("a rebuilt chain went unnoticed: %v", err)
	}
}

func TestCheckpointsCannotBeReplaced(t *testing.T) {
	files := objectstore.Dir{Root: t.TempDir()}
	l := New(NewMemory(), nil)
	fill(t, l, 3)
	l.WriteCheckpoint(ctx, files)
	if _, err := l.WriteCheckpoint(ctx, files); err != nil {
		t.Fatalf("the same checkpoint twice is fine: %v", err)
	}
	if err := files.Put(ctx, "audit/checkpoint-000000000003.json", []byte(`{"seq":3,"hash":"forged"}`)); err == nil {
		t.Fatal("a checkpoint was overwritten")
	}
}

func TestFileStorePersistsAndRefusesACorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	f, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	l := New(f, nil)
	fill(t, l, 4)
	f.Close()

	f2, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	l2 := New(f2, nil)
	if err := l2.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
	r, _ := l2.Append(ctx, rec(9))
	if r.Seq != 5 {
		t.Fatalf("a reopened ledger must continue the chain, got seq %d", r.Seq)
	}
	f2.Close()

	// Edit one byte of the file.
	data, _ := os.ReadFile(path)
	data = []byte(strings.Replace(string(data), `"Peer":"psp-alpha"`, `"Peer":"psp-evil!"`, 1))
	os.WriteFile(path, data, 0o640)
	if _, err := OpenFile(path); err == nil {
		t.Fatal("a corrupted ledger file was accepted")
	}
}

func TestClockIsRecordedInUTC(t *testing.T) {
	fixed := time.Date(2026, 10, 17, 12, 0, 0, 0, time.FixedZone("IST", 19800))
	l := New(NewMemory(), func() time.Time { return fixed })
	r, _ := l.Append(ctx, rec(1))
	if r.At.Location() != time.UTC || !r.At.Equal(fixed) {
		t.Fatalf("%v", r.At)
	}
}

// A crash in the middle of a write leaves a cut-short last line. That record
// was never acknowledged, so the file opens, drops it, and the chain continues.
// Without this the switch could not restart after a power cut.
func TestAFileCutShortByACrashOpensAndContinuesTheChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	f, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, New(f, nil), 4)
	f.Close()
	whole, _ := os.ReadFile(path)

	// The fifth record is half written: its first bytes, no newline.
	torn := append(append([]byte(nil), whole...), []byte(`{"Seq":5,"PrevHash":"abc","Dir`)...)
	os.WriteFile(path, torn, 0o640)

	f2, err := OpenFile(path)
	if err != nil {
		t.Fatalf("a torn last line must not stop the ledger from starting: %v", err)
	}
	if f2.TornBytes != int64(len(torn)-len(whole)) {
		t.Fatalf("TornBytes %d, want %d", f2.TornBytes, len(torn)-len(whole))
	}
	l := New(f2, nil)
	if err := l.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := l.Append(ctx, rec(9)); err != nil || r.Seq != 5 {
		t.Fatalf("the chain must continue at seq 5: %+v %v", r, err)
	}
	f2.Close()
	if after, _ := os.ReadFile(path); !strings.HasPrefix(string(after), string(whole)) || strings.Contains(string(after), `"Dir`+"\n") {
		t.Fatal("the file was not cut back to the last whole record before the new one was appended")
	}
	f3, err := OpenFile(path)
	if err != nil {
		t.Fatalf("the repaired file must reopen cleanly: %v", err)
	}
	if f3.TornBytes != 0 {
		t.Fatalf("nothing should be torn the second time: %d", f3.TornBytes)
	}
	if err := New(f3, nil).VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
}

// A whole last record that only lost its newline is kept, and the next record
// starts on its own line instead of being glued to it.
func TestAWholeLastRecordWithoutANewlineIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	f, _ := OpenFile(path)
	fill(t, New(f, nil), 3)
	f.Close()
	data, _ := os.ReadFile(path)
	os.WriteFile(path, []byte(strings.TrimSuffix(string(data), "\n")), 0o640)

	f2, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if f2.TornBytes != 0 {
		t.Fatalf("a whole record was dropped: %d bytes", f2.TornBytes)
	}
	l := New(f2, nil)
	if r, err := l.Append(ctx, rec(9)); err != nil || r.Seq != 4 {
		t.Fatalf("%+v %v", r, err)
	}
	f2.Close()
	f3, err := OpenFile(path)
	if err != nil {
		t.Fatalf("the record appended after a missing newline was glued onto the last line: %v", err)
	}
	if err := New(f3, nil).VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
}

// Only a cut-short last line is forgiven. A bad line anywhere else, or a last
// line that is whole and wrong, is corruption and the file stays closed.
func TestOnlyACutShortLastLineIsForgiven(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string) (string, string) {
		path := filepath.Join(dir, name)
		f, _ := OpenFile(path)
		fill(t, New(f, nil), 4)
		f.Close()
		data, _ := os.ReadFile(path)
		return path, string(data)
	}
	path, data := mk("mid.log")
	lines := strings.SplitAfter(data, "\n")
	lines[1] = "{not json}\n"
	os.WriteFile(path, []byte(strings.Join(lines, "")), 0o640)
	if _, err := OpenFile(path); err == nil {
		t.Error("a bad line in the middle was accepted")
	}

	path, data = mk("tail.log")
	lines = strings.SplitAfter(data, "\n")
	n := len(lines) - 2 // the last whole record
	lines[n] = strings.Replace(lines[n], `"Peer":"psp-alpha"`, `"Peer":"psp-evil!"`, 1)
	os.WriteFile(path, []byte(strings.Join(lines, "")), 0o640)
	if _, err := OpenFile(path); err == nil {
		t.Error("a whole last record with a broken hash was accepted")
	}

	path, data = mk("tailjunk.log")
	os.WriteFile(path, []byte(data+"{not json}\n"), 0o640) // a complete line, so not a torn write
	if _, err := OpenFile(path); err == nil {
		t.Error("a complete last line of junk was forgiven as a torn write")
	}
}
