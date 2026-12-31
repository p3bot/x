package docstore

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
)

// Moved is the result of a Move. Written is the document at its new address once
// the move is committed, and at its old one before.
type Moved struct {
	Written
	From DocumentRef
}

// Move gives the document that in names, by its exact address, id, or alias, the
// new address to, in the same store. Another name alone renames its file. Another
// directory also takes its attachments there, and lists the document last, or at
// place when that is not nil. It is one commit, and its id never changes.
//
// What other writers changed in the document meanwhile moves with it, but when
// one of them moved it the error is CONFLICT. A document with a live checkout on
// this machine is CHECKED_OUT.
func (s *Stores) Move(ctx context.Context, in Input, to string, place *Place) (Moved, error) {
	rd := newReading()
	dest, err := s.resolveNew(ctx, rd, to)
	if err != nil {
		return wrote(Moved{Written: Written{Notices: rd.notices}}, err)
	}
	tgt, err := s.target(ctx, rd, in)
	var out Moved
	if tgt.found() {
		out = Moved{Written: tgt.written(), From: tgt.doc.ref()}
		if err == nil {
			err = s.move(ctx, rd, tgt, dest, place, &out)
		}
	}
	out.Notices = rd.notices
	return wrote(out, err)
}

func (s *Stores) move(ctx context.Context, rd *reading, tgt target, dest Resolution, place *Place, out *Moved) error {
	doc := tgt.doc
	st, label := doc.Store, documentLabel(doc)
	if dest.Store.Key != st.Key {
		return invalidArgument(fmt.Sprintf("%s is in another store than %s", dest.Address, label),
			"give an address in the store "+st.AddressName+"; a document cannot move between stores yet")
	}
	if err := s.refuseLive(ctx, tgt); err != nil {
		return err
	}
	order := resolvedPlace{rank: RankLast}
	if place != nil {
		var err error
		if order, err = s.resolvePlace(ctx, rd, *place); err != nil {
			return err
		}
	}
	name, err := dest.Kind.Extension.DocumentFilename(doc.ID, path.Base(dest.Address.Path()))
	if err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	file := path.Join(path.Dir(dest.Address.Path()), name)
	dir := storeDir(file)
	moves := dir != storeDir(doc.Path)
	// Only a new place reads rows: the document's own, and those it is placed
	// among. The files moved are moved as they are, by blob.
	reads := func(at site) ([]treeFile, error) {
		if !moves && place == nil {
			return nil, nil
		}
		files, err := at.tree.row(doc.ID)
		if err != nil {
			return nil, err
		}
		rows, err := at.tree.rowsIn(at.cfg.Kind.Extension, dir, doc.ID)
		return slices.AppendSeq(files, maps.Values(rows)), err
	}

	plan := func(ctx context.Context, at site) (writePlan, error) {
		now, err := s.unmovedFiles(at.tree, doc)
		if err != nil {
			return writePlan{}, err
		}
		from, err := s.writable(at.cfg, doc.Path, label)
		if err != nil {
			return writePlan{}, err
		}
		into, err := s.writable(at.cfg, file, dest.Address.String())
		if err != nil {
			return writePlan{}, err
		}
		p := writePlan{
			exclusive: from == docformat.PolicyExclusive || into == docformat.PolicyExclusive,
			message:   "move " + portable(st, doc.Path) + " " + portable(st, file),
		}
		if err := s.checkName(st, at.tree, file, record{Kind: kindDocument, ID: doc.ID}, s.moveNameFix); err != nil {
			return writePlan{}, err
		}
		if file != doc.Path {
			p.changes = relocate(now[bodyKey], file)
		}
		for _, key := range sortedKeys(now) {
			att, dest := now[key], path.Join(path.Dir(file), key)
			if key == bodyKey || !moves || att.path == dest {
				continue
			}
			if other, taken := at.tree[dest]; taken && other.blob != att.blob {
				return writePlan{}, fault.CodeConflict.New(fmt.Sprintf("the destination already holds a different file as %s", dest),
					"ask the user to remove one of the two files from the store's repository with git")
			}
			p.changes = append(p.changes, relocate(att, dest)...)
		}
		if !moves && place == nil {
			return p, nil
		}
		if err := s.rowInPlace(st, at.tree, doc.ID, label, "run the command again"); err != nil {
			return writePlan{}, err
		}
		row, err := s.readRow(ctx, st, at.tree, doc.ID)
		if err != nil {
			return writePlan{}, err
		}
		next := maps.Clone(row)
		if moves {
			// A key of the old directory says nothing about a place in the new one.
			delete(next, docformat.FieldOrder)
		}
		if err := s.setOrder(ctx, at, placed{id: doc.ID, dir: dir}, order, next); err != nil {
			return writePlan{}, err
		}
		if !moves && len(changedFields(row, next)) == 0 {
			return p, nil
		}
		write, err := s.oneShotRow(doc.ID, label, next, at.cfg.Schema)
		p.changes = append(p.changes, write)
		return p, err
	}
	err = s.oneShot(ctx, rd, tgt, shotPlan{reads: reads, plan: plan}, &out.Written)
	if out.Commit != "" {
		out.Address = dest.Address
	}
	return err
}

// relocate moves a file as it is.
func relocate(f treeFile, to string) []change {
	return []change{{path: f.path, remove: true}, {path: to, mode: f.mode, blob: f.blob}}
}

