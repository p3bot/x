package docindex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/p3bot/x/doc/docformat"
)

// Document is one indexed document, as search, listings, and lookups return it.
type Document struct {
	Store Store
	// Path is the file, relative to the store's directory.
	Path string
	// Address is the path part of store:path. It is not unique.
	Address string
	// ID is empty for an unregistered document.
	ID   string
	Name string
	// Title is empty for a document with none, as every one in a plain store is.
	Title string
	// Row is nil when the document has no row or its row does not decode.
	Row docformat.Row
	// RowError is why the row does not decode, or "".
	RowError string
	// Modified and Author are those of the last commit that wrote or removed
	// the body, the row, or an attachment. Modified is zero when that commit has
	// no date that RFC 3339 can write.
	Modified time.Time
	Author   string
}

// Attachment is one attachment of a document id.
type Attachment struct {
	Name string
	// Path is the file, relative to the store's directory, which need not sit beside its
	// owner.
	Path string
}

// BackLink is a document whose row names an id in a list field.
type BackLink struct {
	Field    string
	Document Document
}

// Candidate is a document a fragment can match by its address.
type Candidate struct {
	Store   Store
	Address string
	// Name is the address's last segment.
	Name string
	// ID is empty for an unregistered document.
	ID string
}

// MinPrefixLength is the fewest characters ByIDPrefix accepts.
const MinPrefixLength = 4

// ErrPrefixTooShort is ByIDPrefix's error for a prefix shorter than
// MinPrefixLength.
var ErrPrefixTooShort = fmt.Errorf("id prefix is shorter than %d characters", MinPrefixLength)

// ByID returns every document with the id.
func (x *Index) ByID(ctx context.Context, stores []string, id string) (_ []Document, err error) {
	defer annotate(&err, "look up id "+id)
	if id == "" {
		return nil, nil
	}
	return x.lookup(ctx, stores, `d.id = ?`, id)
}

// ByAlias returns every document whose row lists the alias.
func (x *Index) ByAlias(ctx context.Context, stores []string, alias string) (_ []Document, err error) {
	defer annotate(&err, "look up alias "+alias)
	return x.lookup(ctx, stores,
		`(d.store, d.id) IN (SELECT store, id FROM aliases WHERE alias = ?)`, alias)
}

// ByAddress returns every document at the address.
func (x *Index) ByAddress(ctx context.Context, stores []string, address string) (_ []Document, err error) {
	defer annotate(&err, "look up address "+address)
	return x.lookup(ctx, stores, `d.address = ?`, address)
}

// ByIDPrefix returns the documents in the files of one directory, "" for the
// top, whose id starts with prefix. More than one result is an ambiguous
// prefix.
func (x *Index) ByIDPrefix(ctx context.Context, stores []string, dir, prefix string) (_ []Document, err error) {
	defer annotate(&err, "look up id prefix "+prefix)
	if len(prefix) < MinPrefixLength {
		return nil, fmt.Errorf("%w: %q", ErrPrefixTooShort, prefix)
	}
	return x.lookup(ctx, stores, `d.dir = ? AND substr(d.id, 1, length(?)) = ?`, dir, prefix, prefix)
}

// lookup returns the covered documents matching where, by store name, then key,
// then path.
func (x *Index) lookup(ctx context.Context, stores []string, where string, args ...any) ([]Document, error) {
	covered, err := jsonList(stores)
	if err != nil {
		return nil, err
	}
	var out []Document
	err = x.read(ctx, func(tx *sql.Tx) error {
		ids, err := collect(ctx, tx, scanOne[int64], `
SELECT d.doc FROM documents d JOIN stores s ON s.key = d.store
WHERE d.store IN (SELECT value FROM json_each(?)) AND `+where+`
ORDER BY s.name, s.key, d.path`, append([]any{covered}, args...)...)
		if err != nil {
			return err
		}
		out, err = documents(ctx, tx, ids)
		return err
	})
	return out, err
}

// Candidates returns every document of the covered stores. Files added by hand
// can share an address, so one can repeat.
func (x *Index) Candidates(ctx context.Context, stores []string) (_ []Candidate, err error) {
	defer annotate(&err, "list candidates")
	covered, err := jsonList(stores)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	err = x.read(ctx, func(tx *sql.Tx) error {
		out, err = collect(ctx, tx, func(rows *sql.Rows) (c Candidate, err error) {
			err = rows.Scan(append(c.Store.columns(), &c.Address, &c.Name, &c.ID)...)
			return c, err
		}, `
SELECT `+storeColumns+`, d.address, d.name, d.id
FROM documents d JOIN stores s ON s.key = d.store
WHERE d.store IN (SELECT value FROM json_each(?))
ORDER BY s.name, s.key, d.address, d.path`, covered)
		return err
	})
	return out, err
}

