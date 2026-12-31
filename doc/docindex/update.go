package docindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/orderkey"
)

// Store is one partition of the index.
type Store struct {
	// Key identifies the partition and is stable for the life of the store.
	Key string
	// Name is the store's canonical name. It is searchable and orders stores,
	// and a change of it rebuilds the partition.
	Name string
	// Directory is where the store is in its repository at the commit the partition
	// is built at. The source reads changes in one directory, so a change of it
	// rebuilds the partition.
	Directory string
	// Kind is the kind that the store's config.cue declares at the commit the
	// partition is built at. It decides which files are documents and what their
	// titles are, so a change of it rebuilds the partition.
	Kind docformat.StoreKind
}

// Build is what a store's partition was built from.
type Build struct {
	Store Store
	// Commit is empty when the store is not indexed.
	Commit string
}

// Built returns what the store's partition was built from, or the zero Build when
// the store is not indexed.
func (x *Index) Built(ctx context.Context, key string) (_ Build, err error) {
	defer annotate(&err, "read built-from commit of "+key)
	return x.build(ctx, key)
}

// Update brings the store's partition to head, reading only what changed since
// its built-from commit. It builds in full when there is no such commit, the
// store's name, directory, or kind differs from the one recorded, or the source
// reports ErrNotAncestor. Every source read finishes before the write lock is taken,
// and the partition changes in one transaction, so a failure keeps the previous
// build. When updates of one store race, the index ends at the head of the one
// that commits last.
func (x *Index) Update(ctx context.Context, store Store, head string, src Source) (err error) {
	defer annotate(&err, "update "+store.Key)
	if err := checkBuild(store, head); err != nil {
		return err
	}
	for {
		was, err := x.build(ctx, store.Key)
		if err != nil {
			return err
		}
		since := was.Commit
		if was.Store != store {
			since = ""
		}
		if since == head {
			return nil
		}
		b, err := readBatch(ctx, src, store, since, head)
		if errors.Is(err, ErrNotAncestor) && since != "" {
			b, err = readBatch(ctx, src, store, "", head)
		}
		if err != nil {
			return err
		}
		err = x.apply(ctx, store, head, b, was)
		// Another writer moved the partition, so these changes no longer start
		// from what it holds.
		if errors.Is(err, errMoved) {
			continue
		}
		return err
	}
}

// Rebuild replaces the store's partition with a full build at head, as Update
// does for a store never indexed.
func (x *Index) Rebuild(ctx context.Context, store Store, head string, src Source) (err error) {
	defer annotate(&err, "rebuild "+store.Key)
	if err := checkBuild(store, head); err != nil {
		return err
	}
	b, err := readBatch(ctx, src, store, "", head)
	if err != nil {
		return err
	}
	return x.apply(ctx, store, head, b, Build{})
}

// Forget deletes the store's partition. An unknown key is not an error. An
// Update of the store still in flight indexes it again.
func (x *Index) Forget(ctx context.Context, key string) (err error) {
	defer annotate(&err, "forget "+key)
	return write(ctx, x.db, func(tx *sql.Tx) error {
		return clearPartition(ctx, tx, key)
	})
}

func checkBuild(store Store, head string) error {
	if store.Key == "" || store.Name == "" || head == "" {
		return fmt.Errorf("store key %q, name %q, and head %q must all be set", store.Key, store.Name, head)
	}
	if err := store.Kind.Check(); err != nil {
		return fmt.Errorf("store %s: %w", store.Key, err)
	}
	return nil
}

var errMoved = errors.New("partition moved during the update")

func (x *Index) build(ctx context.Context, key string) (Build, error) {
	return readBuild(ctx, x.db, key)
}

// readBuild returns the zero Build for a store that is not indexed.
func readBuild(ctx context.Context, q queryer, key string) (Build, error) {
	var b Build
	err := q.QueryRowContext(ctx, `SELECT `+storeColumns+`, s.built FROM stores s WHERE s.key = ?`, key).
		Scan(append(b.Store.columns(), &b.Commit)...)
	if errors.Is(err, sql.ErrNoRows) {
		return Build{}, nil
	}
	return b, err
}

// storeColumns selects a Store from the stores table s, for columns to scan.
const storeColumns = `s.key, s.name, s.directory, s.kind, s.extension, s.syntax`

