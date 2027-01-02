package docindex

import (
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

// coverage returns the build of each distinct key, sorted by key, to which a
// cursor is bound, and the keys as a json_each parameter.
func coverage(ctx context.Context, tx *sql.Tx, keys []string) ([]Build, string, error) {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	out := make([]Build, len(keys))
	for i, key := range keys {
		b, err := readBuild(ctx, tx, key)
		if err != nil {
			return nil, "", err
		}
		b.Store.Key = key
		out[i] = b
	}
	list, err := jsonList(keys)
	return out, list, err
}

// binding is what a cursor is bound to.
type binding struct {
	Op     string
	Words  []string
	Filter string
	Tree   bool
	Stores []Build
	// Names is a listing's ListQuery.Names.
	Names map[string][]string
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
