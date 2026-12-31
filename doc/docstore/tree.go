package docstore

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
)

// treeFile is a file of a commit, regular unless it comes from entries. Its path
// is relative to dir, the store's directory in that commit.
type treeFile struct{ dir, path, mode, blob string }

// same reports whether two commits hold the same file of a store, which the move of
// its directory does not change. The zero treeFile is no file.
func (f treeFile) same(o treeFile) bool { return f.path == o.path && f.blob == o.blob }

// rooted is the file's path from the top of the repository.
func (f treeFile) rooted() string { return point{dir: f.dir}.path(f.path) }

// tree is the regular files of a store at one commit, by path.
type tree map[string]treeFile

func (r repo) tree(ctx context.Context, at point) (tree, error) {
	entries, err := r.entries(ctx, at)
	if err != nil {
		return nil, err
	}
	t, _ := splitRegular(entries)
	return t, nil
}

// splitRegular returns the regular files of entries, and the rest, such as
// symlinks and submodules, which no read of a store sees.
func splitRegular(entries []treeFile) (t tree, irregular []treeFile) {
	t = tree{}
	for _, f := range entries {
		if isRegular(f.mode) {
			t[f.path] = f
		} else {
			irregular = append(irregular, f)
		}
	}
	return t, irregular
}

// entries returns everything in the store's directory at a commit but directories,
// in git's order.
func (r repo) entries(ctx context.Context, at point) ([]treeFile, error) {
	out, err := r.read(ctx, nil, "ls-tree", "-r", "-z", "--full-tree", at.commit, "--", pathspec(at.path("")))
	if err != nil {
		return nil, err
	}
	return r.parseTree(out, at.dir)
}

// parseTree reads what ls-tree -z printed of dir, or of the root for "".
func (r repo) parseTree(out []byte, dir string) ([]treeFile, error) {
	var entries []treeFile
	top := ""
	if dir != "" {
		top = point{dir: dir}.path("")
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		meta, p, _ := strings.Cut(entry, "\t")
		f := strings.Fields(meta)
		if len(f) != 3 {
			return nil, r.unreadable(fmt.Errorf("ls-tree printed %q", entry))
		}
		entries = append(entries, treeFile{dir: dir, path: strings.TrimPrefix(p, top), mode: f[0], blob: f[2]})
	}
	return entries, nil
}

// indexedFiles returns the files that an index build reads at head, the documents,
// which have the extension ext, and the rows, and config.cue. The index does not read that, but a reader of the
// commit the index was built at does, and then finds it in the clone.
func indexedFiles(ctx context.Context, r repo, ext docformat.Extension, head point) ([]treeFile, error) {
	t, err := r.tree(ctx, head)
	if err != nil {
		return nil, err
	}
	var files []treeFile
	for p, f := range t {
		switch c := ext.Classify(p); c.Class {
		case docformat.ClassDocument, docformat.ClassUnregistered:
			files = append(files, f)
		case docformat.ClassNotContent:
			if p == docformat.ConfigFile || isRow(p) {
				files = append(files, f)
			}
		case docformat.ClassAttachment, docformat.ClassInvalid, docformat.ClassOwnerless:
		}
	}
	return files, nil
}

// isRow reports whether p is where the row of some id is kept.
func isRow(p string) bool {
	row, err := docformat.RowPath(strings.TrimSuffix(path.Base(p), ".cue"))
	return err == nil && row == p
}

// misplacedRow is the row files of one id that are not where its row is kept, so
// that no read sees them.
type misplacedRow struct {
	paths []string
	// held reports that the id also has a row where it is kept.
	held bool
}

// misplacedRows returns the misplaced row files, by id. It needs no blob, so a
// hosted clone can lack them.
func (t tree) misplacedRows() map[string]misplacedRow {
	out := map[string]misplacedRow{}
	for _, p := range sortedKeys(t) {
		id, isCue := strings.CutSuffix(path.Base(p), ".cue")
		if !isCue || !strings.HasPrefix(p, docformat.MetaDir+"/") {
			continue
		}
		row, err := docformat.RowPath(id)
		if err != nil || row == p {
			continue
		}
		m := out[id]
		m.paths = append(m.paths, p)
		_, m.held = t[row]
		out[id] = m
	}
	return out
}

// rowInPlace refuses to go on when the only row of document id in the tree is
// misplaced: a read would show the document without its metadata, and a write
// would start a second row. A read or a write of metadata asks it of the head
// alone, since the row base of a checkout can be older than the move that
// corrects this. again is what to do after that move.
func (s *Stores) rowInPlace(st Store, t tree, id, label, again string) error {
	m := t.misplacedRows()[id]
	if len(m.paths) == 0 || m.held {
		return nil
	}
	row, err := docformat.RowPath(id)
	if err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	file := t[m.paths[0]]
	at, want := shown(file.rooted()), shown(point{dir: file.dir}.path(row))
	return CodeSchemaInvalid.New(fmt.Sprintf("the metadata of %s is at %s, where it is not read, and not at %s", label, at, want),
		"ask the user to move "+at+" to "+want+" "+s.byGit(st)+", then "+again)
}

