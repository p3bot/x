//go:build linux || darwin

package access

import (
	"errors"
	"os"
	"syscall"
)

const (
	mayExecute = 1
	mayWrite   = 2
	mayRead    = 4
)

// file never opens p: SQLite's locks belong to the process, and closing any
// handle on an index file would drop a lock this process holds.
func file(p string) error {
	info, err := os.Stat(p)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("it is a directory")
	}
	return syscall.Access(p, mayRead|mayWrite)
}

func dir(p string) error { return syscall.Access(p, mayWrite|mayExecute) }
