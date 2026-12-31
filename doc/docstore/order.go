package docstore

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/orderkey"
)

// Rank is a position among the documents of one directory.
type Rank int

// The ranks. Documents with equal order keys are listed by id, and Before and
// After pass the whole group that shares the target's key.
const (
	RankFirst Rank = iota + 1
	RankLast
	RankBefore
	RankAfter
)

// Place is where in its directory a document is listed.
type Place struct {
	Rank Rank
	// Target is the document that RankBefore and RankAfter are relative to, as
	// an exact address, id, or alias. It must be in the same directory.
	Target Input
}

// Order changes where the document that in names is listed in its directory. No
// other document's metadata changes. It is staged or committed as MetaSet is.
func (s *Stores) Order(ctx context.Context, in Input, p Place) (Written, error) {
	return s.writeRow(ctx, in, rowWrite{
		action: "order",
		prepare: func(ctx context.Context, rd *reading, _ Document, _ docformat.Schema, _ docformat.Row) (rowEdit, error) {
			r, err := s.resolvePlace(ctx, rd, p)
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context, at site, d placed, row docformat.Row) error {
				return s.setOrder(ctx, at, d, r, row)
			}, nil
		},
		reads: func(at site, d placed) ([]treeFile, error) {
			rows, err := at.tree.rowsIn(at.cfg.Kind.Extension, d.dir, d.id)
			return slices.Collect(maps.Values(rows)), err
		},
	})
}

// resolvedPlace is a Place whose target was found.
type resolvedPlace struct {
	rank   Rank
	target Document
}

// resolvePlace finds the target of p.
func (s *Stores) resolvePlace(ctx context.Context, rd *reading, p Place) (resolvedPlace, error) {
	switch p.Rank {
	case RankFirst, RankLast:
		return resolvedPlace{rank: p.Rank}, nil
	case RankBefore, RankAfter:
		target, err := s.reference(ctx, rd, p.Target, AcceptExact)
		return resolvedPlace{rank: p.Rank, target: target}, err
	}
	return resolvedPlace{}, fmt.Errorf("docstore: unknown rank %d", p.Rank)
}

// setOrder gives row the order key that lists d at p. A key that already does is
// kept.
func (s *Stores) setOrder(ctx context.Context, at site, d placed, p resolvedPlace, row docformat.Row) error {
	keys, err := s.repo(at.st).orderKeys(ctx, at.tree, at.cfg.Kind.Extension, d.dir, d.id)
	if err != nil {
		return err
	}
	current, _ := row[docformat.FieldOrder].Text()
	var key string
	switch p.rank {
	case RankFirst:
		key, err = keys.between("", keys.next(""), current)
	case RankLast:
		key, err = keys.last(current)
	case RankBefore, RankAfter:
		target, targetErr := s.targetKey(at, d, p.target, keys)
		if targetErr != nil {
			return targetErr
		}
		if p.rank == RankBefore {
			key, err = keys.between(keys.previous(target), target, current)
		} else {
			key, err = keys.between(target, keys.next(target), current)
		}
	}
	if err != nil {
		return err
	}
	row[docformat.FieldOrder] = docformat.StringValue(key)
	return nil
}

// targetKey is the order key of target, which must be beside d.
func (s *Stores) targetKey(at site, d placed, target Document, keys orderKeys) (string, error) {
	label := documentLabel(target)
	if target.Store.Key == at.st.Key && target.ID == d.id {
		return "", invalidArgument(fmt.Sprintf("%s cannot be ordered beside itself", label), "name another document of its directory")
	}
	if target.Store.Key == at.st.Key {
		file, held := at.tree.document(at.cfg.Kind.Extension, target.ID, target.Path)
		if !held {
			return "", fault.CodeNotFound.New(fmt.Sprintf("%s was deleted while the command ran", label), s.settings.Vocabulary.findFix())
		}
		target.Path = file.path
	}
	if target.Store.Key != at.st.Key || storeDir(target.Path) != d.dir {
		return "", invalidArgument(fmt.Sprintf("%s is in another directory", label),
			"name a document of the directory "+dirLabel(at.st, d.dir))
	}
	key, ok := keys[target.ID]
	if !ok {
		return "", invalidArgument(fmt.Sprintf("%s has no valid order key", label),
			command(s.settings.Vocabulary.Order, "order "+label, arg(label))+" first, to give it one")
	}
	return key, nil
}

func dirLabel(st Store, dir string) string { return st.AddressName + ":" + dir }

