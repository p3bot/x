package filelock_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/filelock"
)

func lockPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "state.lock")
}

func mustAcquire(t *testing.T, path string) *filelock.Lock {
	t.Helper()
	l, err := filelock.Acquire(t.Context(), path)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	t.Cleanup(func() {
		if err := l.Release(); err != nil {
			t.Errorf("Release: %v", err)
		}
	})
	return l
}

// assertFree fails unless a fresh TryAcquire takes the lock, so a lock leaked
// by an earlier call shows up.
func assertFree(t *testing.T, path string) {
	t.Helper()
	l, ok, err := filelock.TryAcquire(path)
	if err != nil || !ok {
		t.Fatalf("TryAcquire = %v, %v, want the lock free", ok, err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func assertHeld(t *testing.T, path string) {
	t.Helper()
	l, ok, err := filelock.TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	if l != nil {
		_ = l.Release()
	}
	if ok || l != nil {
		t.Fatal("TryAcquire took a lock that is held")
	}
}

func TestAcquireRelease(t *testing.T) {
	path := lockPath(t)
	l, err := filelock.Acquire(t.Context(), path)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("lock file after Acquire: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("lock file mode = %v, want 0600", fi.Mode().Perm())
	}
	if err := l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Errorf("second Release = %v, want nil", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lock file after Release: %v", err)
	}
	assertFree(t, path)
}

func TestAcquireKeepsExistingMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows modes only toggle read-only")
	}
	path := lockPath(t)
	if err := os.WriteFile(path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	mustAcquire(t, path)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("lock file mode = %v, want the existing 0640", fi.Mode().Perm())
	}
}

func TestTryAcquire(t *testing.T) {
	path := lockPath(t)
	l, ok, err := filelock.TryAcquire(path)
	if err != nil || !ok || l == nil {
		t.Fatalf("TryAcquire on a free lock = %v, %v, %v", l, ok, err)
	}
	// A second open file in the same process is excluded like another process.
	assertHeld(t, path)
	if _, err := filelock.Acquire(timeout(t, 50*time.Millisecond), path); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Acquire while held = %v, want context.DeadlineExceeded", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	assertFree(t, path)
}

func timeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestAcquireWaitsForRelease(t *testing.T) {
	path := lockPath(t)
	held, err := filelock.Acquire(t.Context(), path)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	got := make(chan error, 1)
	go func() {
		l, err := filelock.Acquire(timeout(t, 10*time.Second), path)
		if err == nil {
			err = l.Release()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("Acquire returned %v while the lock was held", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := held.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := <-got; err != nil {
		t.Fatalf("waiting Acquire: %v", err)
	}
}

func TestAcquireContextDone(t *testing.T) {
	errCause := errors.New("caller gave up")
	tests := []struct {
		name string
		ctx  func(t *testing.T) context.Context
		want []error
		// contended means another holder has the lock, so Acquire must wait;
		// the lock file therefore exists.
		contended bool
	}{
		{
			name: "cancelled before the call",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			want: []error{context.Canceled},
		},
		{
			name: "cancelled while waiting",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(30*time.Millisecond, cancel)
				t.Cleanup(cancel)
				return ctx
			},
			want:      []error{context.Canceled},
			contended: true,
		},
		{
			name: "deadline with a cause",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeoutCause(t.Context(), 30*time.Millisecond, errCause)
				t.Cleanup(cancel)
				return ctx
			},
			want:      []error{context.DeadlineExceeded, errCause},
			contended: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := lockPath(t)
			var held *filelock.Lock
			if tt.contended {
				held = mustAcquire(t, path)
			}
			l, err := filelock.Acquire(tt.ctx(t), path)
			if l != nil {
				t.Fatal("Acquire returned a lock with an error expected")
			}
			for _, want := range tt.want {
				if !errors.Is(err, want) {
					t.Errorf("Acquire = %v, want it to match %v", err, want)
				}
			}
			if !tt.contended {
				if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("lock file stat = %v, want it never created", err)
				}
				return
			}
			if err := held.Release(); err != nil {
				t.Fatal(err)
			}
			assertFree(t, path)
		})
	}
}

// endsAfterEntry is a context that is live for the first Err call and
// cancelled from then on, with a Done channel that never fires. It stands for
// a context that ends after Acquire's entry check, while the lock is free.
type endsAfterEntry struct {
	context.Context
	calls int
}

func (c *endsAfterEntry) Err() error {
	c.calls++
	if c.calls == 1 {
		return nil
	}
	return context.Canceled
}

func TestAcquireContextEndsBeforeAttempt(t *testing.T) {
	path := lockPath(t)
	l, err := filelock.Acquire(&endsAfterEntry{Context: context.Background()}, path)
	if l != nil {
		_ = l.Release()
		t.Fatal("Acquire took the lock after its context ended")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Acquire = %v, want context.Canceled", err)
	}
	assertFree(t, path)
}

func TestMissingParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(parent, "state.lock")

	if _, err := filelock.Acquire(t.Context(), path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Acquire = %v, want fs.ErrNotExist", err)
	}
	if _, ok, err := filelock.TryAcquire(path); ok || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("TryAcquire = %v, %v, want fs.ErrNotExist", ok, err)
	}
	if _, err := os.Stat(parent); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("parent stat = %v, want it never created", err)
	}
}

func TestReleaseConcurrent(t *testing.T) {
	l := mustAcquire(t, lockPath(t))
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- l.Release() }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Errorf("Release: %v", err)
		}
	}
}

const (
	helperEnv     = "CLIKIT_FILELOCK_HELPER"
	helperPathEnv = "CLIKIT_FILELOCK_PATH"
)

// TestChildProcess holds the lock in a child process, checks the parent is
// excluded, and checks the lock is freed when the child exits without
// releasing it.
func TestChildProcess(t *testing.T) {
	if os.Getenv(helperEnv) == "1" {
		holdHelper()
		return
	}
	path := lockPath(t)
	ctx := timeout(t, 30*time.Second)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChildProcess$")
	cmd.Env = append(os.Environ(), helperEnv+"=1", helperPathEnv+"="+path)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	lines := bufio.NewScanner(stdout)
	if !lines.Scan() {
		t.Fatalf("child ended before locking: %v", lines.Err())
	}
	if got := lines.Text(); got != "locked" {
		t.Fatalf("child printed %q, want %q", got, "locked")
	}

	assertHeld(t, path)
	if _, err := filelock.Acquire(timeout(t, 100*time.Millisecond), path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire while the child holds the lock = %v, want context.DeadlineExceeded", err)
	}

	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child: %v", err)
	}
	l, err := filelock.Acquire(timeout(t, 10*time.Second), path)
	if err != nil {
		t.Fatalf("Acquire after the child exited: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
}

// holdHelper takes the lock, reports it, and exits without releasing once
// stdin closes, so only the process exit frees the lock. It keeps the Lock
// reachable until then, and collects garbage before reporting so a Lock that
// was not kept would have its file closed while the parent checks it.
func holdHelper() {
	l, err := filelock.Acquire(context.Background(), os.Getenv(helperPathEnv))
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper:", err)
		os.Exit(2)
	}
	runtime.GC()
	fmt.Println("locked")
	_, _ = io.Copy(io.Discard, os.Stdin)
	runtime.KeepAlive(l)
	os.Exit(0)
}
