package docindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readFile(t testing.TB, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// closedIndex builds an index of one store and closes it, so the database file
// holds everything.
func closedIndex(t *testing.T, r *repo, head string) (path, contents string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "index.db")
	x, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	update(t, x, alpha, head, r)
	contents = dump(t, x)
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	return path, contents
}

func exec(t *testing.T, path string, statements ...string) {
	t.Helper()
	db, err := connect(path, busyTimeout)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range statements {
		if _, err := db.ExecContext(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (*repo, string) {
	t.Helper()
	r := newRepo()
	e := edit{}
	for _, id := range []string{idA, idB, idC} {
		e[id+"-doc.md"] = strings.Repeat("lorem ipsum ", 2000)
	}
	return r, r.commit("", e)
}

func TestOpenCreatesAnEmptyIndex(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"missing", "empty"} {
		path := filepath.Join(t.TempDir(), "index.db")
		if name == "empty" {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		x := openIndex(t, path)
		if got, err := x.Built(t.Context(), alpha.Key); err != nil || got != (Build{}) {
			t.Errorf("%s: Built = %q, %v", name, got, err)
		}
	}
}

func TestOpenPathWithURICharacters(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "a ?#%41&b")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	openIndex(t, filepath.Join(dir, "index.db"))
	if _, err := os.Stat(filepath.Join(dir, "index.db")); err != nil {
		t.Error(err)
	}
}

func TestOpenRecreatesAnOlderSchema(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path, want := closedIndex(t, r, head)
	exec(t, path, `PRAGMA user_version=0`, `CREATE TABLE left_over (a)`)
	x := openIndex(t, path)
	if got, err := x.Built(t.Context(), alpha.Key); err != nil || got != (Build{}) {
		t.Fatalf("Built = %q, %v", got, err)
	}
	update(t, x, alpha, head, r)
	if got := dump(t, x); got != want {
		t.Errorf("rebuilt index differs:\n%s", got)
	}
}

func TestOpenRefusesANewerSchemaUnmodified(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path, _ := closedIndex(t, r, head)
	for _, mode := range []string{"WAL", "DELETE"} {
		exec(t, path, `PRAGMA journal_mode=`+mode, `PRAGMA user_version=99`)
		before := readFile(t, path)
		if _, err := Open(t.Context(), path); !errors.Is(err, ErrNewerSchema) {
			t.Fatalf("%s: err = %v", mode, err)
		}
		if readFile(t, path) != before {
			t.Errorf("%s: the file changed", mode)
		}
	}
}

func TestNotADatabaseIsCorruptUntilReset(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path := filepath.Join(t.TempDir(), "index.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v, want ErrCorrupt", err)
	}
	if err := Reset(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	update(t, openIndex(t, path), alpha, head, r)
}

// damage overwrites the root page of table.
func damage(t *testing.T, path, table string) {
	t.Helper()
	db, err := connect(path, busyTimeout)
	if err != nil {
		t.Fatal(err)
	}
	var page, size int64
	if err := db.QueryRowContext(t.Context(),
		`SELECT rootpage FROM sqlite_master WHERE name = ?`, table).Scan(&page); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `PRAGMA page_size`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(strings.Repeat("\xa5", int(size))), (page-1)*size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDamagedPageIsCorruptUntilReset(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path, want := closedIndex(t, r, head)
	damage(t, path, "documents")

	x, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("open reads no content page, yet: %v", err)
	}
	_, err = x.ByID(t.Context(), []string{alpha.Key}, idA)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("lookup err = %v, want ErrCorrupt", err)
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}

	if err := Reset(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file was not deleted: %v", err)
	}
	fresh := openIndex(t, path)
	update(t, fresh, alpha, head, r)
	if got := dump(t, fresh); got != want {
		t.Errorf("rebuilt index differs:\n%s", got)
	}
}

// Some damage SQLite only reports in the rows of the integrity check, which
// then succeeds.
func TestResetDeletesWhatTheCheckOnlyReports(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path, _ := closedIndex(t, r, head)
	exec(t, path, `DELETE FROM fts_data WHERE id > 10`)
	if err := Reset(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file was not deleted: %v", err)
	}
}

// A handle left on the deleted file must not disturb the new one when it
// writes and closes.
func TestResetUnderAnOpenIndex(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path, _ := closedIndex(t, r, head)
	damage(t, path, "attachments")
	old, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Reset(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	x := openIndex(t, path)
	update(t, x, bravo, head, r)
	want := dump(t, x)
	_ = old.Forget(t.Context(), bravo.Key) // Lost with the deleted file, or corrupt.
	if err := old.Close(); err != nil {
		t.Log(err)
	}
	if got := dump(t, openIndex(t, path)); got != want {
		t.Errorf("new index changed:\n%s", got)
	}
}

func TestResetLeavesASoundIndexAlone(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path, want := closedIndex(t, r, head)
	before := readFile(t, path)
	if err := Reset(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if readFile(t, path) != before {
		t.Error("the file changed")
	}
	if got := dump(t, openIndex(t, path)); got != want {
		t.Errorf("index changed:\n%s", got)
	}

	missing := filepath.Join(t.TempDir(), "index.db")
	if err := Reset(t.Context(), missing); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Reset created a file: %v", err)
	}
}

func TestResetReturnsAnUnrelatedFailureAndDeletesNothing(t *testing.T) {
	t.Parallel()
	r, head := fixture(t)
	path, _ := closedIndex(t, r, head)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := Reset(ctx, path)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCorrupt) {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
}

func TestOpenUnderAWriteLockDiscardsNothing(t *testing.T) {
	t.Parallel()
	const busy = 50 * time.Millisecond
	none := func(string) string { return "" }
	r, head := fixture(t)
	for _, version := range []string{"current", "older"} {
		t.Run(version, func(t *testing.T) {
			path, want := closedIndex(t, r, head)
			if version == "older" {
				exec(t, path, `PRAGMA user_version=0`)
			}
			holder, err := connect(path, busy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Close() }()
			tx, err := holder.BeginTx(t.Context(), &sql.TxOptions{})
			if err != nil {
				t.Fatal(err)
			}

			x, err := open(t.Context(), path, busy, none)
			switch {
			case version == "older" && (err == nil || errors.Is(err, ErrCorrupt)):
				t.Fatalf("err = %v, want busy", err)
			case version == "current" && err != nil:
				t.Fatal(err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if x == nil {
				exec(t, path, fmt.Sprintf(`PRAGMA user_version=%d`, SchemaVersion))
				x = openIndex(t, path)
			} else {
				defer func() { _ = x.Close() }()
			}
			if got := dump(t, x); got != want {
				t.Errorf("data changed:\n%s", got)
			}
		})
	}
}

func TestOpenRefusesANonLocalFilesystem(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "index.db")
	_, err := open(t.Context(), path, busyTimeout, func(string) string { return "NFS" })
	if err == nil || !strings.Contains(err.Error(), "NFS") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused index was created: %v", err)
	}
}
