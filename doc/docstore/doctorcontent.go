package docstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/orderkey"
)

// view is the content of a store at one head.
type view struct {
	// ext is the extension of the store's documents.
	ext docformat.Extension
	// files is every content file, by path, and docs those that are documents,
	// unregistered ones included.
	files, docs []viewFile
	// ownerlessRows is the paths of the rows whose id no document has.
	ownerlessRows []string
	// misplacedRows is the rows that are not where their id puts them, by id, but
	// for the ownerless ones.
	misplacedRows map[string]misplacedRow
	// addresses counts the documents at each address.
	addresses map[string]int
	// rows is the rows of the documents that have one, by id.
	rows map[string]viewRow
	// cfg is nil when config.cue is missing or invalid.
	cfg *docformat.Config
}

type viewFile struct {
	docformat.Classification
	path string
	// address is empty for a file that is not a document, and for one whose path
	// cannot be written as an address, or not as one that a result can hold.
	address string
}

type viewRow struct {
	path string
	row  docformat.Row
	// err is why the row does not decode.
	err error
	// violations is judged without the schema's fields when cfg is nil.
	violations []docformat.Violation
}

// located is a document in its store.
type located struct {
	e *exam
	viewFile
}

// readView reads the content of e's store at head into e: its kind, its view, and
// configErr, which says why the view's cfg is nil. A store whose kind cannot be
// read has no view, and the zero kind. Nor has one that its directory does not hold,
// as what is there is not its own.
func (d *doctor) readView(ctx context.Context, e *exam, head point) error {
	s, st := d.stores, e.st
	r := s.repo(st)
	v := &view{addresses: map[string]int{}, rows: map[string]viewRow{}}
	src, err := s.config(ctx, st, head)
	if err == nil {
		e.kind, err = s.decodeKind(st, src)
	}
	if err == nil {
		var cfg docformat.Config
		if cfg, err = s.decodeConfig(st, src); err == nil {
			v.cfg = &cfg
		}
	}
	if configUnusable(err) {
		e.configErr = err
	} else if err != nil {
		return err
	}
	if notHeld(e.configErr) {
		// Its config.cue can be there, as a symlink.
		mode, _, err := r.entry(ctx, head.commit, head.path(docformat.ConfigFile))
		if err != nil {
			return fmt.Errorf("store %s: %w", st.AddressName, r.unreadable(err))
		}
		if mode != "" && mode != treeMode && !isRegular(mode) {
			e.irregular = []treeFile{{dir: head.dir, path: docformat.ConfigFile, mode: mode}}
		}
		return nil
	}
	v.ext = e.kind.Extension
	entries, err := r.entries(ctx, head)
	if err != nil {
		return fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	t, irregular := splitRegular(entries)
	e.irregular = irregular
	// A clone of a hosted store may lack a blob until something reads it. In a
	// local store one that is missing is lost.
	if st.Backend == BackendLocal {
		blobs := make([]string, 0, len(t))
		for _, f := range t {
			blobs = append(blobs, f.blob)
		}
		if _, err := r.blobSizes(ctx, blobs); err != nil {
			return fmt.Errorf("store %s: %w", st.AddressName, err)
		}
	}
	if e.kind.Name == "" {
		return nil
	}
	rows := fileSet{}
	// A partial view's rows are not read, as the clone lacks some.
	if !e.partial {
		if rows, err = rowFiles(t); err != nil {
			return err
		}
	}
	for _, p := range sortedKeys(t) {
		f := viewFile{Classification: v.ext.Classify(p), path: p}
		switch f.Class {
		case docformat.ClassNotContent:
			continue
		case docformat.ClassDocument, docformat.ClassUnregistered:
			if f.address = plainAddress(st, p); f.address != "" {
				v.addresses[f.address]++
			}
			v.docs = append(v.docs, f)
		case docformat.ClassAttachment, docformat.ClassInvalid, docformat.ClassOwnerless:
		}
		v.files = append(v.files, f)
	}
	owned := map[string]bool{}
	for _, f := range v.docs {
		owned[f.ID] = true
	}
	for _, p := range sortedKeys(t) {
		if isRow(p) && !owned[rowID(p)] {
			v.ownerlessRows = append(v.ownerlessRows, p)
		}
	}
	v.misplacedRows = t.misplacedRows()
	for _, id := range sortedKeys(v.misplacedRows) {
		if !owned[id] {
			v.ownerlessRows = append(v.ownerlessRows, v.misplacedRows[id].paths...)
			delete(v.misplacedRows, id)
		}
	}
	maps.DeleteFunc(rows, func(id string, _ treeFile) bool { return !owned[id] })
	contents, err := r.contents(ctx, rows)
	if err != nil {
		return fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	var schema docformat.Schema
	if v.cfg != nil {
		schema = v.cfg.Schema
	}
	for id, src := range contents {
		row := viewRow{path: shown(rows[id].rooted())}
		if row.row, row.err = docformat.DecodeRow(src); row.err == nil {
			row.violations = docformat.ValidateRow(row.row, schema)
		}
		v.rows[id] = row
	}
	e.view = v
	return nil
}

// rowFiles returns the row of each file in t that can be a document, by its id. It
// asks nothing of the store's kind, which a hosted clone may still have to fetch,
// so a file whose name is not valid counts too.
func rowFiles(t tree) (fileSet, error) {
	rows := fileSet{}
	for p := range t {
		id := idOf(p)
		if id == "" || isAttachment(p) {
			continue
		}
		file, err := docformat.RowPath(id)
		if err != nil {
			return nil, fmt.Errorf("docstore: %w", err)
		}
		if row, held := t[file]; held {
			rows[id] = row
		}
	}
	return rows, nil
}

// byID returns the documents with the id.
func (v *view) byID(id string) []viewFile {
	var out []viewFile
	for _, f := range v.docs {
		if f.ID == id && id != "" {
			out = append(out, f)
		}
	}
	return out
}

// subject names a file, a directory, or an id of the store that has no address.
func (e *exam) subject(p string) string { return e.st.AddressName + ":" + shown(p) }

// label is a document's address, or what stands for it.
func (e *exam) label(f viewFile) string {
	if f.address != "" {
		return f.address
	}
	return e.subject(f.path)
}

// shown is committed text, such as a path or a name, as a result holds it: one
// line of valid UTF-8 that reads in the order it is written, whatever was
// committed.
func shown(text string) string {
	if !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control)
	}) {
		return strconv.Quote(text)
	}
	return text
}

