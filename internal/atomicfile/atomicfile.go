// Package atomicfile replaces files so a crash never leaves one half-written
// or empty.
//
// It's hand-rolled because github.com/google/renameio exports nothing on
// Windows, which the app ships for, and its maybe package falls back to a
// plain write there. os.Rename replaces the file on every platform.
package atomicfile

import (
	"os"
	"path/filepath"
)

// Write writes data to a temporary file next to p with 0644 permissions, then
// renames it over p.
func Write(p string, data []byte) error {
	return WriteMode(p, data, 0o644)
}

// WriteMode writes data to a temporary file next to p with perm applied before
// writing (for secret files such as 0600 tokens), then renames it over p.
func WriteMode(p string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // fails after a successful rename, as it should
	if err := f.Chmod(perm); err != nil {
		_ = f.Close() // the chmod error is the one to report
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close() // the write error is the one to report
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}
