package docindex

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// Filter says which stores, directories, and documents a listing is of. The zero
// Filter is the top of each store.
//
// Matching ignores case, and no character is a pattern. A document is matched by
// its address, which has no id or extension.
type Filter struct {
	form filterForm
	text string
}

type filterForm int

const (
	formPrefix filterForm = iota
	formText
	formID
)

// PrefixFilter matches the directories and documents of one level whose path
// starts with prefix. The level is the directory that prefix has up to its last
// "/", or the top of the store. A prefix that is empty or ends in "/" names the
// contents of that directory.
func PrefixFilter(prefix string) Filter { return Filter{formPrefix, prefix} }

// TextFilter matches text anywhere in the name of a store or in the path of a
// directory or document, at any depth. For matching, a path starts with "/" and a
// directory's ends in "/" too. The match must include part of the last segment,
// or the "/" after it, so that a directory does not bring in what is below it.
func TextFilter(text string) Filter { return Filter{formText, text} }

// IDFilter matches the documents with exactly the id.
func IDFilter(id string) Filter { return Filter{formID, id} }

// names reports that f names a directory whose contents are listed, rather than
// entries to look for.
func (f Filter) names() bool {
	return f.form == formPrefix && (f.text == "" || strings.HasSuffix(f.text, "/"))
}

// matcher is a Filter ready to compare, with its text folded.
type matcher struct{ Filter }

func (f Filter) matcher() matcher {
	if f.form != formID {
		f.text = strings.ToLower(f.text)
	}
	return matcher{f}
}

func (m matcher) store(names []string) bool {
	return m.form == formText && slices.ContainsFunc(names, func(name string) bool {
		return strings.Contains(strings.ToLower(name), m.text)
	})
}

func (m matcher) dir(path string) bool {
	switch m.form {
	case formPrefix:
		return m.atLevel(path)
	case formText:
		return m.reaches("/" + path + "/")
	case formID:
	}
	return false
}

func (m matcher) document(d leaf) bool {
	switch m.form {
	case formPrefix:
		return m.atLevel(d.address)
	case formText:
		return m.reaches("/" + d.address)
	case formID:
		return d.id != "" && d.id == m.text
	}
	return false
}

func (m matcher) atLevel(path string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(path), m.text)
	return ok && !strings.Contains(rest, "/")
}

// reaches reports whether the text is in path and ends after the start of its last
// segment.
func (m matcher) reaches(path string) bool {
	path = strings.ToLower(path)
	last := strings.LastIndexByte(strings.TrimSuffix(path, "/"), '/') + 1
	at := strings.LastIndex(path, m.text)
	return at >= 0 && at+len(m.text) > last
}

// ListQuery is a listing of what a filter matches in the covered stores.
type ListQuery struct {
	Stores []string
	// Names is the names that the caller knows a store by besides its Store.Name,
	// by key. A text filter matches them too, and a cursor is bound to them.
	Names  map[string][]string
	Filter Filter
	// Tree follows each directory and store of the listing with everything below
	// it, at every depth.
	Tree bool
	Paging
}

// EntryKind is what an Entry is.
type EntryKind int

// The kinds of an Entry.
const (
	EntryStore EntryKind = iota + 1
	EntryDirectory
	EntryDocument
)

// String returns the kind's name, such as "directory".
func (k EntryKind) String() string {
	switch k {
	case EntryStore:
		return "store"
	case EntryDirectory:
		return "directory"
	case EntryDocument:
		return "document"
	}
	return fmt.Sprintf("EntryKind(%d)", int(k))
}

// Entry is one line of a listing.
type Entry struct {
	Kind EntryKind
	// Store is the store that the entry is, or is in.
	Store Store
	// Dir is the path of a directory, and "" for any other entry.
	Dir string
	// Document is nil unless the entry is a document.
	Document *Document
}

// listed is an Entry before its document is read.
type listed struct {
	kind  EntryKind
	store Store
	dir   string
	doc   int64
}

// List returns what the filter matches, or ErrNoMatch. When that is one store or
// one directory, its contents are listed in its place, and what is in them is not
// opened in turn. A filter that names the contents of a directory opens nothing
// below it. Whether there is one match is judged over every covered store.
//
// Entries are in the order of store names, and in each store the store itself
// comes first, then its tree: a directory before what is in it, and in each
// directory the subdirectories by name, then the documents by order key, those
// without a valid key after those with one, ties broken by id and then path. A
// directory exists while it holds a document at any depth.
func (x *Index) List(ctx context.Context, q ListQuery) (page Page[Entry], err error) {
	defer annotate(&err, "list")
	err = x.read(ctx, func(tx *sql.Tx) error {
		stores, _, err := coverage(ctx, tx, q.Stores)
		if err != nil {
			return err
		}
		ordered := slices.Clone(stores)
		slices.SortFunc(ordered, func(a, b Build) int {
			return cmp.Or(strings.Compare(a.Store.Name, b.Store.Name), strings.Compare(a.Store.Key, b.Store.Key))
		})
		sel := selection{matcher: q.Filter.matcher(), tree: q.Tree}
		for _, s := range ordered {
			if s.Commit == "" {
				continue
			}
			top, err := readTree(ctx, tx, s.Store)
			if err != nil {
				return err
			}
			sel.add(top, append([]string{s.Store.Name}, q.Names[s.Store.Key]...))
		}
		b := binding{
			Op: "list", Filter: fmt.Sprintf("%d %q", q.Filter.form, q.Filter.text),
			Tree: q.Tree, Stores: stores, Names: q.Names,
		}
		part, cutPage, err := cut[listed, Entry](sel.entries(), q.Paging, b)
		if err != nil {
			return err
		}
		if sel.matches == 0 && q.Filter != (Filter{}) {
			return ErrNoMatch
		}
		page = cutPage
		page.Items, err = readEntries(ctx, tx, part)
		return err
	})
	return page, err
}

