package docindex

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/fault"
)

// Page is one page of a search or a listing.
type Page[T any] struct {
	Items []T
	// Offset is the number of results before this page.
	Offset int
	// Total is the number of results across every page.
	Total int
	// Next is the cursor of the following page, or "" on the last.
	Next string
}

// Paging selects a page. A cursor is valid only for the operation and query it
// came from, over the same stores at the same built-from commits and names. A
// search cursor also needs the same matches in the same order: ranking draws on
// every store in the index, so an update of a store the search does not cover
// can reorder them. Any other cursor is CURSOR_INVALID.
type Paging struct {
	// Limit is the most results to return; zero or less is all that remain.
	Limit int
	// Cursor is a Page.Next, or "" for the first page.
	Cursor string
}

// SearchQuery is a full-text search.
type SearchQuery struct {
	Stores []string
	// Input is plain words, never a query language. It is split as the index
	// splits text, and a match holds every word. Input with no words matches
	// nothing.
	Input string
	Paging
}

// Weights of the fts columns: title, name, path, body, and fields.
const rank = `bm25(fts, 10.0, 10.0, 2.0, 1.0, 2.0)`

// Search returns the covered documents matching the query, best first.
func (x *Index) Search(ctx context.Context, q SearchQuery) (page Page[Document], err error) {
	defer annotate(&err, "search")
	err = x.read(ctx, func(tx *sql.Tx) error {
		stores, covered, err := coverage(ctx, tx, q.Stores)
		if err != nil {
			return err
		}
		words, err := tokenise(ctx, tx, q.Input)
		if err != nil {
			return fmt.Errorf("split input: %w", err)
		}
		var matches []match
		if len(words) > 0 {
			// A token holds no quote, which the tokenizer splits at.
			expr := `"` + strings.Join(words, `" "`) + `"`
			matches, err = collect(ctx, tx, func(rows *sql.Rows) (m match, err error) {
				err = rows.Scan(&m.doc, &m.store, &m.path)
				return m, err
			}, `
SELECT d.doc, d.store, d.path FROM fts
JOIN documents d ON d.doc = fts.rowid
JOIN stores s ON s.key = d.store
WHERE fts MATCH ? AND d.store IN (SELECT value FROM json_each(?))
ORDER BY `+rank+`, s.name, s.key, d.path`, expr, covered)
			if err != nil {
				return err
			}
		}
		b := binding{Op: "search", Words: words, Stores: stores, Order: orderSum(matches)}
		part, cutPage, err := cut[match, Document](matches, q.Paging, b)
		if err != nil {
			return err
		}
		page = cutPage
		ids := make([]int64, len(part))
		for i, m := range part {
			ids[i] = m.doc
		}
		page.Items, err = documents(ctx, tx, ids)
		return err
	})
	return page, err
}

// match is one result of a search, in rank order.
type match struct {
	doc         int64
	store, path string
}

// orderSum digests which documents matched and in what order. It names them by
// store key and path, since a rebuild renumbers doc.
func orderSum(matches []match) []byte {
	h := sha256.New()
	for _, m := range matches {
		h.Write(fmt.Appendf(nil, "%q %q\n", m.store, m.path))
	}
	return h.Sum(nil)
}

// searchable makes s valid UTF-8, for indexed text and queries alike: FTS5
// folds invalid bytes into tokens that do not split the same way twice.
func searchable(s string) string { return strings.ToValidUTF8(s, " ") }

