package txnid

import (
	"bytes"
	"crypto/rand"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 10, 17, 12, 0, 0, 123_000_000, time.UTC)

func TestRoundTrip(t *testing.T) {
	for _, cell := range []Cell{0, 1, 0x0abc, 0xffff} {
		id, err := New(cell, fixedNow, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Parse(id.String())
		if err != nil {
			t.Fatalf("cell %d: parse own output: %v", cell, err)
		}
		if got != id {
			t.Errorf("cell %d: round trip changed the id", cell)
		}
		if got.Cell() != cell {
			t.Errorf("cell: got %d, want %d", got.Cell(), cell)
		}
		if !got.Time().Equal(fixedNow) {
			t.Errorf("time: got %v, want %v", got.Time(), fixedNow)
		}
		if got.Version() != Version {
			t.Errorf("version: got %d", got.Version())
		}
		if len(got.String()) != StringLen {
			t.Errorf("length: got %d", len(got.String()))
		}
	}
}

func TestRandomPartDiffers(t *testing.T) {
	a, _ := New(1, fixedNow, rand.Reader)
	b, _ := New(1, fixedNow, rand.Reader)
	if a == b {
		t.Fatal("two ids with the same cell and time must still differ")
	}
}

func TestDeterministicRandomness(t *testing.T) {
	r := func() *bytes.Reader { return bytes.NewReader([]byte{1, 2, 3, 4, 5, 6, 7, 8}) }
	a, _ := New(7, fixedNow, r())
	b, _ := New(7, fixedNow, r())
	if a != b {
		t.Fatal("same inputs must give the same id")
	}
	if !strings.HasSuffix(a.String(), "0102030405060708") {
		t.Errorf("random part not in the low 64 bits: %s", a)
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := New(1, time.UnixMilli(-1), rand.Reader); err != ErrTime {
		t.Errorf("negative time: got %v", err)
	}
	if _, err := New(1, time.UnixMilli(maxMillis+1), rand.Reader); err != ErrTime {
		t.Errorf("overflow time: got %v", err)
	}
	if _, err := New(1, fixedNow, bytes.NewReader([]byte{1, 2})); err == nil {
		t.Error("short randomness must fail")
	}
}

func TestParseRejects(t *testing.T) {
	good, _ := New(5, fixedNow, rand.Reader)
	s := good.String()
	cases := map[string]string{
		"empty":     "",
		"short":     s[:31],
		"long":      s + "0",
		"uppercase": strings.ToUpper(s),
		"not hex":   strings.Repeat("g", 32),
		"version 0": "0" + s[1:],
		"version 2": "2" + s[1:],
	}
	for name, in := range cases {
		if _, err := Parse(in); err == nil {
			t.Errorf("%s: want an error for %q", name, in)
		}
	}
}

func TestVersionNibbleIsFirstCharacter(t *testing.T) {
	id, _ := New(0xffff, fixedNow, rand.Reader)
	if id.String()[0] != '1' {
		t.Errorf("first character should be the version, got %q", id.String()[0])
	}
}
