package docstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docindex"
)

// ListRequest is a listing of what a filter matches.
type ListRequest struct {
	// Filter is the text as the user typed it. Matching ignores case, and no
	// character is a pattern.
	//
	// Empty is the top of every registered store of the tool's own kind.
	//
	// With a colon it is <store>:<prefix>, the directories and documents of one
	// level whose path starts with the prefix. The store is its exact name or alias,
	// and one of another kind is WRONG_KIND. The level is the directory that the
	// prefix has up to its last "/", or the top of the store, so that <store>:<dir>/
	// is the contents of that directory. An exact name has no priority over a longer
	// one that starts with it.
	//
	// Without a colon, one with the shape of an id is first looked up as the id of a
	// document, in the stores of every kind: a document of another kind is
	// WRONG_KIND, and one that a checkout here is creating is NOT_FOUND with the path
	// of that checkout. Names are searched only when nothing has the id. An alias of
	// a document is never looked up.
	//
	// Any other is text, found anywhere in the names and aliases of the stores of the
	// tool's own kind, and at any depth in the paths of their directories and
	// documents, as docindex.TextFilter matches them.
	Filter string
	// Tree follows each directory and store of the listing with everything below it.
	Tree bool
	Paging
}

// EntryKind is what an Entry is.
type EntryKind = docindex.EntryKind

// The kinds of an Entry.
const (
	EntryStore     = docindex.EntryStore
	EntryDirectory = docindex.EntryDirectory
	EntryDocument  = docindex.EntryDocument
)

// Entry is one line of a listing.
type Entry struct {
	Kind EntryKind
	// Store is the store that the entry is, or is in.
	Store Store
	// Dir is the path of a directory, and "" for any other entry.
	Dir string
	// Address is the canonical address of the entry, which for a store is that of
	// its top, or zero for a path that has none.
	Address docaddress.Address
	// Document is nil unless the entry is a document.
	Document *Document
}

// List returns the stores, directories, and documents that a filter matches, in
// the order of docindex.Index.List. When the only match is a store or a directory,
// its contents are listed in its place, one level.
//
// A filter that matches nothing is NOT_FOUND, never an empty page, so that a
// mistyped name is not taken for an empty directory. Only a listing of stores that
// hold no document is empty.
//
// A filter that names no store leaves out a store that cannot be read, with a
// notice, when another has a match. When none has, the error is that of the store,
// since the name may be in it.
func (s *Stores) List(ctx context.Context, req ListRequest) (Page[Entry], error) {
	f, err := s.parseFilter(req.Filter)
	if err != nil {
		return Page[Entry]{}, err
	}
	rd := newReading()
	var page Page[Entry]
	err = s.withIndex(ctx, rd, f.cover, func(ses *session) error {
		return ses.still(ctx, func() error {
			found, err := ses.list(ctx, f, req)
			if err == nil {
				page = convert(found, ses.entry)
			}
			return err
		})
	})
	return paged(page, rd, err)
}

// filter is a parsed ListRequest.Filter.
type filter struct {
	form  filterForm
	cover coverage
	// text is what is matched: for a prefix, what follows the colon.
	text string
}

type filterForm int

const (
	filterTop filterForm = iota
	filterPrefix
	// filterID has the shape of an id, and is text when nothing has the id.
	filterID
	filterText
)

func (s *Stores) parseFilter(text string) (filter, error) {
	f := filter{form: filterText, text: text, cover: coverage{pick: s.pick(), rule: kindOwn, apart: true}}
	switch kind := docaddress.Classify(text); {
	case text == "":
		f.form = filterTop
	case strings.Contains(text, ":"):
		addr, slash, err := s.parsePrefix(text)
		if err != nil {
			return filter{}, err
		}
		f.cover = coverage{pick: s.pick(addr.Store()), rule: kindNamed}
		f.form, f.text = filterPrefix, addr.Path()+slash
	case kind == docaddress.KindFilesystem && !strings.HasPrefix(text, "/"):
		return filter{}, s.errFilesystem(text)
	case kind == docaddress.KindID:
		f.form, f.cover.rule = filterID, kindRead
	}
	return f, nil
}

// parsePrefix parses <store>:<prefix>, and returns apart the one "/" that a prefix
// can end in and an address cannot.
func (s *Stores) parsePrefix(text string) (addr docaddress.Address, slash string, err error) {
	if trimmed, ok := strings.CutSuffix(text, "/"); ok && !strings.HasSuffix(trimmed, "/") && !strings.HasSuffix(trimmed, ":") {
		text, slash = trimmed, "/"
	}
	addr, err = s.parseAddress(text)
	return addr, slash, err
}

