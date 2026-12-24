// Package objectstore is the port for files: settlement files, audit segments.
// S3 and Azure Blob implement it in production (via gocloud.dev); Dir stores
// files on a local disk for development and tests.
package objectstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var ErrNotFound = errors.New("objectstore: not found")

// Store holds immutable blobs by key.
type Store interface {
	// Put writes a blob. Writing the same key twice with different content is an error:
	// files that other parties have been told about must not change.
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
}

// ErrExists is returned when a key already holds different content.
var ErrExists = errors.New("objectstore: key already exists with different content")

// Dir is a Store backed by a directory.
type Dir struct{ Root string }

func (d Dir) path(key string) (string, error) {
	clean := filepath.Clean("/" + key)
	if strings.Contains(key, "..") || clean == "/" {
		return "", errors.New("objectstore: invalid key")
	}
	return filepath.Join(d.Root, clean), nil
}

func (d Dir) Put(_ context.Context, key string, data []byte) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(p); err == nil {
		if string(old) == string(data) {
			return nil
		}
		return ErrExists
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (d Dir) Get(_ context.Context, key string) ([]byte, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}
