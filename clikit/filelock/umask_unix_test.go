//go:build unix

package filelock_test

import (
	"os"
	"syscall"
	"testing"
)

// TestCreateIgnoresUmask changes the process umask, so it must not run in
// parallel with a test that creates files.
func TestCreateIgnoresUmask(t *testing.T) {
	// The directory is made first: under umask 0277 it would not be writable.
	path := lockPath(t)
	old := syscall.Umask(0o277)
	t.Cleanup(func() { syscall.Umask(old) })

	mustAcquire(t, path)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("lock file mode = %v, want 0600 despite umask 0277", fi.Mode().Perm())
	}
}