// list returns what f matches at the commits the session reads.
func (ses *session) list(ctx context.Context, f filter, req ListRequest) (docindex.Page[docindex.Entry], error) {
	none := docindex.Page[docindex.Entry]{}
	ses.partial = false
	by := docindex.TextFilter(f.text)
	switch f.form {
	case filterText:
	case filterTop:
		by = docindex.Filter{}
	case filterPrefix:
		by = docindex.PrefixFilter(f.text)
	case filterID:
		found, err := ses.hasID(ctx, f.text)
		if err != nil {
			return none, err
		}
		if found {
			by = docindex.IDFilter(f.text)
		}
	}
	if err := ses.answerPartly(); err != nil {
		return none, err
	}
	// The lookup of an id covers stores of other kinds, whose names are not matched.
	keys := ses.keysOf(true)
	names := map[string][]string{}
	for _, key := range keys {
		st := ses.reg.byKey(key)
		names[key] = []string{st.AddressName}
		if st.Alias != "" {
			names[key] = append(names[key], st.Alias)
		}
	}
	found, err := ses.index.List(ctx, docindex.ListQuery{Stores: keys, Names: names, Filter: by, Tree: req.Tree, Paging: req.Paging})
	if !errors.Is(err, docindex.ErrNoMatch) {
		return found, err
	}
	if err := ses.apartErr(); err != nil {
		ses.partial = false
		return none, err
	}
	if f.form == filterPrefix {
		return none, ses.noPrefix(ctx, ses.covered[0], f.text)
	}
	return none, ses.noText(f)
}

// hasID reports whether a document of the tool's own kind has the id. One of
// another kind is WRONG_KIND, and one never checked in is NOT_FOUND.
func (ses *session) hasID(ctx context.Context, id string) (bool, error) {
	q := query{Input: Input{Text: id}, kind: docaddress.KindID, idOnly: true}
	found, fresh, err := ses.exact(ctx, q, ses.keysOf(true))
	switch {
	case err != nil:
		return false, err
	case fresh:
		live, err := ses.stores.liveCheckout(found[0])
		if err != nil {
			return false, err
		}
		return false, ses.stores.errNeverCheckedIn(id, live)
	case len(found) > 0:
		return true, nil
	}
	return false, ses.refuseOther(ctx, q)
}

func (ses *session) entry(e docindex.Entry) Entry {
	if e.Kind == EntryDocument {
		d := ses.document(*e.Document)
		return Entry{Kind: e.Kind, Store: d.Store, Address: d.Address, Document: &d}
	}
	st := ses.reg.byKey(e.Store.Key)
	return Entry{Kind: e.Kind, Store: st, Dir: e.Dir, Address: address(st, e.Dir)}
}

// noText is the NOT_FOUND of a filter that names no store.
func (ses *session) noText(f filter) error {
	message := fmt.Sprintf("no store, directory, or document has a name that contains %q", f.text)
	if f.form == filterID {
		message = fmt.Sprintf("no document has the id %q, and no store, directory, or document has a name that contains it", f.text)
	}
	return fault.CodeNotFound.New(message, ses.orSync(ses.stores.settings.Vocabulary.contentFix(), ses.covered...))
}

// noPrefix is the NOT_FOUND of a prefix in st, which says the one level that was
// looked at.
func (ses *session) noPrefix(ctx context.Context, st Store, prefix string) error {
	docs, err := ses.index.Candidates(ctx, []string{st.Key})
	if err != nil {
		return err
	}
	vocabulary := ses.stores.settings.Vocabulary
	level, name := "", prefix
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		level, name = prefix[:i], prefix[i+1:]
	}
	// existing returns the directory as it is spelled in the store.
	existing := func(dir string) (string, bool) {
		want := strings.ToLower(dir) + "/"
		for _, c := range docs {
			for i := range len(c.Address) {
				if c.Address[i] == '/' && strings.ToLower(c.Address[:i+1]) == want {
					return c.Address[:i], true
				}
			}
		}
		return "", dir == ""
	}
	label := func(dir string) string {
		if dir == "" {
			return address(st, "").String()
		}
		return address(st, dir).String() + "/"
	}
	nearest, exists := existing(level)
	if !exists && name == "" {
		for _, c := range docs {
			if strings.EqualFold(c.Address, level) {
				document := address(st, c.Address).String()
				return fault.CodeNotFound.New(document+" is a document, not a directory", vocabulary.readFix(document))
			}
		}
	}
	message := fmt.Sprintf("no name in %s starts with %q", label(nearest), name)
	switch {
	case !exists:
		message = fmt.Sprintf("no directory %s exists", label(level))
	case level == "":
		message = fmt.Sprintf("no name at the top of %s starts with %q", st.AddressName, name)
	}
	for up := level; !exists; {
		up = up[:max(strings.LastIndexByte(up, '/'), 0)]
		nearest, exists = existing(up)
	}
	fix := vocabulary.listFix(label(nearest))
	last := name
	if name == "" {
		last = level[strings.LastIndexByte(level, '/')+1:] + "/"
	}
	if readsAsText(last) {
		fix += ", or " + vocabulary.anywhereFix(last)
	}
	return fault.CodeNotFound.New(message, ses.orSync(fix, st))
}

// readsAsText reports whether the last segment of a prefix means the same name as
// a filter of its own, and not an address, a path on this machine, or a flag.
func readsAsText(segment string) bool {
	kind := docaddress.Classify(segment)
	return kind != docaddress.KindAddress && kind != docaddress.KindFilesystem && !strings.HasPrefix(segment, "-")
}