// plainAddress is the address of a document's file, or empty when it has none
// that a result can hold as it is. A quoted one would name no document.
func plainAddress(st Store, file string) string {
	if a := fileAddress(st, file).String(); shown(a) == a {
		return a
	}
	return ""
}

// renameFix asks for the rename that gives an unregistered document an address.
func (d *doctor) renameFix(e *exam, what string) string {
	return "ask the user to rename " + what + " " + d.byGit(e) + ", so that it has an address of its own"
}

// byGit says where a user changes the store's files without this tool.
func (d *doctor) byGit(e *exam) string { return d.stores.byGit(e.st) }

// byGit is where a user changes the files of the store st without this tool.
func (s *Stores) byGit(st Store) string {
	if st.Backend == BackendLocal {
		return "with git in the store's repository at " + s.layout.repoDir(st.repoKey)
	}
	return "with git or on the host"
}

func warning(code, subject, problem, fix string) CheckResult {
	return CheckResult{Level: LevelWarning, Code: code, Subject: subject, Problem: problem, Fix: fix}
}

// target returns what a command names the document by, and what must change
// before a command can write it.
func (d *doctor) target(e *exam, f viewFile) (label string, first []string) {
	first = d.obstacles(e, f.path)
	label, shared := d.commandName(e, f)
	if shared {
		first = append(first, "settle the documents that share its id, as their own result says")
	}
	if m := e.view.misplacedRows[f.ID]; len(m.paths) > 0 && !m.held {
		first = append(first, "move its metadata row, as its own result says")
	}
	return label, first
}

// commandName returns what a command names the document by, and whether other
// documents have that name too.
func (d *doctor) commandName(e *exam, f viewFile) (label string, shared bool) {
	if f.address != "" && e.view.addresses[f.address] == 1 {
		return f.address, false
	}
	return f.ID, len(d.docs[f.ID]) > 1
}

// rowTarget is target for a command that writes only part of the document's row,
// which is refused while another part of it is not valid.
func (d *doctor) rowTarget(e *exam, f viewFile) (label string, first []string) {
	label, first = d.target(e, f)
	if len(e.view.rows[f.ID].violations) > 0 {
		first = append(first, "correct the rest of its metadata, as its own result says")
	}
	return label, first
}

// checkFiles checks each file's name and place.
func (d *doctor) checkFiles(e *exam) []CheckResult {
	var out []CheckResult
	git := d.byGit(e)
	judged := map[string]bool{}
	for _, f := range e.view.files {
		for _, dir := range badDirs(f) {
			if !judged[dir] {
				judged[dir] = true
				out = append(out, warning(CheckBadDirectoryName, e.subject(dir),
					fmt.Sprintf("%s is not a valid directory name, so no document can be created in it or moved to it", shown(path.Base(dir))),
					"ask the user to rename the directory "+git+", to lowercase letters and digits in hyphen-separated words"))
			}
		}
		base := path.Base(f.path)
		switch f.Class {
		case docformat.ClassUnregistered:
			out = append(out, warning(CodeUnregistered.String(), e.label(f),
				"the document was added outside the store's tools and has no id", d.onDocuments(e, d.registerFix(e, f))))
		case docformat.ClassOwnerless:
			out = append(out, warning(CheckOwnerlessFile, e.subject(f.path), "the file belongs to no document",
				"ask the user to remove it, or to rename it to an attachment of its document, "+expectedAttachment("<id>", base)+", "+git))
		case docformat.ClassInvalid:
			name := cmp.Or(f.Suggestion, f.ID+"-<name>"+string(e.view.ext)+" for a document or "+expectedAttachment(f.ID)+" for an attachment")
			out = append(out, warning(CodeInvalidFilename.String(), e.subject(f.path),
				"the filename starts with an id, but is neither a document's nor an attachment's",
				"ask the user to rename it "+git+", to "+name))
		case docformat.ClassAttachment:
			owners := e.view.byID(f.ID)
			beside := func(o viewFile) bool { return path.Dir(o.path) == path.Dir(f.path) }
			switch {
			case len(owners) == 0:
				out = append(out, warning(CheckOwnerlessFile, e.subject(f.path),
					"the attachment belongs to no document: none in the store has the id "+f.ID,
					d.ownerlessFix(e, f.ID, "the attachment",
						"if it belongs to another document, to rename it to "+expectedAttachment("<id>", base))))
			case !slices.ContainsFunc(owners, beside):
				out = append(out, warning(CheckMisplacedAttachment, e.subject(f.path),
					"the attachment is not in the directory of its document "+e.label(owners[0]),
					"ask the user to move it beside its document, to "+
						shown(path.Join(e.st.Directory, path.Dir(owners[0].path), base))+", "+git))
			}
		case docformat.ClassDocument, docformat.ClassNotContent:
		}
	}
	return out
}