// orderKeys is the valid order keys of a directory's documents, by id.
type orderKeys map[string]string

// orderKeys reads the keys of the documents in dir, "" for the top, but for the
// one with the id except. A row that does not decode has none.
func (r repo) orderKeys(ctx context.Context, t tree, ext docformat.Extension, dir, except string) (orderKeys, error) {
	rows, err := t.rowsIn(ext, dir, except)
	if err != nil {
		return nil, err
	}
	contents, err := r.contents(ctx, rows)
	if err != nil {
		return nil, err
	}
	keys := orderKeys{}
	for id, src := range contents {
		row, err := docformat.DecodeRow(src)
		if err != nil {
			continue
		}
		if key, ok := row[docformat.FieldOrder].Text(); ok && orderkey.Valid(key) {
			keys[id] = key
		}
	}
	return keys, nil
}

// rowsIn returns the rows of the documents in dir, which have the extension ext,
// by id, but for the one with the id except.
func (t tree) rowsIn(ext docformat.Extension, dir, except string) (fileSet, error) {
	rows := fileSet{}
	for p := range t {
		c := ext.Classify(p)
		if c.Class != docformat.ClassDocument || storeDir(p) != dir || c.ID == except {
			continue
		}
		file, err := docformat.RowPath(c.ID)
		if err != nil {
			return nil, fmt.Errorf("docstore: %w", err)
		}
		if f, ok := t[file]; ok {
			rows[c.ID] = f
		}
	}
	return rows, nil
}

// next is the least key greater than key, or "".
func (k orderKeys) next(key string) string {
	found := ""
	for _, other := range k {
		if other > key && (found == "" || other < found) {
			found = other
		}
	}
	return found
}

// previous is the greatest key less than key, or "".
func (k orderKeys) previous(key string) string {
	found := ""
	for _, other := range k {
		if other < key {
			found = max(found, other)
		}
	}
	return found
}

// last returns a key after every other.
func (k orderKeys) last(current string) (string, error) {
	last := ""
	for _, key := range k {
		last = max(last, key)
	}
	return k.between(last, "", current)
}

// between returns current when it is a key between the bounds, and otherwise a
// new one. An empty bound is open.
func (k orderKeys) between(left, right, current string) (string, error) {
	fits := func(key string) bool { return key > left && (right == "" || key < right) }
	if orderkey.Valid(current) && fits(current) {
		return current, nil
	}
	from := left
	// The one valid key that cannot bound another sorts before every new one.
	if from == orderkey.SmallestInteger {
		from = ""
	}
	key, err := orderkey.KeyBetween(from, right)
	if err == nil && !fits(key) {
		err = orderkey.ErrExhausted
	}
	if err != nil {
		return "", fault.CodeConflict.New(fmt.Sprintf("no order key is left between %q and %q", left, right),
			"order the document somewhere else in the directory, or order its neighbours again first").WithCause(err)
	}
	return key, nil
}

// storeDir is the directory of a file as policies name it, "" for the top.
func storeDir(file string) string {
	if dir := path.Dir(file); dir != "." {
		return dir
	}
	return ""
}

// AddAliases adds earlier identifiers to the document that in names, by which it
// then resolves in every command. It is for migration tooling, and is staged or
// committed as MetaSet is.
//
// An alias that already names another document is CONFLICT: its id, or an alias
// that it has committed or that its live checkout on this machine has staged.
// Every registered store must be readable to tell.
// Two machines, or two commands that run at once, can still add the same alias,
// which is then AMBIGUOUS.
func (s *Stores) AddAliases(ctx context.Context, in Input, aliases ...string) (Written, error) {
	return s.writeRow(ctx, in, rowWrite{
		action: "alias",
		prepare: func(ctx context.Context, rd *reading, doc Document, _ docformat.Schema, row docformat.Row) (rowEdit, error) {
			if len(aliases) == 0 {
				return nil, invalidArgument("no alias is given", "give at least one alias")
			}
			for _, alias := range aliases {
				if err := checkDocumentAlias(alias); err != nil {
					return nil, err
				}
			}
			held := row[docformat.FieldAliases].Items()
			added := slices.DeleteFunc(slices.Clone(aliases), func(alias string) bool {
				return slices.ContainsFunc(held, docformat.StringValue(alias).Equal)
			})
			if err := s.checkAliasesFree(ctx, rd, doc, added); err != nil {
				return nil, err
			}
			return addItems(docformat.FieldAliases, aliases), nil
		},
	})
}

