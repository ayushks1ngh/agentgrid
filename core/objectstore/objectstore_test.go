package objectstore

import (
	"context"
	"errors"
	"testing"
)

func TestDir(t *testing.T) {
	d := Dir{Root: t.TempDir()}
	ctx := context.Background()
	if err := d.Put(ctx, "a/b/file.csv", []byte("one")); err != nil {
		t.Fatal(err)
	}
	got, err := d.Get(ctx, "a/b/file.csv")
	if err != nil || string(got) != "one" {
		t.Fatalf("%q %v", got, err)
	}
	if err := d.Put(ctx, "a/b/file.csv", []byte("one")); err != nil {
		t.Fatalf("same content twice: %v", err)
	}
	if err := d.Put(ctx, "a/b/file.csv", []byte("two")); !errors.Is(err, ErrExists) {
		t.Fatalf("changing a file: %v", err)
	}
	if _, err := d.Get(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	for _, bad := range []string{"../x", "a/../../x", ""} {
		if err := d.Put(ctx, bad, nil); err == nil {
			t.Errorf("key %q must be rejected", bad)
		}
	}
}