// checkIrregular warns of each entry that is not a regular file, unless it is in
// a dot-directory that the store does not use, where any file is ignored.
func (d *doctor) checkIrregular(e *exam) []CheckResult {
	var out []CheckResult
	for _, f := range e.irregular {
		used := f.path == docformat.ConfigFile || strings.HasPrefix(f.path, docformat.MetaDir+"/")
		if !used && e.kind.Extension.Classify(f.path).Class == docformat.ClassNotContent {
			continue
		}
		kind := "not a regular file"
		switch f.mode {
		case "120000":
			kind = "a symlink"
		case "160000":
			kind = "a submodule"
		}
		out = append(out, warning(CheckNotRegularFile, e.subject(f.path),
			"the entry is "+kind+", and the store reads only regular files, so it is ignored",
			"ask the user to replace it with a regular file, or to remove it, "+d.byGit(e)))
	}
	return out
}

// rowID is the id of the row file at p.
func rowID(p string) string { return strings.TrimSuffix(path.Base(p), ".cue") }

// checkOwnerlessRows warns of each row whose document is gone, as after a delete
// of the document alone with git.
func (d *doctor) checkOwnerlessRows(e *exam) []CheckResult {
	var out []CheckResult
	for _, row := range e.view.ownerlessRows {
		id := rowID(row)
		out = append(out, warning(CheckOwnerlessRow, e.subject(id),
			"the metadata row "+shown(row)+" belongs to no document: none in the store has the id "+id,
			d.ownerlessFix(e, id, "the row")))
	}
	return out
}

// checkMisplacedRows warns of each row of a document that is not where its id
// puts it, as in a store written before rows were kept by the start of their id.
func (d *doctor) checkMisplacedRows(e *exam) []CheckResult {
	var out []CheckResult
	for _, id := range sortedKeys(e.view.misplacedRows) {
		row, err := docformat.RowPath(id)
		if err != nil {
			continue
		}
		m, want := e.view.misplacedRows[id], shown(e.st.at("").path(row))
		for i, p := range m.paths {
			fix := "ask the user to move it to " + want + " " + d.byGit(e)
			// Of several with no row in place, the first is the one to move.
			if m.held || i > 0 {
				fix = "ask the user to add to " + want + " each field that only " + shown(e.st.at("").path(p)) +
					" has, and then to remove that file, " + d.byGit(e)
			}
			out = append(out, warning(CheckMisplacedRow, e.subject(p),
				"the metadata row of "+e.label(e.view.byID(id)[0])+" is not at "+want+", so nothing reads it", fix))
		}
	}
	return out
}

// ownerlessFix is the fix of a file, called what, of an id that no document in
// the store has. others is what else the user may choose.
func (d *doctor) ownerlessFix(e *exam, id, what string, others ...string) string {
	// Removing the file would lose a part of a document that is only misnamed.
	if p := e.likelyDocument(id); p != "" {
		return "correct " + e.subject(p) + " first, which may be its document, as its own result says, then run the checks again"
	}
	choices := append([]string{
		"if the document was deleted on purpose, to remove " + what,
		"if it was not, to restore the document from the store's history",
	}, others...)
	return "ask the user which it is, and to correct it " + d.byGit(e) + ": " + strings.Join(choices, "; ")
}

// likelyDocument returns the path of an entry that may be meant as the document
// of id, which has none: its name is not valid, or it is not a regular file. It
// is "" when there is none.
func (e *exam) likelyDocument(id string) string {
	// An invalid name with no suggestion may be a document's: one is only ever
	// suggested for an attachment.
	meant := func(c docformat.Classification) bool {
		return c.ID == id && (c.Class == docformat.ClassDocument || c.Class == docformat.ClassInvalid && c.Suggestion == "")
	}
	for _, f := range e.view.files {
		if meant(f.Classification) {
			return f.path
		}
	}
	for _, f := range e.irregular {
		if meant(e.view.ext.Classify(f.path)) {
			return f.path
		}
	}
	return ""
}

// badDirs returns each directory of a file's path whose own name is not valid.
func badDirs(f viewFile) []string {
	if len(f.BadSegments) == 0 {
		return nil
	}
	var out []string
	for dir := path.Dir(f.path); dir != "."; dir = path.Dir(dir) {
		if docaddress.CheckName(path.Base(dir)) != nil {
			out = append(out, dir)
		}
	}
	slices.Reverse(out)
	return out
}

func (d *doctor) registerFix(e *exam, f viewFile) string {
	own := f.address != "" && e.view.addresses[f.address] <= 1
	label := arg(f.address)
	var todo []string
	if !own {
		label = choice("<new address>")
		todo = append(todo, d.renameFix(e, "it"))
	}
	todo = append(append(todo, d.obstacles(e, f.path)...), command(d.vocab.Checkout, "check it out", label))
	c := e.holder("", f.path)
	// The checkout holds the file's path, so it ends before a rename with git. A
	// check-in is refused while the file has no address of its own, so the edit is
	// saved, the checkout discarded, and the edit applied to the new one.
	var save []string
	if c != nil && !own && c.rec.Base != "" {
		kept, staged, ok := d.savedEdit(e, c.rec, d.stores.layout.copyDir(e.st.Key, c.rec), true)
		if !ok {
			return ifHeld(e.label(f), d.checkoutFile(e, c.rec), steps(kept...))
		}
		save = kept
		todo = append(todo, staged.apply("the saved edit", "the new copy"))
	}
	stem := e.view.ext.Stem(path.Base(f.path))
	badName := docaddress.CheckName(stem) != nil
	if badName {
		todo = append(todo, "rename the file in the checkout to "+expectedName("<id>", stem, e.view.ext)+", with the id that the checkout gave it")
	}
	const gives = ", which gives it an id even with no edit"
	todo = append(todo, command(d.vocab.Checkin, "check it in", choice("<path>"))+gives)
	if c == nil {
		return steps(todo...)
	}
	file := d.checkoutFile(e, c.rec)
	if c.rec.Base == "" || !own {
		save = append(save, command(d.vocab.Discard, "discard it", arg(file)))
		return ifHeld(e.label(f), file, steps(append(save, todo...)...))
	}
	var keep []string
	if badName {
		keep = append(keep, "rename the file in the checkout to "+expectedDocument(c.rec, stem))
	}
	keep = append(keep, command(d.vocab.Checkin, "check it in", arg(file))+gives)
	return steps(append(d.obstacles(e, f.path), ifHeld(e.label(f), file, steps(keep...)))...)
}

