package docstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/orderkey"
	"github.com/p3bot/x/git/gitcli"
)

// treeFile is a regular file of a commit. Its path is relative to .docstore/.
type treeFile struct{ path, mode, blob string }

// same reports whether two commits hold the same file. The zero treeFile is no
// file.
func (f treeFile) same(o treeFile) bool { return f.path == o.path && f.blob == o.blob }

// tree is the regular files under .docstore/ at one commit, by path.
type tree map[string]treeFile

func (r repo) tree(ctx context.Context, commit string) (tree, error) {
	out, err := r.read(ctx, nil, "ls-tree", "-r", "-z", "--full-tree", commit, "--", docformat.StoreDir+"/")
	if err != nil {
		return nil, err
	}
	t := tree{}
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		meta, p, _ := strings.Cut(entry, "\t")
		f := strings.Fields(meta)
		if len(f) != 3 {
			return nil, r.unreadable(fmt.Errorf("ls-tree printed %q", entry))
		}
		if strings.HasPrefix(f[0], "100") {
			p = strings.TrimPrefix(p, docformat.StoreDir+"/")
			t[p] = treeFile{path: p, mode: f[0], blob: f[2]}
		}
	}
	return t, nil
}

// document returns the file of document id. A copy made outside docstore can
// repeat an id: the file at prefer then wins, and after it the first by path.
func (t tree) document(id, prefer string) (treeFile, bool) {
	var found treeFile
	for p, f := range t {
		c := docformat.Classify(p)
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

// holdsID reports whether a file or a row in the tree has the id.
func (t tree) holdsID(id string) bool {
	for p := range t {
		if c := docformat.Classify(p); c.ID == id || (c.Class == docformat.ClassNotContent && path.Base(p) == id+".cue") {
			return true
		}
	}
	return false
}

// named returns the document in dir, other than the file at self or document
// id, that has the name.
func (t tree) named(dir, name, id, self string) (treeFile, bool) {
	for p, f := range t {
		if path.Dir(p) != dir || p == self {
			continue
		}
		c := docformat.Classify(p)
		if (c.Class == docformat.ClassDocument && c.Name == name && c.ID != id) ||
			(c.Class == docformat.ClassUnregistered && path.Base(p) == name+".md") {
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
		if body, ok = t.document(rec.ID, ""); !ok {
			body = t[rec.Path]
		}
	case kindDocument, kindNew:
		body, _ = t.document(rec.ID, rec.Path)
	}
	if body.path == "" {
		return fileSet{}
	}
	set := fileSet{bodyKey: body}
	if rec.Kind == kindConfig {
		return set
	}
	for p, f := range t {
		c := docformat.Classify(p)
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
	blobs, err := source{r}.Blobs(ctx, "", ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(set))
	for i, key := range keys {
		out[key] = blobs[ids[i]]
	}
	return out, nil
}

// change is one file to write, or to remove, relative to .docstore/.
type change struct {
	path, mode string
	data       []byte
	remove     bool
}

const fileMode = "100644"

// withScratch runs f with a new empty directory, removed afterwards. The caller
// holds the store's lock, so whatever is there was left by a process that died.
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

// withChanges runs f with the path of a temporary index that holds commit's
// tree with the changes made to it. The caller holds the store's lock.
func (s *Stores) withChanges(ctx context.Context, st Store, commit string, changes []change, f func(index string) error) error {
	r := s.repo(st)
	var entries bytes.Buffer
	for _, c := range changes {
		mode, blob := "0", strings.Repeat("0", len(commit))
		if !c.remove {
			out, err := r.run(ctx, bytes.NewReader(c.data), "hash-object", "-w", "--no-filters", "--stdin")
			if err != nil {
				return fmt.Errorf("store %s: %w", c.path, err)
			}
			mode, blob = c.mode, strings.TrimSpace(string(out))
		}
		fmt.Fprintf(&entries, "%s %s\t%s/%s\x00", mode, blob, docformat.StoreDir, c.path)
	}
	return s.withScratch(st.Key, func(dir string) error {
		index := filepath.Join(dir, "index")
		for _, cmd := range []gitcli.Command{
			{Args: []string{"read-tree", commit}},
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

// commit writes a commit that makes the changes on top of parent, and returns
// its id. No ref names it yet. The caller holds the store's lock.
func (s *Stores) commit(ctx context.Context, st Store, parent string, changes []change, message string, author gitcli.Signature) (string, error) {
	r := s.repo(st)
	var id string
	err := s.withChanges(ctx, st, parent, changes, func(index string) error {
		tree, err := r.git.Run(ctx, gitcli.Command{Dir: r.dir, IndexFile: index, Args: []string{"write-tree", "--missing-ok"}})
		if err != nil {
			return fmt.Errorf("write the tree of store %s: %w", st.AddressName, err)
		}
		author.When = s.now()
		out, err := r.git.Run(ctx, gitcli.Command{
			Dir: r.dir, Args: []string{"commit-tree", strings.TrimSpace(string(tree)), "-p", parent},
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
		added, err := r.addedAt(ctx, head, rec.Path)
		if err != nil {
			return nil, err
		}
		if !added.IsZero() {
			created = added
		}
	}
	row[docformat.FieldCreated] = docformat.StringValue(created.Format(time.RFC3339))
	row[docformat.FieldChanged] = docformat.StringValue(s.now().Format(time.RFC3339))
	if _, staged := row[docformat.FieldOrder]; !staged {
		order, err := r.orderAfter(ctx, t, dir)
		if err != nil {
			return nil, err
		}
		row[docformat.FieldOrder] = docformat.StringValue(order)
	}
	return row, nil
}

// addedAt returns when the last commit to add the file at p was committed, or
// the zero time when that is no date a row can hold.
func (r repo) addedAt(ctx context.Context, head, p string) (time.Time, error) {
	out, err := r.read(ctx, nil, "log", "-1", "--no-renames", "--diff-filter=A", "--format=%ct%x00%cI", head,
		"--", ":(top,literal)"+docformat.StoreDir+"/"+p)
	if err != nil {
		return time.Time{}, err
	}
	unix, strict, _ := strings.Cut(strings.TrimSpace(string(out)), "\x00")
	if t := commitTime(unix, strict); t.Year() >= 1 && t.Year() <= 9999 {
		return t, nil
	}
	return time.Time{}, nil
}

// orderAfter returns a key after the last valid order key of the documents in
// dir. A row that does not decode has none.
func (r repo) orderAfter(ctx context.Context, t tree, dir string) (string, error) {
	rows := fileSet{}
	for p := range t {
		c := docformat.Classify(p)
		if c.Class != docformat.ClassDocument || path.Dir(p) != dir {
			continue
		}
		rowPath, err := docformat.RowPath(c.ID)
		if err != nil {
			return "", err
		}
		if f, ok := t[rowPath]; ok {
			rows[rowPath] = f
		}
	}
	contents, err := r.contents(ctx, rows)
	if err != nil {
		return "", err
	}
	last := ""
	for _, src := range contents {
		row, err := docformat.DecodeRow(src)
		if err != nil {
			continue
		}
		if key, ok := row[docformat.FieldOrder].Text(); ok && orderkey.Valid(key) {
			last = max(last, key)
		}
	}
	// The one valid key that cannot bound another sorts before every new one.
	if last == orderkey.SmallestInteger {
		last = ""
	}
	key, err := orderkey.KeyBetween(last, "")
	if err != nil {
		return "", errors.Join(fmt.Errorf("docstore: no order key follows the last in %q", dir), err)
	}
	return key, nil
}