// readEntries reads the documents of a page.
func readEntries(ctx context.Context, tx *sql.Tx, part []listed) ([]Entry, error) {
	var ids []int64
	for _, l := range part {
		if l.kind == EntryDocument {
			ids = append(ids, l.doc)
		}
	}
	docs, err := documents(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, l := range part {
		e := Entry{Kind: l.kind, Store: l.store, Dir: l.dir}
		if l.kind == EntryDocument {
			e.Document, docs = &docs[0], docs[1:]
		}
		out = append(out, e)
	}
	return out, nil
}

// node is a directory of a store, or its top, whose path is "".
type node struct {
	store Store
	path  string
	// dirs is by name, and docs in the order they are listed.
	dirs []*node
	docs []leaf
}

// leaf is a document.
type leaf struct {
	doc     int64
	address string
	id      string
}

// readTree returns the top of a store, with every directory that holds a document
// at any depth.
func readTree(ctx context.Context, tx *sql.Tx, store Store) (*node, error) {
	type row struct {
		dir string
		leaf
	}
	// Coalesce both sides so that a missing row ties with a rejected key and id
	// breaks the tie.
	rows, err := collect(ctx, tx, func(rows *sql.Rows) (r row, err error) {
		err = rows.Scan(&r.dir, &r.doc, &r.address, &r.id)
		return r, err
	}, `
SELECT d.dir, d.doc, d.address, d.id FROM documents d LEFT JOIN rows r ON r.store = d.store AND r.id = d.id
WHERE d.store = ?
ORDER BY coalesce(r.order_key, '') = '', coalesce(r.order_key, ''), d.id, d.path`, store.Key)
	if err != nil {
		return nil, err
	}
	top := &node{store: store}
	nodes := map[string]*node{"": top}
	var at func(dir string) *node
	at = func(dir string) *node {
		if n, ok := nodes[dir]; ok {
			return n
		}
		n := &node{store: store, path: dir}
		nodes[dir] = n
		parent := at(dir[:max(strings.LastIndexByte(dir, '/'), 0)])
		parent.dirs = append(parent.dirs, n)
		return n
	}
	for _, r := range rows {
		n := at(r.dir)
		n.docs = append(n.docs, r.leaf)
	}
	for _, n := range nodes {
		slices.SortFunc(n.dirs, func(a, b *node) int { return strings.Compare(a.path, b.path) })
	}
	return top, nil
}

func (n *node) entry() listed {
	if n.path == "" {
		return listed{kind: EntryStore, store: n.store}
	}
	return listed{kind: EntryDirectory, store: n.store, dir: n.path}
}

func (n *node) document(d leaf) listed {
	return listed{kind: EntryDocument, store: n.store, doc: d.doc}
}

// contents is what is in n, and with deep everything below that.
func (n *node) contents(deep bool) []listed {
	var out []listed
	for _, d := range n.dirs {
		out = append(out, d.entry())
		if deep {
			out = append(out, d.contents(true)...)
		}
	}
	for _, d := range n.docs {
		out = append(out, n.document(d))
	}
	return out
}

// selection gathers what a filter matches, store by store.
type selection struct {
	matcher
	tree    bool
	found   []listed
	matches int
	// last is the last store or directory matched.
	last *node
}

func (s *selection) add(top *node, names []string) {
	hit := s.store(names)
	if hit {
		s.hit(top)
	}
	s.walk(top, hit && s.tree)
}

func (s *selection) hit(n *node) {
	s.matches++
	s.last = n
	s.found = append(s.found, n.entry())
}

// walk adds what is matched below n, and all of it when n is followed.
func (s *selection) walk(n *node, followed bool) {
	for _, d := range n.dirs {
		hit := s.dir(d.path)
		switch {
		case hit:
			s.hit(d)
		case followed:
			s.found = append(s.found, d.entry())
		}
		s.walk(d, followed || hit && s.tree)
	}
	for _, d := range n.docs {
		hit := s.document(d)
		if hit {
			s.matches++
		}
		if hit || followed {
			s.found = append(s.found, n.document(d))
		}
	}
}

// entries is the whole listing.
func (s *selection) entries() []listed {
	if s.matches == 1 && s.last != nil && !s.names() {
		return s.last.contents(s.tree)
	}
	return s.found
}