// checkNames checks that each document of the store is the only one of its id,
// and of its name in its directory.
func (d *doctor) checkNames(e *exam) []CheckResult {
	var out []CheckResult
	for _, id := range sortedKeys(d.docs) {
		copies := d.docs[id]
		if len(copies) > 1 && copies[0].e == e && len(storesOf(copies)) == 1 {
			out = append(out, warning(CheckDuplicateID, e.subject(id),
				"several documents have the id "+id+": "+places(copies), d.copiesFix(copies)))
		}
	}
	type place struct{ dir, name string }
	named := map[place][]viewFile{}
	var order []place
	for _, f := range e.view.docs {
		at := place{path.Dir(f.path), e.view.name(f)}
		if named[at] = append(named[at], f); len(named[at]) == 2 {
			order = append(order, at)
		}
	}
	for _, at := range order {
		files := named[at]
		held := make([]string, len(files))
		for i, f := range files {
			held[i] = shown(path.Base(f.path))
		}
		out = append(out, warning(CodeNameTaken.String(), e.label(files[0]),
			"several documents in one directory have the name "+shown(at.name)+": "+strings.Join(held, ", "),
			d.onDocuments(e, d.sharedNameFix(e, files))))
	}
	return out
}

// settleName is the step that points at the result for a shared name. A check-in
// is refused until that result is settled.
const settleName = "settle the name that it shares with another document, as its own result says"

// sharesName reports that another document in f's directory has f's name.
func (e *exam) sharesName(f viewFile) bool {
	if e.view == nil {
		return false
	}
	n := 0
	for _, o := range e.view.docs {
		if path.Dir(o.path) == path.Dir(f.path) && e.view.name(o) == e.view.name(f) {
			n++
		}
	}
	return n > 1
}

// name is a document's name, or of one with no id, what stands for it in its file's.
func (v *view) name(f viewFile) string { return cmp.Or(f.Name, v.ext.Stem(path.Base(f.path))) }

// sharesNameAt is sharesName for the document at file, when the view holds one.
func (e *exam) sharesNameAt(file string) bool {
	if e.view == nil {
		return false
	}
	i := slices.IndexFunc(e.view.docs, func(f viewFile) bool { return f.path == file })
	return i >= 0 && e.sharesName(e.view.docs[i])
}

// takenName reports that tree.named would find another file of name in dir.
func (e *exam) takenName(dir, name, id string) bool {
	if e.view == nil {
		return false
	}
	for _, f := range e.view.files {
		if path.Dir(f.path) != dir {
			continue
		}
		if f.Class == docformat.ClassDocument && f.Name == name && f.ID != id ||
			f.Class == docformat.ClassUnregistered && e.view.name(f) == name {
			return true
		}
	}
	return false
}

// sharedNameFix says how to give every document but one of a shared name another
// name in the same directory. A move into another directory would rewrite the
// row, and a directory whose own name is invalid refuses every address in it.
func (d *doctor) sharedNameFix(e *exam, files []viewFile) string {
	bad := false
	for _, f := range files {
		if len(badDirs(f)) > 0 {
			bad = true
		}
	}
	var parts []string
	if obs := d.obstacles(e, files[0].path); len(obs) > 0 {
		parts = append(parts, "before any move or check-out, "+steps(obs...))
	}
	if slices.ContainsFunc(files, func(f viewFile) bool { return f.ID != "" && len(d.docs[f.ID]) > 1 }) {
		parts = append(parts, "settle any id that several documents share, as its own result says")
	}
	// restores is how to get back the edit of each checkout discarded ahead of a
	// directory rename.
	var lines, moves, restores []string
	live := false
	for _, f := range files {
		base := shown(path.Base(f.path))
		change := d.nameChange(e, f)
		c := e.holder(f.ID, f.path)
		if c == nil {
			moves = append(moves, "for "+base+", "+change)
			continue
		}
		live = true
		file := d.checkoutFile(e, c.rec)
		dir := d.stores.layout.copyDir(e.st.Key, c.rec)
		if c.rec.Base == "" {
			act := command(d.vocab.Discard, "discard it", arg(file))
			lines = append(lines, "for "+base+", "+ifHeld(e.label(f), file, act))
			moves = append(moves, "for "+base+", "+change)
			continue
		}
		save, staged, discardOK := d.savedEdit(e, c.rec, dir, true)
		if !discardOK {
			lines = append(lines, "for "+base+", "+ifHeld(e.label(f), file, steps(save...)))
			continue
		}
		discard := command(d.vocab.Discard, "discard it", arg(file))
		again := choice("<new address>")
		if f.ID != "" {
			again = arg(f.ID)
		}
		restore := steps(command(d.vocab.Checkout, "check it out again", again),
			staged.apply("the saved edit", "the new copy"), command(d.vocab.Checkin, "check it in", choice("<path>")))
		if bad {
			// The one that keeps the name is discarded too, so the restore does
			// not depend on a move.
			lines = append(lines, "for "+base+", "+ifHeld(e.label(f), file, steps(append(save, discard)...)))
			moves = append(moves, "for "+base+", "+change)
			restores = append(restores, "for "+base+", "+restore)
			continue
		}
		revisit := steps(change, restore)
		lines = append(lines, "for "+base+", "+ifHeld(e.label(f), file, steps(append(append(save, discard), revisit)...)))
	}
	parts = append(parts, "ask the user which one keeps the name, then give each other one another name in the same directory")
	if bad {
		parts = append(parts, lines...)
		parts = append(parts, "rename the directory, as its own result says")
		parts = append(parts, moves...)
		if len(restores) > 0 {
			parts = append(parts, "then restore each checkout discarded above, that of the one that keeps the name too")
			parts = append(parts, restores...)
		}
		return strings.Join(parts, "; ")
	}
	parts = append(parts, lines...)
	parts = append(parts, moves...)
	if live {
		parts = append(parts, "a checkout of the one that keeps the name is left until the others are renamed, and can then be checked in")
	}
	return strings.Join(parts, "; ")
}

