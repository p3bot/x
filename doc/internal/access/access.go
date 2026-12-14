// Package access tells whether this user can write a path, without writing
// anything or leaving anything behind.
package access

import (
	"errors"
	"os"
	"path/filepath"
)

// File returns why this user cannot read and write the existing file at p, or
// nil.
func File(p string) error { return file(p) }

// Dir returns why p is not a directory that this user can create files in, or
// nil. Only on Linux and macOS is the permission known.
func Dir(p string) error {
	info, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("it is not a directory")
	}
	return dir(p)
}

// Existing returns p, or its nearest parent that can be found when p cannot.
func Existing(p string) string {
	for {
		parent := filepath.Dir(p)
		if _, err := os.Stat(p); err == nil || parent == p {
			return p
		}
		p = parent
	}
}