// attachments returns the attachments of doc by filename, as files does.
func (t tree) attachments(doc Document) fileSet {
	set := t.files(record{Kind: kindDocument, ID: doc.ID, Path: doc.Path})
	delete(set, bodyKey)
	return set
}

// described returns the files that the metadata of doc is read from: its row and
// config.cue, which it needs, and its attachments, whose sizes git tells only
// from their blobs, which it can do without.
func (t tree) described(doc Document) (need, want []treeFile, err error) {
	if f, ok := t[docformat.ConfigFile]; ok {
		need = append(need, f)
	}
	if doc.ID == "" {
		return need, nil, nil
	}
	row, err := docformat.RowPath(doc.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("docstore: %w", err)
	}
	if f, ok := t[row]; ok {
		need = append(need, f)
	}
	return need, slices.Collect(maps.Values(t.attachments(doc))), nil
}

// document returns the file of document id, in a store whose documents have the
// extension ext. A copy made outside docstore can
// repeat an id: the file at prefer then wins, and after it the first by path.
func (t tree) document(ext docformat.Extension, id, prefer string) (treeFile, bool) {
	var found treeFile
	for p, f := range t {
		c := ext.Classify(p)
		if c.Class != docformat.ClassDocument || c.ID != id {
			continue
		}
		if p == prefer {
			return f, true
		}
		if found.path == "" || p < found.path {
			found = f
		}
	}
	return found, found.path != ""
}

// namesDocument reports whether a file in the tree has the id and is not named as
// an attachment, which is all that can be told of a document while the store's
// kind is not known.
func (t tree) namesDocument(id string) bool {
	for p := range t {
		if idOf(p) == id && !isAttachment(p) {
			return true
		}
	}
	return false
}

// holdsID reports whether a file or a row in the tree has the id.
func (t tree) holdsID(id string) bool {
	for p := range t {
		if idOf(p) == id || (strings.HasPrefix(p, docformat.MetaDir+"/") && path.Base(p) == id+".cue") {
			return true
		}
	}
	return false
}

// named returns the document in dir, other than the file at self or document
// id, that has the name.
func (t tree) named(ext docformat.Extension, dir, name, id, self string) (treeFile, bool) {
	for p, f := range t {
		if path.Dir(p) != dir || p == self {
			continue
		}
		c := ext.Classify(p)
		if (c.Class == docformat.ClassDocument && c.Name == name && c.ID != id) ||
			(c.Class == docformat.ClassUnregistered && ext.Stem(path.Base(p)) == name) {
			return f, true
		}
	}
	return treeFile{}, false
}

// bodyKey is the key of a checkout's document, or config file, in a fileSet.
const bodyKey = ""

// fileSet is the files one checkout edits: its body, whose name can change,
// under bodyKey, and the document's attachments by filename.
type fileSet map[string]treeFile

// files returns what the checkout edits as the tree holds it, empty when the
// tree does not hold its body. The attachment beside the document wins over one
// of the same name filed elsewhere.
func (t tree) files(rec record) fileSet {
	var body treeFile
	switch rec.Kind {
	case kindConfig:
		body = t[docformat.ConfigFile]
	case kindUnregistered:
		var ok bool
		if body, ok = t.document(rec.ext(), rec.ID, ""); !ok {
			body = t[rec.Path]
		}
	case kindDocument, kindNew:
		body, _ = t.document(rec.ext(), rec.ID, rec.Path)
	}
	if body.path == "" {
		return fileSet{}
	}
	set := fileSet{bodyKey: body}
	if rec.Kind == kindConfig {
		return set
	}
	for p, f := range t {
		c := rec.ext().Classify(p)
		if c.Class != docformat.ClassAttachment || c.ID != rec.ID {
			continue
		}
		base, dir := path.Base(p), path.Dir(body.path)
		held, ok := set[base]
		if !ok || path.Dir(p) == dir || (path.Dir(held.path) != dir && p < held.path) {
			set[base] = f
		}
	}
	return set
}

// contents reads the files of a set, by key.
func (r repo) contents(ctx context.Context, set fileSet) (map[string][]byte, error) {
	if len(set) == 0 {
		return map[string][]byte{}, nil
	}
	keys := make([]string, 0, len(set))
	ids := make([]string, 0, len(set))
	for key, f := range set {
		keys, ids = append(keys, key), append(ids, f.blob)
	}
	blobs, err := source{repo: r}.Blobs(ctx, "", ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(set))
	for i, key := range keys {
		out[key] = blobs[ids[i]]
	}
	return out, nil
}

// change is one file to write, or to remove, in the store's directory.
type change struct {
	path, mode string
	data       []byte
	// blob is a blob the repository holds, written in place of data.
	blob   string
	remove bool
}

const fileMode = "100644"