// nameChange is how one document of a shared name gets another name in its
// directory: a move by id, or a rename with git when it has none.
func (d *doctor) nameChange(e *exam, f viewFile) string {
	if f.ID == "" {
		return "ask the user to rename " + shown(path.Base(f.path)) + " " + d.byGit(e)
	}
	return command(d.vocab.Move, "move the document", arg(f.ID), choice("<new address>"))
}

// savedEdit is how to keep a checkout's edit before it is discarded: copy its
// files out, and note the metadata it staged. named is stagedNote's live. ok is
// false when that metadata could not be read, and the checkout is then kept.
func (d *doctor) savedEdit(e *exam, rec record, dir string, named bool) (save []string, staged stagedMeta, ok bool) {
	save = []string{"copy the files out of " + dir}
	staged, ok = d.stagedNote(e, rec, named)
	if staged.note != "" {
		save = append(save, staged.note)
	}
	return save, staged, ok
}

// stagedMeta is the metadata that a checkout staged, which its discard drops.
type stagedMeta struct {
	// note says what to keep before the discard, as facts: there is nowhere to set
	// them until a new copy exists. It is empty when nothing is staged.
	note string
	// ordered and aliased report what no metadata command sets.
	ordered, aliased bool
}

// apply is the step that brings an edit to another copy, before its check-in.
func (m stagedMeta) apply(edit, to string) string {
	if m.note == "" {
		return "apply " + edit + " to " + to
	}
	return "apply " + edit + " and metadata to " + to + m.rest()
}

// rest is what to do with the staged changes that no metadata command sets.
func (m stagedMeta) rest() string {
	out := ""
	if m.ordered {
		out += ", and order it again"
	}
	if m.aliased {
		out += ", and report the aliases to the user, since no command sets them"
	}
	return out
}

// stagedNote says what staged metadata to keep. A live registered document is
// read with meta get, which shows only what the checkout changed. Anything else
// is listed from the record. ok is false when the row cannot be compared, which
// meta get could not do either, and the note then says to keep the checkout.
func (d *doctor) stagedNote(e *exam, rec record, live bool) (staged stagedMeta, ok bool) {
	if rec.StagedRow == "" {
		return stagedMeta{}, true
	}
	base, row, err := d.stagedRows(d.ctx, e.st, rec)
	if err != nil {
		return stagedMeta{note: "the checkout holds staged metadata that could not be read, so keep it until the store's own result is settled"}, false
	}
	staged = stagedChanges(base, row)
	if live && rec.Kind == kindDocument && staged.note != "" {
		staged.note = command(d.vocab.MetaGet, "read the metadata of "+rec.ID, arg(rec.ID)) + " and note what it shows as staged"
	}
	return staged, true
}

// stagedRows is Stores.stagedRows, also for a new document's checkout that never
// finished starting, which has no row to compare with yet.
func (d *doctor) stagedRows(ctx context.Context, st Store, rec record) (base, staged docformat.Row, err error) {
	if rec.RowBase == "" {
		staged, err = docformat.DecodeRow([]byte(rec.StagedRow))
		return docformat.Row{}, staged, err
	}
	if st.hosted() {
		if err := d.holdsRow(ctx, st, rec); err != nil {
			return nil, nil, err
		}
	}
	return d.stores.stagedRows(ctx, st, rec)
}

// holdsRow fails when a hosted store's clone lacks the row at a checkout's row
// base, which git would fetch on a read.
func (d *doctor) holdsRow(ctx context.Context, st Store, rec record) error {
	r := d.stores.repo(st)
	held, err := r.heldCommits(ctx, rec.RowBase)
	if err != nil {
		return err
	}
	if !held[rec.RowBase] {
		return fmt.Errorf("the clone of store %s lacks commit %s", st.AddressName, rec.RowBase)
	}
	if rec.ID == "" {
		return nil
	}
	file, err := docformat.RowPath(rec.ID)
	if err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	files, err := r.file(ctx, rec.rowBase(), file)
	if err == nil {
		files, err = r.lacking(ctx, files)
	}
	if err == nil && len(files) > 0 {
		err = fmt.Errorf("the clone of store %s lacks the row of %s at %s", st.AddressName, rec.ID, rec.RowBase)
	}
	return err
}

