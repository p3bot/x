// Package filelock takes an exclusive cross-process lock on a named file.
//
// The lock belongs to the open file, not the process, so two acquires of one
// path in the same process exclude each other just as two processes do. It is
// released by Release, by closing the file, or by the process exiting, so a
// crashed holder never leaves a stale lock and no PID is recorded.
//
// A caller must keep the returned Lock and call Release, even to hold the lock
// until the process exits. The garbage collector closes the file of a Lock that
// is no longer referenced, which releases the lock at an unpredictable time and
// reports no error.
//
// On Linux and macOS the lock is flock(2) and is advisory: it excludes only
// other lockers. On Windows it is LockFileEx over the whole file, and that
// byte range is enforced against reads and writes through other handles.
// Callers therefore treat the lock file as a lock only and never read or
// write it. A lock on a network filesystem may not exclude other hosts.
//
// The lock file is created with mode 0600 when missing and is never deleted:
// removing it would let a waiter that already opened the old file and a new
// arrival lock two different files at once. The package never creates
// directories; the caller (or xdg.Ensure) does.
package filelock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"
)

// Poll bounds for Acquire. flock(2) and LockFileEx cannot observe a context,
// so a waiter polls with a non-blocking attempt and backs off to maxPoll.
const (
	minPoll = time.Millisecond
	maxPoll = 50 * time.Millisecond
)

// Lock is an exclusive lock returned by Acquire or TryAcquire, held until
// Release. The holder must keep the Lock and call Release: an unreferenced Lock
// is released when the garbage collector closes its file.
type Lock struct {
	mu   sync.Mutex
	file *os.File
}

// Acquire blocks until it holds the lock on path or ctx is done.
//
// The caller must keep the returned Lock and call Release. An unreferenced Lock
// is released when the garbage collector closes its file.
//
// A done context returns an error matching both ctx.Err() and
// context.Cause(ctx) through errors.Is, and holds nothing.
// A context already done on entry returns that error without touching path.
// A missing parent directory fails with an error matching fs.ErrNotExist.
func Acquire(ctx context.Context, path string) (*Lock, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, doneError(ctx))
	}
	f, err := open(path)
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	for wait := minPoll; ; wait = min(2*wait, maxPoll) {
		// Checked before every attempt: ctx can end during open, and select
		// may take the timer when ctx.Done is ready too.
		if ctx.Err() != nil {
			return nil, closeAfter(f, fmt.Errorf("lock %s: %w", path, doneError(ctx)))
		}
		held, err := tryLock(f)
		if err != nil {
			return nil, closeAfter(f, fmt.Errorf("lock %s: %w", path, err))
		}
		if held {
			return &Lock{file: f}, nil
		}
		select {
		case <-ctx.Done():
			return nil, closeAfter(f, fmt.Errorf("lock %s: %w", path, doneError(ctx)))
		case <-time.After(wait):
		}
	}
}

// TryAcquire takes the lock on path if no one holds it, without waiting.
//
// It returns the lock and true when taken, and nil and false when another
// open file holds it. The error is non-nil only for a real failure, such as a
// missing parent directory (matching fs.ErrNotExist).
//
// The caller must keep a returned Lock and call Release. An unreferenced Lock
// is released when the garbage collector closes its file.
func TryAcquire(path string) (*Lock, bool, error) {
	f, err := open(path)
	if err != nil {
		return nil, false, fmt.Errorf("lock %s: %w", path, err)
	}
	held, err := tryLock(f)
	if err != nil {
		return nil, false, closeAfter(f, fmt.Errorf("lock %s: %w", path, err))
	}
	if !held {
		return nil, false, closeAfter(f, nil)
	}
	return &Lock{file: f}, true, nil
}

// Release unlocks and closes the lock file, leaving the file in place.
//
// It is idempotent and safe for concurrent use: every call after the first
// does nothing and returns nil. The lock is gone after the first call even
// when that call returns an error, because closing the file releases it.
func (l *Lock) Release() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	var err error
	if unlockErr := unlock(f); unlockErr != nil {
		err = fmt.Errorf("unlock %s: %w", f.Name(), unlockErr)
	}
	return closeAfter(f, err)
}

// open opens path for locking, creating it with mode 0600 when missing.
//
// A created file is chmodded explicitly so the umask cannot narrow it to a
// mode another process of the same user could not open. An existing file
// keeps its mode.
func open(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return os.OpenFile(path, os.O_RDWR, 0)
	}
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		return nil, closeAfter(f, fmt.Errorf("set mode: %w", err))
	}
	return f, nil
}

// tryLock makes one non-blocking attempt at an exclusive lock on f.
func tryLock(f *os.File) (bool, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return false, err
	}
	var held bool
	var lockErr error
	if err := rc.Control(func(fd uintptr) { held, lockErr = tryLockFD(fd) }); err != nil {
		return false, err
	}
	return held, lockErr
}

// unlock releases f's lock before it is closed. Windows frees the locks of a
// closed handle only after a delay, so the unlock is explicit on every OS.
func unlock(f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var unlockErr error
	if err := rc.Control(func(fd uintptr) { unlockErr = unlockFD(fd) }); err != nil {
		return err
	}
	return unlockErr
}

// closeAfter closes f, which also drops any lock on it, and returns err with
// any close failure joined.
func closeAfter(f *os.File, err error) error {
	if closeErr := f.Close(); closeErr != nil {
		return errors.Join(err, fmt.Errorf("close %s: %w", f.Name(), closeErr))
	}
	return err
}

// doneError returns an error matching both ctx.Err() and context.Cause(ctx),
// so a cause the caller set, such as a signal or a timeout, stays matchable.
func doneError(ctx context.Context) error {
	err, cause := ctx.Err(), context.Cause(ctx)
	if errors.Is(cause, err) {
		return cause
	}
	return fmt.Errorf("%w: %w", err, cause)
}
