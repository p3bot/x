package docindex

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// SchemaVersion is stored as the file's user_version. Bump it for any change to
// the schema or to what is derived from a document or a row: an older index is
// recreated, never migrated. A bump also adds a step to docstore's
// stateMigrations, so that an older binary stops before it opens a newer index.
const SchemaVersion = 4

// documents.doc is the rowid of the document's fts entry, which holds the only
// copy of its body. fts stores its content: a contentless table cannot subtract
// a deleted entry's length from the average bm25 uses, so ranking would drift
// with every update. rows, aliases, and edges are keyed by id, not by document,
// since a row joins every document of its id and may arrive before any.
const schemaSQL = `
CREATE TABLE stores (
    key       TEXT PRIMARY KEY,
    name      TEXT NOT NULL,
    directory TEXT NOT NULL,
    kind      TEXT NOT NULL,
    extension TEXT NOT NULL,
    syntax    TEXT NOT NULL,
    built     TEXT NOT NULL
);

CREATE TABLE documents (
    doc      INTEGER PRIMARY KEY,
    store    TEXT NOT NULL,
    path     TEXT NOT NULL,
    dir      TEXT NOT NULL,
    name     TEXT NOT NULL,
    address  TEXT NOT NULL,
    id       TEXT NOT NULL,
    title    TEXT NOT NULL,
    modified TEXT NOT NULL,
    author   TEXT NOT NULL,
    UNIQUE (store, path)
);
CREATE INDEX documents_store_id ON documents (store, id);
CREATE INDEX documents_dir ON documents (store, dir);
CREATE INDEX documents_address ON documents (store, address);

CREATE TABLE rows (
    store     TEXT NOT NULL,
    id        TEXT NOT NULL,
    data      BLOB NOT NULL,
    error     TEXT NOT NULL,
    order_key TEXT NOT NULL,
    PRIMARY KEY (store, id)
);

CREATE TABLE aliases (
    store TEXT NOT NULL,
    id    TEXT NOT NULL,
    alias TEXT NOT NULL,
    PRIMARY KEY (store, id, alias)
);
CREATE INDEX aliases_alias ON aliases (alias);

CREATE TABLE edges (
    store  TEXT NOT NULL,
    id     TEXT NOT NULL,
    field  TEXT NOT NULL,
    target TEXT NOT NULL,
    PRIMARY KEY (store, id, field, target)
);
CREATE INDEX edges_target ON edges (target);

CREATE TABLE attachments (
    store TEXT NOT NULL,
    path  TEXT NOT NULL,
    id    TEXT NOT NULL,
    name  TEXT NOT NULL,
    PRIMARY KEY (store, path)
);
CREATE INDEX attachments_id ON attachments (store, id);

CREATE VIRTUAL TABLE fts USING fts5(
    title, name, path, body, fields,
    tokenize='porter unicode61'
);
`

// prepare brings the file to SchemaVersion. It reads the version before
// anything that writes, so a newer file is never modified.
func prepare(ctx context.Context, db *sql.DB) error {
	version, err := readVersion(ctx, db)
	if err != nil {
		return err
	}
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		return fmt.Errorf("set WAL mode: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("set WAL mode: journal mode stayed %q", mode)
	}
	if version == SchemaVersion {
		return nil
	}
	return write(ctx, db, func(tx *sql.Tx) error {
		version, err := readVersion(ctx, tx)
		if err != nil || version == SchemaVersion {
			return err
		}
		return recreate(ctx, tx)
	})
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readVersion(ctx context.Context, q queryer) (int, error) {
	var version int
	if err := q.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	if version > SchemaVersion {
		return 0, fmt.Errorf("%w: version %d, this binary reads %d", ErrNewerSchema, version, SchemaVersion)
	}
	return version, nil
}

// recreate drops whatever an older schema left and creates the current one.
func recreate(ctx context.Context, tx *sql.Tx) error {
	// Virtual tables go first: dropping one drops its shadow tables, which
	// cannot be dropped directly. IF EXISTS then skips them.
	drops, err := collect(ctx, tx, func(rows *sql.Rows) (string, error) {
		var kind, name string
		err := rows.Scan(&kind, &name)
		return fmt.Sprintf(`DROP %s IF EXISTS "%s"`, kind, strings.ReplaceAll(name, `"`, `""`)), err
	}, `
SELECT type, name FROM sqlite_master
WHERE type IN ('table', 'view', 'trigger') AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
ORDER BY sql NOT LIKE 'CREATE VIRTUAL%'`)
	if err != nil {
		return fmt.Errorf("list old schema: %w", err)
	}
	for _, drop := range drops {
		if _, err := tx.ExecContext(ctx, drop); err != nil {
			return fmt.Errorf("drop old schema: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version=%d`, SchemaVersion)); err != nil {
		return fmt.Errorf("stamp schema version: %w", err)
	}
	return nil
}