// stagedChanges notes the fields a checkout changed from base, and not the rest
// of the staged row, so a later edit at the head is not written back.
func stagedChanges(base, row docformat.Row) stagedMeta {
	var m stagedMeta
	var facts []string
	for _, name := range changedFields(base, row) {
		next, held := row[name]
		prev := base[name]
		switch {
		case name == docformat.FieldCreated || name == docformat.FieldChanged:
		case name == docformat.FieldOrder:
			m.ordered = true
			facts = append(facts, "its place in the directory was changed")
		case name == docformat.FieldAliases:
			if added := itemsBeyond(next, prev); len(added) > 0 {
				m.aliased = true
				facts = append(facts, "the aliases "+cueValues(added)+" were added")
			}
		case !held || next.Kind() == 0:
			facts = append(facts, name+" was removed")
		case next.Kind() == docformat.KindList || prev.Kind() == docformat.KindList:
			var items []string
			if added := itemsBeyond(next, prev); len(added) > 0 {
				items = append(items, "gains "+cueValues(added))
			}
			if removed := itemsBeyond(prev, next); len(removed) > 0 {
				items = append(items, "loses "+cueValues(removed))
			}
			if len(items) > 0 {
				facts = append(facts, name+" "+strings.Join(items, " and "))
			}
		default:
			facts = append(facts, name+" is "+next.String())
		}
	}
	if len(facts) > 0 {
		m.note = "note the metadata that the checkout staged: " + strings.Join(facts, ", ")
	}
	return m
}

func cueValues(vs []docformat.Value) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = v.String()
	}
	return strings.Join(parts, ", ")
}

func storesOf(copies []located) map[string]bool {
	stores := map[string]bool{}
	for _, c := range copies {
		stores[c.e.st.Key] = true
	}
	return stores
}

func places(copies []located) string {
	out := make([]string, len(copies))
	for i, c := range copies {
		out[i] = c.e.label(c.viewFile)
	}
	return strings.Join(out, ", ")
}

// checkMoves reports each id that documents of several stores have, which is what
// a move between stores leaves when it is interrupted.
func (d *doctor) checkMoves() []CheckResult {
	var out []CheckResult
	for _, id := range sortedKeys(d.docs) {
		if copies := d.docs[id]; len(storesOf(copies)) > 1 {
			out = append(out, CheckResult{
				Level: LevelWarning, Code: CheckInterruptedMove,
				Problem: "documents of several stores have the id " + id + ", as an interrupted move leaves them: " + places(copies),
				Fix:     d.copiesFix(copies),
			})
		}
	}
	return out
}

// checkAliases reports each alias that does not name its document: one that
// several documents hold, or that is another document's id. A result is under
// the store, by key, that has every document involved, and otherwise under the
// machine.
func (d *doctor) checkAliases() (machine []CheckResult, stores map[string][]CheckResult) {
	// holders is each row that lists an alias.
	holders := map[string][]located{}
	for _, e := range d.exams {
		if e.view == nil {
			continue
		}
		for _, id := range sortedKeys(e.view.rows) {
			listed := map[string]bool{}
			for _, item := range e.view.rows[id].row[docformat.FieldAliases].Items() {
				// No lookup reaches aliases for an empty text, or for one that reads
				// as an address or a path on this machine.
				alias, text := item.Text()
				if !text || alias == "" || !resolvable(alias) || listed[alias] {
					continue
				}
				listed[alias] = true
				holders[alias] = append(holders[alias], located{e, e.view.byID(id)[0]})
			}
		}
	}
	stores = map[string][]CheckResult{}
	for _, alias := range sortedKeys(holders) {
		held := holders[alias]
		var involved []located
		var problem, fix string
		// A document's id wins over an alias, so such a text is never ambiguous.
		if owners := d.docs[alias]; len(owners) > 0 {
			others := slices.DeleteFunc(slices.Clone(held), func(c located) bool { return c.ID == alias })
			if len(others) == 0 {
				continue
			}
			involved = slices.Concat(owners, others)
			problem = "the alias " + shown(alias) + " is the id of " + places(owners) +
				", so it finds that document and never one that holds it as an alias: " + places(others)
			fix = "ask the user to remove it from aliases, leaving the document whose id it is as it is: " + d.rowsOf(others)
		} else {
			if !slices.ContainsFunc(held, func(c located) bool { return c.ID != held[0].ID }) {
				continue
			}
			involved = held
			problem = "the alias " + shown(alias) + " is held by several documents, so it is ambiguous in every command: " + places(held)
			fix = "ask the user which document keeps it, then to remove it from aliases of each other one: " + d.rowsOf(held)
		}
		if len(storesOf(involved)) > 1 {
			machine = append(machine, warning(CheckDuplicateAlias, "", problem, fix))
			continue
		}
		e := involved[0].e
		stores[e.st.Key] = append(stores[e.st.Key], warning(CheckDuplicateAlias, e.subject(alias), problem, fix))
	}
	return machine, stores
}

// rowsOf says where each document's row is changed, and which tool serves one of
// another kind.
func (d *doctor) rowsOf(docs []located) string {
	out := make([]string, len(docs))
	for i, c := range docs {
		out[i] = c.e.label(c.viewFile) + " in " + c.e.view.rows[c.ID].path + " " + d.byGit(c.e)
		if d.foreign(c.e) {
			out[i] += " (a document of kind " + c.e.kind.Name + ", which belongs to " + d.vocab.toolFor(c.e.kind.Name) + ")"
		}
	}
	return strings.Join(out, "; ")
}

// copiesFix says how to delete each copy, since only the user knows which to keep.
func (d *doctor) copiesFix(copies []located) string {
	fix := "ask the user which copy to keep, then delete the other by its address"
	for _, c := range copies {
		at := c.e.label(c.viewFile)
		if c.address == "" || c.e.view.addresses[c.address] > 1 {
			fix += "; for " + c.e.subject(c.path) + ", which has no address of its own, ask the user to remove the file " + d.byGit(c.e)
			continue
		}
		remove := command(d.vocab.Delete, "delete it", arg(at))
		if h := c.e.holder(c.ID, c.path); h != nil {
			remove = d.removeHeld(c, h.rec, remove)
		}
		fix += "; for " + at + ", " + d.onDocuments(c.e, steps(append(d.obstacles(c.e, c.path), remove)...))
	}
	return fix
}

