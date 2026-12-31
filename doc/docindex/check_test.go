package docindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// entries lists the directory of the index at path.
func entries(t *testing.T, path string) string {
	t.Helper()
	found, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range found {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

func TestCheck(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	for name, tc := range map[string]struct {
		change func(t *testing.T, path string)
		want   error
	}{
		"sound":        {change: func(*testing.T, string) {}},
		"older schema": {change: func(t *testing.T, path string) { exec(t, path, `PRAGMA user_version=0`) }},
		"newer schema": {change: func(t *testing.T, path string) { exec(t, path, `PRAGMA user_version=99`) }, want: ErrNewerSchema},
		"not a database": {change: func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 1000)), 0o600); err != nil {
				t.Fatal(err)
			}
		}, want: ErrCorrupt},
		"damaged page":         {change: func(t *testing.T, path string) { damage(t, path, "documents") }, want: ErrCorrupt},
		"damage only reported": {change: func(t *testing.T, path string) { exec(t, path, `DELETE FROM fts_data WHERE id > 10`) }, want: ErrCorrupt},
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := closedIndex(t, r, head)
			tc.change(t, path)
			before := readFile(t, path)
			if err := Check(t.Context(), path); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if readFile(t, path) != before {
				t.Error("the file changed")
			}
		})
	}
}

func TestCheckReadsWhatTheLogHolds(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path := filepath.Join(t.TempDir(), "index.db")
	x := openIndex(t, path)
	update(t, x, alpha, head, r)
	if err := Check(t.Context(), path); err != nil {
		t.Error(err)
	}
	if got, err := x.Built(t.Context(), alpha.Key); err != nil || got.Commit != head {
		t.Errorf("Built = %q, %v", got, err)
	}
}

func TestCheckOfNoIndexCreatesNothing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "index.db")
	nfs := func(string) string { return "NFS" }
	if err := Check(t.Context(), path); err != nil || entries(t, path) != "" {
		t.Errorf("missing: %v, left %q", err, entries(t, path))
	}
	if err := check(t.Context(), path, busyTimeout, nfs); !errors.Is(err, ErrFilesystem) || entries(t, path) != "" {
		t.Errorf("missing on NFS: %v, left %q", err, entries(t, path))
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(t.Context(), path); err != nil || entries(t, path) != "index.db" || readFile(t, path) != "" {
		t.Errorf("empty: %v, left %q", err, entries(t, path))
	}
}

func TestCheckDoesNotOpenWhatItCannotWrite(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs file modes that stop a write")
	}
	r, head := fixture(t)
	for _, name := range []string{"index.db", "index.db-wal", "index.db-shm", "."} {
		path, _ := closedIndex(t, r, head)
		if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(filepath.Dir(path), name)
		mode := os.FileMode(0o400)
		if name == "." {
			mode = 0o500
		} else if err := os.WriteFile(target, []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(target, 0o700) })
		before := entries(t, path)
		if err := Check(t.Context(), path); !errors.Is(err, ErrUnwritable) || entries(t, path) != before {
			t.Errorf("%s: %v, left %q", name, err, entries(t, path))
		}
	}
}

func TestCheckThatCannotRunIsNotDamage(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path, _ := closedIndex(t, r, head)
	exec(t, path, `PRAGMA journal_mode=DELETE`)
	holder, err := connect(path, busyTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	if _, err := holder.ExecContext(t.Context(), `BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	err = check(t.Context(), path, 10*time.Millisecond, func(string) string { return "" })
	if err == nil || errors.Is(err, ErrCorrupt) {
		t.Errorf("busy: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Check(ctx, path); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}