// withScratch runs f with a new empty directory, removed afterwards. The caller
// holds the lock of the store's repository, or is creating the store and alone
// knows its key, so whatever is there was left by a process that died.
func (s *Stores) withScratch(key string, f func(dir string) error) (err error) {
	root := s.layout.scratchDir(key)
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("docstore: clear scratch directory: %w", err)
	}
	if err := xdg.Ensure(root); err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	defer func() { err = join(err, os.RemoveAll(root)) }()
	dir, err := os.MkdirTemp(root, "")
	if err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	return f(dir)
}

// withChanges runs f with the path of a temporary index that holds the whole tree
// of a commit, with the changes made to the store there. An empty commit is the
// empty tree. The caller may use withScratch.
func (s *Stores) withChanges(ctx context.Context, st Store, at point, changes []change, f func(index string) error) error {
	r := s.repo(st)
	var entries bytes.Buffer
	for _, c := range changes {
		mode, blob := "0", strings.Repeat("0", len(at.commit))
		switch {
		case c.remove:
		case c.blob != "":
			mode, blob = c.mode, c.blob
		default:
			out, err := r.run(ctx, bytes.NewReader(c.data), "hash-object", "-w", "--no-filters", "--stdin")
			if err != nil {
				return fmt.Errorf("store %s: %w", c.path, err)
			}
			mode, blob = c.mode, strings.TrimSpace(string(out))
		}
		fmt.Fprintf(&entries, "%s %s\t%s\x00", mode, blob, at.path(c.path))
	}
	start := at.commit
	if start == "" {
		start = "--empty"
	}
	return s.withScratch(st.Key, func(dir string) error {
		index := filepath.Join(dir, "index")
		for _, cmd := range []gitcli.Command{
			{Args: []string{"read-tree", start}},
			{Args: []string{"update-index", "-z", "--index-info"}, Stdin: &entries},
		} {
			cmd.Dir, cmd.IndexFile = r.dir, index
			if _, err := r.git.Run(ctx, cmd); err != nil {
				return fmt.Errorf("build the index of store %s: %w", st.AddressName, err)
			}
		}
		return f(index)
	})
}

// commit writes a commit that makes the changes to the store on top of parent, a
// head, or the first commit of a history when parent is empty, and returns its id.
// No ref names it yet. The caller may use withScratch.
func (s *Stores) commit(ctx context.Context, st Store, parent string, changes []change, message string, author gitcli.Signature) (string, error) {
	r := s.repo(st)
	var id string
	err := s.withChanges(ctx, st, st.at(parent), changes, func(index string) error {
		tree, err := r.git.Run(ctx, gitcli.Command{Dir: r.dir, IndexFile: index, Args: []string{"write-tree", "--missing-ok"}})
		if err != nil {
			return fmt.Errorf("write the tree of store %s: %w", st.AddressName, err)
		}
		author.When = s.now()
		args := []string{"commit-tree", strings.TrimSpace(string(tree))}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		out, err := r.git.Run(ctx, gitcli.Command{
			Dir: r.dir, Args: args,
			Stdin: strings.NewReader(message), Author: &author, Committer: &author,
		})
		if err != nil {
			return fmt.Errorf("write the commit of store %s: %w", st.AddressName, err)
		}
		id = strings.TrimSpace(string(out))
		return nil
	})
	return id, err
}

// firstRow builds the row that a document's first checkin writes on head, from
// the row staged for it, if any.
func (s *Stores) firstRow(ctx context.Context, st Store, rec record, head string, t tree, dir string) (docformat.Row, error) {
	row := docformat.Row{}
	if rec.StagedRow != "" {
		var err error
		if row, err = docformat.DecodeRow([]byte(rec.StagedRow)); err != nil {
			return nil, fmt.Errorf("docstore: the row staged for %s is not valid: %w", rec.ID, err)
		}
	}
	r := s.repo(st)
	created := s.now()
	if rec.Kind == kindUnregistered {
		added, err := r.addedAt(ctx, st.at(head), rec.Path)
		if err != nil {
			return nil, err
		}
		if !added.IsZero() {
			created = added
		}
	}
	row[docformat.FieldCreated] = docformat.StringValue(created.Format(time.RFC3339))
	touch(row, s.now())
	if _, staged := row[docformat.FieldOrder]; !staged {
		keys, err := r.orderKeys(ctx, t, rec.ext(), dir, rec.ID)
		if err != nil {
			return nil, err
		}
		order, err := keys.last("")
		if err != nil {
			return nil, err
		}
		row[docformat.FieldOrder] = docformat.StringValue(order)
	}
	return row, nil
}

// addedAt returns when the last commit to add the store's file p was committed, or
// the zero time when that is no date a row can hold.
func (r repo) addedAt(ctx context.Context, head point, p string) (time.Time, error) {
	out, err := r.read(ctx, nil, "log", "-1", "--no-renames", "--diff-filter=A", "--format=%ct%x00%cI", head.commit,
		"--", pathspec(head.path(p)))
	if err != nil {
		return time.Time{}, err
	}
	unix, strict, _ := strings.Cut(strings.TrimSpace(string(out)), "\x00")
	if t := commitTime(unix, strict); t.Year() >= 1 && t.Year() <= 9999 {
		return t, nil
	}
	return time.Time{}, nil
}