// removeHeld is remove for a copy whose id the checkout rec holds. A check-in is
// refused while the file it holds shares its name, and that name cannot be
// settled while two copies have the id, so the edit is then saved and the
// checkout discarded.
func (d *doctor) removeHeld(c located, rec record, remove string) string {
	file := d.checkoutFile(c.e, rec)
	at := c.e.label(c.viewFile)
	if rec.Base == "" || !c.e.sharesNameAt(rec.Path) {
		return ifHeld(at, file, steps(d.finish(rec, file), remove))
	}
	// Meta get cannot name a document whose id and address are both shared.
	save, staged, ok := d.savedEdit(c.e, rec, d.stores.layout.copyDir(c.e.st.Key, rec), false)
	if !ok {
		return ifHeld(at, file, steps(save...))
	}
	restore := "if the copy that is kept is the one that was checked out, " +
		steps(settleName, command(d.vocab.Checkout, "check it out again", arg(c.ID)),
			staged.apply("the saved edit", "the new copy"), command(d.vocab.Checkin, "check it in", choice("<path>")))
	return ifHeld(at, file, steps(append(save, command(d.vocab.Discard, "discard it", arg(file)), remove, restore)...))
}

// checkRows checks that each document has a row, and that it is valid.
func (d *doctor) checkRows(e *exam) []CheckResult {
	var out []CheckResult
	judged := map[string]bool{}
	for _, f := range e.view.docs {
		if f.ID == "" || judged[f.ID] {
			continue
		}
		judged[f.ID] = true
		row, held := e.view.rows[f.ID]
		code := CodeSchemaInvalid.String()
		switch {
		case !held && len(e.view.misplacedRows[f.ID].paths) > 0:
			// Its own result has the row moved. A command would write a second one.
		case !held:
			label, first := d.target(e, f)
			if e.holder(f.ID, f.path) != nil && e.sharesName(f) {
				first = append([]string{settleName}, first...)
			}
			order := d.orderLast(label) + ", which writes its row"
			out = append(out, warning(CheckRowMissing, e.label(f), "the document has an id but no metadata row",
				d.onDocuments(e, steps(append(first, d.staged(e, f, order))...))))
		case row.err != nil:
			out = append(out, warning(code, e.label(f), fmt.Sprintf("the document's metadata cannot be read: %v", row.err),
				"ask the user to correct "+row.path+" "+d.byGit(e)))
		case len(row.violations) > 0:
			out = append(out, warning(code, e.label(f), describeViolations(row.violations), d.rowFix(e, f, row)))
		}
	}
	return out
}

// checkUndeclared reports each value whose field the schema does not declare. A
// store whose schema is not known is not judged, as every field would be one.
func (d *doctor) checkUndeclared(e *exam) []CheckResult {
	if e.view.cfg == nil {
		return nil
	}
	var out []CheckResult
	judged := map[string]bool{}
	for _, f := range e.view.docs {
		if f.ID == "" || judged[f.ID] {
			continue
		}
		judged[f.ID] = true
		row := e.view.rows[f.ID]
		for _, name := range undeclared(row.row, e.view.cfg.Schema) {
			out = append(out, warning(CheckUndeclaredField, e.label(f),
				fmt.Sprintf("the metadata field %s holds a value, and the store's schema does not declare it", shown(name)),
				d.unsetFix(e, f, row, name)))
		}
	}
	return out
}

func (d *doctor) unsetFix(e *exam, f viewFile, row viewRow, name string) string {
	if shown(name) != name {
		return "ask the user to remove the field from " + row.path + " " + d.byGit(e)
	}
	label, first := d.rowTarget(e, f)
	c := e.holder(f.ID, f.path)
	if c != nil && e.sharesName(f) {
		first = append([]string{settleName}, first...)
	}
	unset := []string{command(d.vocab.MetaUnset, "unset "+name, arg(label), arg(name))}
	if c != nil && c.rec.Base != "" && c.rec.StagedRow != "" {
		// An unset already staged is refused when it is run again.
		if _, staged, err := d.stagedRows(d.ctx, e.st, c.rec); err == nil && staged[name].Kind() == 0 {
			unset = nil
		}
	}
	return d.onDocuments(e, steps(append(first, d.staged(e, f, unset...))...))
}

// rowFix says how to correct each field of a row. A command can write only the
// fields that the schema declares and the order key, and only once every field
// is valid, so what a user must correct comes first.
func (d *doctor) rowFix(e *exam, f viewFile, row viewRow) string {
	label, first := d.target(e, f)
	var schema docformat.Schema
	if e.view.cfg != nil {
		schema = e.view.cfg.Schema
	}
	var git, edits []string
	order := ""
	add := func(list *[]string, item string) {
		if !slices.Contains(*list, item) {
			*list = append(*list, item)
		}
	}
	for _, v := range row.violations {
		spec, declared := schema.Lookup(v.Field)
		list := spec.Type == docformat.FieldList || spec.Type == docformat.FieldRelation
		_, text := v.Value.Text()
		switch {
		case v.Field == docformat.FieldOrder:
			order = d.orderLast(label)
		case !declared, list && (v.Index < 0 || !text):
			add(&git, v.Field)
		case list:
			add(&edits, "remove each bad item of "+v.Field+" ("+
				command(d.vocab.MetaRemove, "remove the item", arg(label), arg(v.Field), choice("<value>"))+")")
		default:
			add(&edits, "set or unset "+v.Field+" ("+
				command(d.vocab.MetaSet, "set the field", arg(label), arg(v.Field), choice("<value>"))+")")
		}
	}
	var todo []string
	if len(git) > 0 {
		todo = append(todo, "ask the user to correct "+strings.Join(git, ", ")+" in "+row.path+" "+d.byGit(e))
	}
	if e.sharesName(f) && (len(edits) > 0 || (order != "" && e.holder(f.ID, f.path) != nil)) {
		first = append([]string{settleName}, first...)
	}
	switch {
	case len(edits) > 0:
		if order != "" {
			edits = append(edits, order)
		}
		// A whole checkout on this machine is edited in place of a new one.
		if c := e.holder(f.ID, f.path); c == nil || c.rec.Base == "" {
			edits = slices.Concat([]string{command(d.vocab.Checkout, "check the document out", arg(label))}, edits,
				[]string{command(d.vocab.Checkin, "check it in", choice("<path>"))})
		}
		todo = append(todo, d.onDocuments(e, steps(append(first, d.staged(e, f, edits...))...)))
	case order != "":
		todo = append(todo, d.onDocuments(e, steps(append(first, d.staged(e, f, order))...)))
	}
	return steps(todo...)
}