// BackLinks returns each covered document whose row holds id in a list field,
// once per field. It reads no schema, so the caller keeps the fields its
// store declares as relations.
func (x *Index) BackLinks(ctx context.Context, stores []string, id string) (_ []BackLink, err error) {
	defer annotate(&err, "read back-links of "+id)
	covered, err := jsonList(stores)
	if err != nil {
		return nil, err
	}
	type link struct {
		doc   int64
		field string
	}
	var out []BackLink
	err = x.read(ctx, func(tx *sql.Tx) error {
		links, err := collect(ctx, tx, func(rows *sql.Rows) (l link, err error) {
			err = rows.Scan(&l.doc, &l.field)
			return l, err
		}, `
SELECT d.doc, e.field
FROM edges e
JOIN documents d ON d.store = e.store AND d.id = e.id
JOIN stores s ON s.key = d.store
WHERE e.target = ? AND e.store IN (SELECT value FROM json_each(?))
ORDER BY s.name, s.key, d.path, e.field`, id, covered)
		if err != nil {
			return err
		}
		ids := make([]int64, len(links))
		for i, l := range links {
			ids[i] = l.doc
		}
		docs, err := documents(ctx, tx, ids)
		if err != nil {
			return err
		}
		for i, l := range links {
			out = append(out, BackLink{Field: l.field, Document: docs[i]})
		}
		return nil
	})
	return out, err
}

// Attachments returns the attachments of a document id in one store, by name.
func (x *Index) Attachments(ctx context.Context, store, id string) (_ []Attachment, err error) {
	defer annotate(&err, "read attachments of "+id)
	var out []Attachment
	err = x.read(ctx, func(tx *sql.Tx) error {
		out, err = collect(ctx, tx, func(rows *sql.Rows) (a Attachment, err error) {
			err = rows.Scan(&a.Name, &a.Path)
			return a, err
		}, `SELECT name, path FROM attachments WHERE store = ? AND id = ? ORDER BY name, path`, store, id)
		return err
	})
	return out, err
}

// jsonList passes a set of values as one SQL parameter, for json_each.
func jsonList[T any](values []T) (string, error) {
	if len(values) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(values)
	return string(b), err
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// collect reads every row of a query. It closes the rows before returning, as
// the single connection requires before the next query.
func collect[T any](ctx context.Context, q querier, scan func(*sql.Rows) (T, error), query string, args ...any) (out []T, err error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanOne[T any](rows *sql.Rows) (v T, err error) {
	err = rows.Scan(&v)
	return v, err
}

// documents reads the documents ids names, in that order. An id may repeat.
func documents(ctx context.Context, tx *sql.Tx, ids []int64) ([]Document, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list, err := jsonList(ids)
	if err != nil {
		return nil, err
	}
	type found struct {
		doc int64
		d   Document
	}
	all, err := collect(ctx, tx, func(rows *sql.Rows) (f found, err error) {
		var modified string
		var data []byte
		var rowErr sql.NullString
		d := &f.d
		err = rows.Scan(append(append([]any{&f.doc}, d.Store.columns()...), &d.Path, &d.Address, &d.ID, &d.Name, &d.Title,
			&modified, &d.Author, &data, &rowErr)...)
		if err != nil {
			return f, err
		}
		if d.Modified, err = time.Parse(time.RFC3339Nano, modified); err != nil {
			return f, fmt.Errorf("modified time of %s: %w", d.Path, err)
		}
		// Both are NULL for a document with no row.
		d.RowError = rowErr.String
		if !rowErr.Valid || d.RowError != "" {
			return f, nil
		}
		if d.Row, err = docformat.DecodeRow(data); err != nil {
			return f, fmt.Errorf("row of %s: %w", d.Path, err)
		}
		return f, nil
	}, `
SELECT d.doc, `+storeColumns+`, d.path, d.address, d.id, d.name, d.title, d.modified, d.author, r.data, r.error
FROM documents d
JOIN stores s ON s.key = d.store
LEFT JOIN rows r ON r.store = d.store AND r.id = d.id
WHERE d.doc IN (SELECT value FROM json_each(?))`, list)
	if err != nil {
		return nil, err
	}
	byDoc := make(map[int64]Document, len(all))
	for _, f := range all {
		byDoc[f.doc] = f.d
	}
	out := make([]Document, len(ids))
	for i, id := range ids {
		d, ok := byDoc[id]
		if !ok {
			return nil, fmt.Errorf("document %d has no store", id)
		}
		out[i] = d
	}
	return out, nil
}