// tokenise splits input with FTS5's own tokenizer, so a query is never split
// differently from the text it searches. The porter stemmer is left to MATCH,
// which applies it once. The temporary tables go with the rollback.
func tokenise(ctx context.Context, tx *sql.Tx, input string) ([]string, error) {
	_, err := tx.ExecContext(ctx, `
CREATE VIRTUAL TABLE temp.input USING fts5(text, tokenize='unicode61');
CREATE VIRTUAL TABLE temp.input_words USING fts5vocab('temp', 'input', 'instance');`)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO temp.input (text) VALUES (?)`, searchable(input)); err != nil {
		return nil, err
	}
	return collect(ctx, tx, scanOne[string], `SELECT term FROM temp.input_words ORDER BY "offset"`)
}

// ListQuery is a listing of one directory in each covered store.
type ListQuery struct {
	Stores []string
	// Dir is relative to .docstore/ with no trailing slash, and "" for the top.
	Dir string
	// Recursive lists every document under Dir, with no subdirectory entries.
	Recursive bool
	Paging
}

// Entry is one line of a listing: a document, or a subdirectory when Document
// is nil.
type Entry struct {
	Store Store
	// Dir is the subdirectory's path, or "" for a document.
	Dir      string
	Document *Document
}

// listed is an Entry before its document is read.
type listed struct {
	store Store
	dir   string
	doc   int64
}

// List returns the entries of a directory, store by store in name order. A
// store's subdirectories that hold a document at any depth come first, by name,
// then its documents by order key, those without a valid key after those with
// one, ties broken by id and then path. A recursive listing is documents only,
// by directory and then in that order.
func (x *Index) List(ctx context.Context, q ListQuery) (page Page[Entry], err error) {
	defer annotate(&err, "list "+q.Dir)
	err = x.read(ctx, func(tx *sql.Tx) error {
		stores, _, err := coverage(ctx, tx, q.Stores)
		if err != nil {
			return err
		}
		ordered := slices.Clone(stores)
		slices.SortFunc(ordered, func(a, b coveredStore) int {
			return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Key, b.Key))
		})
		var all []listed
		for _, s := range ordered {
			entries, err := listStore(ctx, tx, Store{Key: s.Key, Name: s.Name}, q.Dir, q.Recursive)
			if err != nil {
				return err
			}
			all = append(all, entries...)
		}
		b := binding{Op: "list", Dir: q.Dir, Recursive: q.Recursive, Stores: stores}
		part, cutPage, err := cut[listed, Entry](all, q.Paging, b)
		if err != nil {
			return err
		}
		page = cutPage
		var ids []int64
		for _, l := range part {
			if l.dir == "" {
				ids = append(ids, l.doc)
			}
		}
		docs, err := documents(ctx, tx, ids)
		if err != nil {
			return err
		}
		for _, l := range part {
			e := Entry{Store: l.store, Dir: l.dir}
			if l.dir == "" {
				e.Document, docs = &docs[0], docs[1:]
			}
			page.Items = append(page.Items, e)
		}
		return nil
	})
	return page, err
}

func listStore(ctx context.Context, tx *sql.Tx, store Store, dir string, recursive bool) ([]listed, error) {
	// Directories under dir sort from "dir/" up to "dir0", "0" following "/".
	prefix, under, args := "", `dir <> ''`, []any{}
	if dir != "" {
		prefix, under, args = dir+"/", `(dir >= ? AND dir < ?)`, []any{dir + "/", dir + "0"}
	}
	var out []listed
	if !recursive {
		dirs, err := collect(ctx, tx, scanOne[string],
			`SELECT DISTINCT dir FROM documents WHERE store = ? AND `+under, append([]any{store.Key}, args...)...)
		if err != nil {
			return nil, err
		}
		children := make([]string, len(dirs))
		for i, d := range dirs {
			children[i], _, _ = strings.Cut(d[len(prefix):], "/")
		}
		slices.Sort(children)
		for _, child := range slices.Compact(children) {
			out = append(out, listed{store: store, dir: prefix + child})
		}
	}

	where := `d.dir = ?`
	whereArgs := []any{store.Key, dir}
	if recursive {
		where = `(d.dir = ? OR ` + under + `)`
		whereArgs = append(whereArgs, args...)
	}
	// Ordering "/" below every name byte keeps a directory's subtree together.
	// A missing row leaves the key NULL, which sorts before ''. Coalesce both
	// sides so a missing row ties with a rejected key and id breaks the tie.
	ids, err := collect(ctx, tx, scanOne[int64], `
SELECT d.doc FROM documents d LEFT JOIN rows r ON r.store = d.store AND r.id = d.id
WHERE d.store = ? AND `+where+`
ORDER BY replace(d.dir, '/', char(1)), coalesce(r.order_key, '') = '', coalesce(r.order_key, ''), d.id, d.path`, whereArgs...)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		out = append(out, listed{store: store, doc: id})
	}
	return out, nil
}

// coveredStore is one store a query covers, at the build a cursor is bound to.
type coveredStore struct{ Key, Name, Built string }

// coverage returns the distinct keys, sorted, with what the index holds for
// each, and the keys as a json_each parameter.
func coverage(ctx context.Context, tx *sql.Tx, keys []string) ([]coveredStore, string, error) {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	out := make([]coveredStore, len(keys))
	for i, key := range keys {
		p, err := readPartition(ctx, tx, key)
		if err != nil {
			return nil, "", err
		}
		out[i] = coveredStore{Key: key, Name: p.name, Built: p.built}
	}
	list, err := jsonList(keys)
	return out, list, err
}

// binding is what a cursor is bound to.
type binding struct {
	Op        string
	Words     []string
	Dir       string
	Recursive bool
	Stores    []coveredStore
	// Order is a search's orderSum. A listing's order follows from the builds.
	Order []byte
}

const cursorSumLength = 16

// cursor encodes offset with a sum over it and b, so that neither an altered
// cursor nor one from another query is accepted.
func (b binding) cursor(offset int) (string, error) {
	bound, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	head := binary.AppendUvarint(nil, uint64(offset))
	sum := sha256.Sum256(append(bound, head...))
	return base64.RawURLEncoding.EncodeToString(append(head, sum[:cursorSumLength]...)), nil
}

func (b binding) offset(cursor string, total int) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err == nil {
		if n, size := binary.Uvarint(raw); size > 0 && n <= uint64(total) {
			want, err := b.cursor(int(n))
			if err != nil {
				return 0, err
			}
			if want == cursor {
				return int(n), nil
			}
		}
	}
	return 0, fault.CodeCursorInvalid.New(
		"the cursor is invalid, or the query or the index has changed since it was issued",
		"repeat the query without a cursor")
}

// cut takes p's page of all, returning it with a Page that has every field but
// Items set.
func cut[T, R any](all []T, p Paging, b binding) ([]T, Page[R], error) {
	offset, err := b.offset(p.Cursor, len(all))
	if err != nil {
		return nil, Page[R]{}, err
	}
	page := Page[R]{Offset: offset, Total: len(all)}
	part := all[offset:]
	if p.Limit > 0 && p.Limit < len(part) {
		part = part[:p.Limit]
		if page.Next, err = b.cursor(offset + p.Limit); err != nil {
			return nil, Page[R]{}, err
		}
	}
	return part, page, nil
}