// orderLast lists a document that has no valid order key last. It is already
// listed after every document that has one.
func (d *doctor) orderLast(label string) string {
	return command(d.vocab.OrderLast, "list the document last in its directory", arg(label))
}

// checkOrder reports the documents of one directory that share an order key.
func (d *doctor) checkOrder(e *exam) []CheckResult {
	type place struct{ dir, key string }
	at := map[place][]viewFile{}
	var shared []place
	for _, f := range e.view.docs {
		key, _ := e.view.rows[f.ID].row[docformat.FieldOrder].Text()
		p := place{storeDir(f.path), key}
		// Copies that share an id share its row too.
		if !orderkey.Valid(key) || slices.ContainsFunc(at[p], func(o viewFile) bool { return o.ID == f.ID }) {
			continue
		}
		if at[p] = append(at[p], f); len(at[p]) == 2 {
			shared = append(shared, p)
		}
	}
	var out []CheckResult
	for _, p := range shared {
		files := at[p]
		labels := make([]string, len(files))
		for i, f := range files {
			labels[i] = e.label(f)
		}
		fix := d.onDocuments(e, d.orderFix(e, files))
		out = append(out, warning(CheckEqualOrderKeys, e.subject(p.dir),
			fmt.Sprintf("documents of one directory have the order key %s: %s", p.key, strings.Join(labels, ", ")),
			fix))
	}
	return out
}

// orderFix orders every document that shares a key except the first in path
// order, each just after the one before it, which keeps their present listing.
// Each one is finished, including its check-in, before the next starts, because
// a new key is chosen from the keys that are committed.
func (d *doctor) orderFix(e *exam, files []viewFile) string {
	one := func(before, f viewFile) string {
		label, first := d.rowTarget(e, f)
		if e.holder(f.ID, f.path) != nil && e.sharesName(f) {
			first = append([]string{settleName}, first...)
		}
		other, shared := d.commandName(e, before)
		if shared {
			first = append(first, "settle the documents that share the id "+other+", as their own result says")
		}
		cmd := command(d.vocab.OrderAfter, "list "+label+" just after "+other, arg(other), arg(label))
		return steps(append(first, d.staged(e, f, cmd))...)
	}
	if len(files) == 2 {
		return "order one of the documents again: " + one(files[0], files[1])
	}
	parts := make([]string, 0, len(files)-1)
	for i, f := range files[1:] {
		parts = append(parts, "for "+e.label(f)+", "+one(files[i], f))
	}
	return "order these documents again, one at a time, and finish each before the next, since a new key is chosen from the committed ones: " +
		strings.Join(parts, "; ")
}

// checkRelations reports each relation of the store's documents whose id is in no
// registered store. While any store's documents are not known, it only counts
// them.
func (d *doctor) checkRelations(e *exam) (out []CheckResult, unjudged int) {
	if e.view.cfg == nil {
		return nil, 0
	}
	unread := len(d.unreadStores()) > 0
	judged := map[string]bool{}
	for _, f := range e.view.docs {
		if f.ID == "" || judged[f.ID] {
			continue
		}
		judged[f.ID] = true
		for _, spec := range e.view.cfg.Schema {
			if spec.Type != docformat.FieldRelation {
				continue
			}
			seen := map[string]bool{}
			for _, item := range e.view.rows[f.ID].row[spec.Name].Items() {
				id, _ := item.Text()
				if !docaddress.IsID(id) || seen[id] || len(d.docs[id]) > 0 || d.unjudgedIDs[id] {
					continue
				}
				seen[id] = true
				if unread {
					unjudged++
					continue
				}
				label, first := d.rowTarget(e, f)
				if e.holder(f.ID, f.path) != nil && e.sharesName(f) {
					first = append([]string{settleName}, first...)
				}
				remove := command(d.vocab.MetaRemove, "remove "+id+" from "+spec.Name, arg(label), arg(spec.Name), arg(id))
				remove = d.onDocuments(e, steps(append(first, d.staged(e, f, remove))...))
				out = append(out, warning(CheckDanglingRelation, e.label(f),
					fmt.Sprintf("%s names %s, and this id is in no store registered on this machine", spec.Name, id),
					"ask the user whether the document still exists somewhere else; if it does, "+
						command(d.vocab.StoreRegister, "register that store", choice("<repo>"))+"; if it has been deleted, "+remove))
			}
		}
	}
	return out, unjudged
}

// unreadStores names the stores whose documents are not known.
func (d *doctor) unreadStores() []string {
	var out []string
	for _, e := range d.exams {
		if e.view == nil {
			out = append(out, e.st.AddressName)
		}
	}
	return out
}

func (d *doctor) unjudgedRelations(n int) []CheckResult {
	if n == 0 {
		return nil
	}
	return d.incomplete("", fmt.Sprintf("relations to documents that are in no store that was read (%d found)", n),
		errors.New("the documents of these stores could not be read: "+strings.Join(d.unreadStores(), ", ")))
}