// checkAliasesFree is CONFLICT when one of the aliases names another document
// than doc, or will once a live checkout on this machine is checked in. The
// caller holds no lock.
func (s *Stores) checkAliasesFree(ctx context.Context, rd *reading, doc Document, aliases []string) error {
	if len(aliases) == 0 {
		return nil
	}
	var stores []Store
	kinds := map[string]docformat.StoreKind{}
	err := s.withIndex(ctx, rd, coverage{pick: s.pick(), rule: kindRead}, func(ses *session) error {
		stores = ses.covered
		maps.Copy(kinds, ses.kinds)
		for _, alias := range aliases {
			named, err := ses.namedBy(ctx, alias)
			if err != nil {
				return err
			}
			var others []string
			for _, d := range named {
				if label := documentLabel(d); (d.Store.Key != doc.Store.Key || d.ID != doc.ID) && !slices.Contains(others, label) {
					others = append(others, label)
				}
			}
			if len(others) > 0 {
				return fault.CodeConflict.New(fmt.Sprintf("%q already names %s", alias, strings.Join(others, ", ")), "use another alias")
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, st := range stores {
		if err := s.checkAliasesUnstaged(ctx, st, kinds[st.Key], doc, aliases); err != nil {
			return err
		}
	}
	return nil
}

// namedBy returns every document that text names as an id or an alias.
func (ses *session) namedBy(ctx context.Context, text string) ([]Document, error) {
	found, err := ses.documents(ses.index.ByAlias(ctx, ses.keys(), text))
	if err != nil || !docaddress.IsID(text) {
		return found, err
	}
	byID, err := ses.documents(ses.index.ByID(ctx, ses.keys(), text))
	if err != nil {
		return nil, err
	}
	fresh, err := ses.newDocument(ses.keys(), text)
	if err != nil {
		return nil, err
	}
	if fresh != nil {
		byID = append(byID, *fresh)
	}
	return append(byID, found...), nil
}

// checkAliasesUnstaged is CONFLICT when the live checkout of another document of
// st, of kind, than doc would add one of the aliases.
func (s *Stores) checkAliasesUnstaged(ctx context.Context, st Store, kind docformat.StoreKind, doc Document, aliases []string) error {
	type holder struct {
		rec   record
		alias string
	}
	var holders []holder
	err := s.withStore(ctx, st, func() error {
		recs, err := s.records(st.Key)
		if err != nil {
			return err
		}
		for _, rec := range recs {
			if rec.StagedRow == "" || (st.Key == doc.Store.Key && rec.ID == doc.ID) {
				continue
			}
			claimant, err := s.claimant(st.Key, rec.ID)
			if err != nil {
				return err
			}
			if claimant == nil || claimant.name() != rec.name() {
				continue
			}
			// The staged row is a whole row, so it also lists what it does not add.
			base, row, err := s.stagedRows(ctx, st, rec)
			if err != nil {
				return err
			}
			for _, item := range itemsBeyond(row[docformat.FieldAliases], base[docformat.FieldAliases]) {
				if alias, _ := item.Text(); slices.Contains(aliases, alias) {
					holders = append(holders, holder{rec, alias})
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The host is asked only now, as no lock is held across a round trip.
	for _, h := range holders {
		live, err := s.stillLive(ctx, st, h.rec)
		if err != nil {
			return err
		}
		if !live {
			continue
		}
		v, file := s.settings.Vocabulary, s.live(st, h.rec).Path
		settle := command(v.Checkin, "check it in", arg(file)) + " or " + command(v.Discard, "discard it", arg(file))
		if s.foreign(kind) {
			settle = "end it with " + v.toolFor(kind.Name)
		}
		return fault.CodeConflict.New(fmt.Sprintf("%q is staged as an alias of %s, in its checkout on this machine", h.alias, subjectLabel(st, h.rec)),
			"use another alias, or settle that checkout first: "+settle).
			WithDetails([2]string{"checkout_path", file})
	}
	return nil
}

// checkDocumentAlias refuses an alias that no input could ever name the document by.
func checkDocumentAlias(alias string) error {
	fix := "give an identifier such as abc-1234"
	if strings.TrimSpace(alias) == "" {
		return CodeInvalidValue.New("the alias is empty", fix)
	}
	if err := checkValues(docformat.Schema{}, docformat.FieldAliases, docformat.StringListValue(alias), fix); err != nil {
		return err
	}
	if !resolvable(alias) {
		return CodeInvalidValue.New(fmt.Sprintf("the alias %q would read as an address or a path on this machine", alias), fix)
	}
	return nil
}
