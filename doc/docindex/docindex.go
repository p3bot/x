// Package docindex is the document store's read model: one SQLite FTS5 file,
// partitioned by store, updated from a stream of changes in each store and
// never running git. It answers search, filtered listings, lookups by id,
// alias, id prefix, and address, and back-links across stores.
//
// Every query covers exactly the store keys it is given: a key that is not
// indexed contributes nothing, and no keys match nothing.
//
// The index is derived and rebuildable. It declares no domain codes: its one
// coded error is the canonical CURSOR_INVALID, and every other condition a
// caller acts on is an exported error.
package docindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite" // pure Go, with FTS5 compiled in
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/p3bot/x/clikit/fault"
)

var (
	// ErrCorrupt is the error when SQLite reports the index file corrupt or not
	// a database, at Open or in any later operation. Reset is the remedy.
	ErrCorrupt = errors.New("index is corrupt")
	// ErrNewerSchema is Open's error for an index written by a newer version of
	// this package. The file is left as it was.
	ErrNewerSchema = errors.New("index schema is newer than this binary")
	// ErrNoMatch is List's error when its filter matches nothing. A filter that
	// matches only a store that holds no document is an empty listing instead.
	ErrNoMatch = errors.New("nothing matches the filter")
	// ErrFilesystem is the error for an index on a network or FUSE filesystem,
	// which Open refuses.
	ErrFilesystem = errors.New("index is not on a local filesystem")
)

const busyTimeout = 5 * time.Second

// Index is an open index file. It is safe for concurrent use, and any number
// of processes may hold the same file open.
type Index struct {
	db *sql.DB
}

// Open opens the index at path, creating it in an existing directory when it is
// missing or empty. An index of an older schema is recreated empty, so that no
// store has a built-from commit and the next Update of each is a full build.
// An index of a newer schema is ErrNewerSchema, and a damaged one may be
// ErrCorrupt here or only from a later operation. Open refuses a directory on a
// network or FUSE filesystem, where WAL is unsafe; on Windows nothing is
// detected.
//
// The caller holds one lock covering the whole index file while it calls Open,
// and across a Reset and the Open that follows it. It does not hold that lock
// during searches, lookups, builds, or updates. A per-store lock does not
// qualify.
func Open(ctx context.Context, path string) (*Index, error) {
	return open(ctx, path, busyTimeout, classifyNonLocal)
}

func open(ctx context.Context, path string, busy time.Duration, classify func(dir string) string) (_ *Index, err error) {
	defer annotate(&err, "open "+path)
	if err := checkFilesystem(path, classify); err != nil {
		return nil, err
	}
	db, err := connect(path, busy)
	if err != nil {
		return nil, err
	}
	if err := prepare(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Index{db: db}, nil
}

func checkFilesystem(path string, classify func(dir string) string) error {
	if label := classify(filepath.Dir(path)); label != "" {
		return fmt.Errorf("%w: its directory is on %s, where WAL is unsafe", ErrFilesystem, label)
	}
	return nil
}

func connect(path string, busy time.Duration) (*sql.DB, error) { return connectAs(path, "rwc", busy) }

// connectAs opens a handle in one of SQLite's URI modes, without touching the
// file. It holds one connection, since pooled connections of one process only
// contend with each other for SQLite's locks.
func connectAs(path, mode string, busy time.Duration) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	// A URI, so that "?", "#", and "%" in a path stay part of the path.
	dsn := fmt.Sprintf("file://%s?mode=%s&_pragma=busy_timeout(%d)&_txlock=immediate",
		(&url.URL{Path: slashed}).EscapedPath(), mode, busy.Milliseconds())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// Close closes the index.
func (x *Index) Close() error {
	return x.db.Close()
}

// read runs fn in a transaction that sees one snapshot and takes no write
// lock. It always rolls back, so fn may use temporary tables freely.
func (x *Index) read(ctx context.Context, fn func(*sql.Tx) error) (err error) {
	tx, err := x.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rollback(tx)) }()
	return fn(tx)
}

// write runs fn in a transaction holding the write lock from its start.
func write(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rollback(tx)) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func rollback(tx *sql.Tx) error {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("rollback: %w", err)
	}
	return nil
}

// annotate names the failed operation and marks SQLite's corruption reports
// with ErrCorrupt. A coded error passes unchanged.
func annotate(err *error, op string) {
	var coded *fault.Error
	switch {
	case *err == nil || errors.As(*err, &coded):
	case isCorrupt(*err):
		*err = fmt.Errorf("docindex: %s: %w: %w", op, ErrCorrupt, *err)
	default:
		*err = fmt.Errorf("docindex: %s: %w", op, *err)
	}
}

func isCorrupt(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	// The low byte is the primary code of an extended one.
	code := se.Code() & 0xff
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
}