func (s *Store) columns() []any {
	return []any{&s.Key, &s.Name, &s.Directory, &s.Kind.Name, &s.Kind.Extension, &s.Kind.Syntax}
}

// stamp is the commit behind a change, and the change's place in the stream,
// which orders changes whatever their times.
type stamp struct {
	seq    int
	author string
	time   time.Time
}

type kind int

const (
	kindDocument kind = iota + 1
	kindRow
	kindAttachment
)

// file is the last change the stream made to one indexed path.
type file struct {
	kind    kind
	id      string
	name    string
	removed bool
	blob    string
	stamp   stamp
}

// batch is everything one build reads from its source.
type batch struct {
	full  bool
	since string
	files map[string]file
	// related is the last change to the row or an attachment of each id.
	related map[string]stamp
	blobs   map[string][]byte
}

func readBatch(ctx context.Context, src Source, store Store, since, head string) (batch, error) {
	b := batch{full: since == "", since: since, files: map[string]file{}, related: map[string]stamp{}}
	seq := 0
	for c, err := range src.Changes(ctx, store.Key, since, head) {
		if err != nil {
			return batch{}, fmt.Errorf("read changes: %w", err)
		}
		if c.Path == "" || (!c.Removed && c.Blob == "") {
			return batch{}, fmt.Errorf("read changes: a write of %q has no path or no blob", c.Path)
		}
		f, ok := classify(store.Kind.Extension, c.Path)
		if !ok {
			continue
		}
		seq++
		f.removed, f.blob = c.Removed, c.Blob
		f.stamp = stamp{seq: seq, author: c.Author, time: c.Time}
		b.files[c.Path] = f
		if f.kind != kindDocument {
			b.related[f.id] = f.stamp
		}
	}

	var ids []string
	for _, f := range b.files {
		if !f.removed && f.kind != kindAttachment {
			ids = append(ids, f.blob)
		}
	}
	if len(ids) == 0 {
		return b, nil
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	blobs, err := src.Blobs(ctx, store.Key, ids)
	if err != nil {
		return batch{}, fmt.Errorf("read blobs: %w", err)
	}
	for _, id := range ids {
		if _, ok := blobs[id]; !ok {
			return batch{}, fmt.Errorf("read blobs: the source did not return blob %s", id)
		}
	}
	b.blobs = blobs
	return b, nil
}

// classify reports what the index holds for p in a store whose documents have
// the extension ext, and false for a path it does not index. A row is only one at the path docformat.RowPath gives its id.
func classify(ext docformat.Extension, p string) (file, bool) {
	c := ext.Classify(p)
	switch c.Class {
	case docformat.ClassDocument:
		return file{kind: kindDocument, id: c.ID, name: c.Name}, true
	case docformat.ClassUnregistered:
		return file{kind: kindDocument, name: ext.Stem(path.Base(p))}, true
	case docformat.ClassAttachment:
		return file{kind: kindAttachment, id: c.ID, name: c.Name}, true
	case docformat.ClassNotContent:
		id := strings.TrimSuffix(path.Base(p), ".cue")
		if row, err := docformat.RowPath(id); err == nil && row == p {
			return file{kind: kindRow, id: id}, true
		}
	case docformat.ClassInvalid, docformat.ClassOwnerless:
	}
	return file{}, false
}

// apply writes b in one transaction. was is the build b was read against;
// a full build replaces whatever is there.
func (x *Index) apply(ctx context.Context, store Store, head string, b batch, was Build) error {
	return write(ctx, x.db, func(tx *sql.Tx) error {
		if b.full {
			if err := clearPartition(ctx, tx, store.Key); err != nil {
				return err
			}
		} else {
			now, err := readBuild(ctx, tx, store.Key)
			if err != nil {
				return err
			}
			if now != was {
				return errMoved
			}
		}

		a := applier{ctx: ctx, tx: tx, store: store, stale: map[int64]bool{}, bodies: map[int64][]byte{}}
		paths := slices.Sorted(maps.Keys(b.files))
		for _, p := range paths {
			if err := a.file(p, b.files[p], b.blobs); err != nil {
				return fmt.Errorf("index %s: %w", p, err)
			}
		}
		for _, id := range slices.Sorted(maps.Keys(b.related)) {
			if err := a.related(id, b); err != nil {
				return fmt.Errorf("index changes of %s: %w", id, err)
			}
		}
		for _, doc := range slices.Sorted(maps.Keys(a.stale)) {
			if err := a.search(doc); err != nil {
				return fmt.Errorf("index text: %w", err)
			}
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO stores (key, name, directory, kind, extension, syntax, built) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (key) DO UPDATE SET built = excluded.built`,
			store.Key, store.Name, store.Directory, store.Kind.Name, store.Kind.Extension, store.Kind.Syntax, head)
		return err
	})
}

func clearPartition(ctx context.Context, tx *sql.Tx, key string) error {
	for _, q := range []string{
		`DELETE FROM fts WHERE rowid IN (SELECT doc FROM documents WHERE store = ?)`,
		`DELETE FROM documents WHERE store = ?`,
		`DELETE FROM rows WHERE store = ?`,
		`DELETE FROM aliases WHERE store = ?`,
		`DELETE FROM edges WHERE store = ?`,
		`DELETE FROM attachments WHERE store = ?`,
		`DELETE FROM stores WHERE key = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, key); err != nil {
			return fmt.Errorf("clear store %s: %w", key, err)
		}
	}
	return nil
}

type applier struct {
	ctx   context.Context
	tx    *sql.Tx
	store Store
	// stale holds the documents whose search entry must be written.
	stale map[int64]bool
	// bodies holds the body of each document this batch wrote. Any other body
	// is in its search entry.
	bodies map[int64][]byte
}

func (a *applier) exec(query string, args ...any) error {
	_, err := a.tx.ExecContext(a.ctx, query, args...)
	return err
}

func (a *applier) file(p string, f file, blobs map[string][]byte) error {
	switch f.kind {
	case kindDocument:
		return a.document(p, f, blobs[f.blob])
	case kindRow:
		return a.row(f, blobs[f.blob])
	case kindAttachment:
		if f.removed {
			return a.exec(`DELETE FROM attachments WHERE store = ? AND path = ?`, a.store.Key, p)
		}
		return a.exec(`INSERT OR REPLACE INTO attachments (store, path, id, name) VALUES (?, ?, ?, ?)`,
			a.store.Key, p, f.id, f.name)
	}
	return fmt.Errorf("unknown file kind %d", f.kind)
}

// storedTime is t as the modified column holds it: in its own zone, else in UTC,
// else the zero time. Go formats years and zones that it does not parse, and a
// stored time that does not parse fails every query that returns its document.
func storedTime(t time.Time) string {
	for _, t := range []time.Time{t, t.UTC()} {
		s := t.Format(time.RFC3339Nano)
		if back, err := time.Parse(time.RFC3339Nano, s); err == nil && back.Equal(t) {
			return s
		}
	}
	return time.Time{}.Format(time.RFC3339Nano)
}

func (a *applier) document(p string, f file, body []byte) error {
	if f.removed {
		err := a.exec(`DELETE FROM fts WHERE rowid = (SELECT doc FROM documents WHERE store = ? AND path = ?)`,
			a.store.Key, p)
		if err != nil {
			return err
		}
		return a.exec(`DELETE FROM documents WHERE store = ? AND path = ?`, a.store.Key, p)
	}
	dir, _, ok := strings.CutLast(p, "/")
	address := f.name
	if ok {
		address = dir + "/" + f.name
	} else {
		dir = ""
	}
	var doc int64
	err := a.tx.QueryRowContext(a.ctx, `
INSERT INTO documents (store, path, dir, name, address, id, title, modified, author)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (store, path) DO UPDATE SET
    title = excluded.title, modified = excluded.modified, author = excluded.author
RETURNING doc`,
		a.store.Key, p, dir, f.name, address, f.id, title(a.store.Kind.Syntax, string(body)),
		storedTime(f.stamp.time), f.stamp.author).Scan(&doc)
	if err != nil {
		return err
	}
	a.stale[doc] = true
	a.bodies[doc] = body
	return nil
}

// row replaces everything derived from one id's row.
func (a *applier) row(f file, data []byte) error {
	for _, q := range []string{
		`DELETE FROM rows WHERE store = ? AND id = ?`,
		`DELETE FROM aliases WHERE store = ? AND id = ?`,
		`DELETE FROM edges WHERE store = ? AND id = ?`,
	} {
		if err := a.exec(q, a.store.Key, f.id); err != nil {
			return err
		}
	}
	if f.removed {
		return nil
	}

	row, decodeErr := docformat.DecodeRow(data)
	var errText, order string
	if decodeErr != nil {
		errText = decodeErr.Error()
	}
	if s, ok := row[docformat.FieldOrder].Text(); ok && orderkey.Valid(s) {
		order = s
	}
	err := a.exec(`INSERT INTO rows (store, id, data, error, order_key) VALUES (?, ?, ?, ?, ?)`,
		a.store.Key, f.id, append([]byte{}, data...), errText, order)
	if err != nil {
		return err
	}
	for field, value := range row {
		for _, item := range value.Items() {
			s, ok := item.Text()
			if !ok {
				continue
			}
			switch {
			case field == docformat.FieldAliases:
				err = a.exec(`INSERT OR IGNORE INTO aliases (store, id, alias) VALUES (?, ?, ?)`,
					a.store.Key, f.id, s)
			case docaddress.IsID(s):
				err = a.exec(`INSERT OR IGNORE INTO edges (store, id, field, target) VALUES (?, ?, ?, ?)`,
					a.store.Key, f.id, field, s)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// related carries a row or attachment change to the documents of its id: it is
// their latest change unless their body was written later in the stream, and a
// row change also changes their search entry.
func (a *applier) related(id string, b batch) error {
	latest := b.related[id]
	rowPath, err := docformat.RowPath(id)
	if err != nil {
		return err
	}
	_, rowChanged := b.files[rowPath]

	type written struct {
		doc  int64
		path string
	}
	docs, err := collect(a.ctx, a.tx, func(rows *sql.Rows) (d written, err error) {
		err = rows.Scan(&d.doc, &d.path)
		return d, err
	}, `SELECT doc, path FROM documents WHERE store = ? AND id = ? ORDER BY doc`, a.store.Key, id)
	if err != nil {
		return err
	}
	for _, d := range docs {
		if rowChanged {
			a.stale[d.doc] = true
		}
		if body, ok := b.files[d.path]; ok && body.stamp.seq > latest.seq {
			continue
		}
		err := a.exec(`UPDATE documents SET modified = ?, author = ? WHERE doc = ?`,
			storedTime(latest.time), latest.author, d.doc)
		if err != nil {
			return err
		}
	}
	return nil
}

// search writes one document's search entry from what the tables and this batch
// hold.
func (a *applier) search(doc int64) error {
	var p, name, heading string
	var data []byte
	err := a.tx.QueryRowContext(a.ctx, `
SELECT d.path, d.name, d.title, r.data
FROM documents d LEFT JOIN rows r ON r.store = d.store AND r.id = d.id
WHERE d.doc = ?`, doc).Scan(&p, &name, &heading, &data)
	if err != nil {
		return err
	}
	fields, err := searchFields(data)
	if err != nil {
		return err
	}
	body, written := a.bodies[doc]
	if !written {
		err := a.tx.QueryRowContext(a.ctx, `SELECT body FROM fts WHERE rowid = ?`, doc).Scan(&body)
		if err != nil {
			return fmt.Errorf("read body: %w", err)
		}
	}
	if err := a.exec(`DELETE FROM fts WHERE rowid = ?`, doc); err != nil {
		return err
	}
	return a.exec(`INSERT INTO fts (rowid, title, name, path, body, fields) VALUES (?, ?, ?, ?, ?, ?)`,
		doc, searchable(heading), searchable(name), searchable(a.store.Name+" "+p), searchable(string(body)), searchable(fields))
}

// searchFields is the text of a row's string fields and string list items. A
// missing or undecodable row has none.
func searchFields(data []byte) (string, error) {
	if data == nil {
		return "", nil
	}
	row, err := docformat.DecodeRow(data)
	var bad *docformat.DecodeError
	if errors.As(err, &bad) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var words []string
	for _, field := range slices.Sorted(maps.Keys(row)) {
		for _, v := range append(row[field].Items(), row[field]) {
			if s, ok := v.Text(); ok {
				words = append(words, s)
			}
		}
	}
	return strings.Join(words, "\n"), nil
}