func (s *Stores) moveNameFix(address, _ string) string {
	return command(s.settings.Vocabulary.Get, "read "+address, arg(address)) + " to see what it is, then choose another name"
}

// refuseLive refuses a move or a delete of a document that has a live checkout or
// no committed row.
func (s *Stores) refuseLive(ctx context.Context, tgt target) error {
	switch {
	case tgt.live != nil:
		return s.errLive(tgt)
	case tgt.isNew || tgt.doc.ID == "":
		return s.errUnregistered(ctx, tgt.doc, tgt.isNew)
	}
	return nil
}

// unmovedFiles returns the files of doc as the tree holds them, or an error when
// it is no longer where it was found.
func (s *Stores) unmovedFiles(t tree, doc Document) (fileSet, error) {
	now := t.files(record{Kind: kindDocument, ID: doc.ID, Path: doc.Path})
	body, held := now[bodyKey]
	switch {
	case !held:
		return nil, s.errGone(documentLabel(doc))
	case body.path != doc.Path:
		return nil, s.errChangedMeanwhile(doc, "another writer moved it to "+fileAddress(doc.Store, body.path).String())
	}
	return now, nil
}

func (s *Stores) errChangedMeanwhile(doc Document, how string) error {
	label := documentLabel(doc)
	return fault.CodeConflict.New(fmt.Sprintf("%s changed while the command ran, so nothing was committed: %s", label, how),
		command(s.settings.Vocabulary.Get, "read the document", arg(doc.ID))+" as it is now, then run the command again if it still applies")
}

// Deleted is the result of a Delete.
type Deleted struct {
	Written
	// ReferencedBy is the documents, of every registered store, whose relations
	// still name the deleted one.
	ReferencedBy []DocumentRef
	// BackLinksErr is why ReferencedBy may lack documents of some stores, which it
	// names. Once the delete is committed, nil means that the list is complete.
	BackLinksErr error
}

// Delete removes the document that in names, by its exact address, id, or alias,
// with its attachments and its metadata, in one commit. Only the store's history
// then holds it. When another writer changed any of these since the document was
// found, nothing is deleted and the error is CONFLICT. A document with a live
// checkout on this machine is CHECKED_OUT.
func (s *Stores) Delete(ctx context.Context, in Input) (Deleted, error) {
	rd := newReading()
	tgt, err := s.target(ctx, rd, in)
	var out Deleted
	if tgt.found() {
		out.Written = tgt.written()
		if err == nil {
			err = s.delete(ctx, rd, tgt, &out)
		}
	}
	out.Notices = rd.notices
	return wrote(out, err)
}

func (s *Stores) delete(ctx context.Context, rd *reading, tgt target, out *Deleted) error {
	if err := s.refuseLive(ctx, tgt); err != nil {
		return err
	}
	doc := tgt.doc
	st := doc.Store
	var was tree
	if err := s.withStore(ctx, st, func() (err error) {
		was, err = s.repo(st).tree(ctx, tgt.head)
		return err
	}); err != nil {
		return err
	}
	found, err := was.owned(doc)
	if err != nil {
		return err
	}
	plan := func(_ context.Context, at site) (writePlan, error) {
		if _, err := s.unmovedFiles(at.tree, doc); err != nil {
			return writePlan{}, err
		}
		policy, err := s.writable(at.cfg, doc.Path, documentLabel(doc))
		if err != nil {
			return writePlan{}, err
		}
		now, err := at.tree.owned(doc)
		if err != nil {
			return writePlan{}, err
		}
		// The document was found where its store then was, which it may since have
		// been moved from whole.
		if !maps.EqualFunc(found, now, func(a, b treeFile) bool { return a.same(b) && a.mode == b.mode }) {
			return writePlan{}, s.errChangedMeanwhile(doc, "another writer changed its content, attachments, or metadata")
		}
		p := writePlan{exclusive: policy == docformat.PolicyExclusive, message: "delete " + portable(st, doc.Path)}
		for _, file := range sortedKeys(now) {
			p.changes = append(p.changes, change{path: file, remove: true})
		}
		return p, nil
	}
	unclean := s.oneShot(ctx, rd, tgt, shotPlan{plan: plan}, &out.Written)
	if out.Commit == "" {
		return unclean
	}

	// The documents that name the deleted one are reported even when its own
	// clone or index could not follow the delete.
	ctx, cancel := detached(ctx)
	defer cancel()
	links, err := s.links(ctx, rd, doc.ID, nil)
	out.BackLinksErr = err
	seen := map[DocumentRef]bool{}
	for _, l := range links.back {
		for _, ref := range l.Documents {
			if !seen[ref] {
				seen[ref] = true
				out.ReferencedBy = append(out.ReferencedBy, ref)
			}
		}
	}
	return unclean
}

// owned returns the files that a delete of doc removes: its body, and its row and
// attachments wherever they are filed. A copy made outside docstore can share its
// id, and then keeps those.
func (t tree) owned(doc Document) (tree, error) {
	row, err := docformat.RowPath(doc.ID)
	if err != nil {
		return nil, fmt.Errorf("docstore: %w", err)
	}
	out := tree{}
	for p, f := range t {
		c := extOf(doc.Path).Classify(p)
		switch {
		case p == doc.Path:
			out[p] = f
		case c.Class == docformat.ClassDocument && c.ID == doc.ID:
			return tree{doc.Path: t[doc.Path]}, nil
		case p == row, c.Class == docformat.ClassAttachment && c.ID == doc.ID:
			out[p] = f
		}
	}
	return out, nil
}
