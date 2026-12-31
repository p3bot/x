package docindex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"iter"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/p3bot/x/doc/docformat"
)

// gone as an edit's content removes the path.
const gone = "\x00gone"

type edit map[string]string

type commit struct {
	parent string
	tree   map[string]string
	author string
	time   time.Time
}

// repo is an in-memory Source: commits with full trees, diffed against their
// first parent as git history is.
type repo struct {
	commits map[string]commit
	blobs   map[string]string
	// requested holds the ids of every Blobs call.
	requested [][]string
	// sinces holds the since of every Changes call.
	sinces []string
	// onBlobs runs once, inside the next Blobs call.
	onBlobs  func()
	blobsErr error
}

func newRepo() *repo {
	return &repo{commits: map[string]commit{}, blobs: map[string]string{}}
}

func blobID(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:10])
}

// commit applies e to the parent's tree and returns the new commit's id. Each
// commit has its own author and a later time than the one before.
func (r *repo) commit(parent string, e edit) string {
	n := len(r.commits) + 1
	id := fmt.Sprintf("c%03d", n)
	tree := maps.Clone(r.commits[parent].tree)
	if tree == nil {
		tree = map[string]string{}
	}
	for p, content := range e {
		if content == gone {
			delete(tree, p)
			continue
		}
		tree[p] = content
		r.blobs[blobID(content)] = content
	}
	r.commits[id] = commit{
		parent: parent,
		tree:   tree,
		author: fmt.Sprintf("author%d", n),
		time:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("", 10*3600)).Add(time.Duration(n) * time.Minute),
	}
	return id
}

func (r *repo) Changes(_ context.Context, _, since, head string) iter.Seq2[Change, error] {
	r.sinces = append(r.sinces, since)
	return func(yield func(Change, error) bool) {
		var chain []string
		id := head
		for ; id != "" && id != since; id = r.commits[id].parent {
			chain = append(chain, id)
		}
		if id != since {
			yield(Change{}, fmt.Errorf("since %s: %w", since, ErrNotAncestor))
			return
		}
		for _, id := range slices.Backward(chain) {
			c := r.commits[id]
			before := r.commits[c.parent].tree
			paths := slices.Collect(maps.Keys(before))
			paths = append(paths, slices.Collect(maps.Keys(c.tree))...)
			slices.Sort(paths)
			for _, p := range slices.Compact(paths) {
				old, had := before[p]
				now, has := c.tree[p]
				if had == has && old == now {
					continue
				}
				change := Change{Path: p, Removed: !has, Author: c.author, Time: c.time}
				if has {
					change.Blob = blobID(now)
				}
				if !yield(change, nil) {
					return
				}
			}
		}
	}
}

func (r *repo) Blobs(_ context.Context, _ string, ids []string) (map[string][]byte, error) {
	r.requested = append(r.requested, slices.Clone(ids))
	if f := r.onBlobs; f != nil {
		r.onBlobs = nil
		f()
	}
	if r.blobsErr != nil {
		return nil, r.blobsErr
	}
	out := map[string][]byte{}
	for _, id := range ids {
		out[id] = []byte(r.blobs[id])
	}
	return out, nil
}

// Fixture ids.
const (
	idA = "aaaaaaaaaa"
	idB = "bbbbbbbbbb"
	idC = "cccccccccc"
	idD = "dddddddddd"
	idE = "eeeeeeeeee"
)

var document = docformat.StoreKind{Name: "document", Extension: ".md", Syntax: docformat.SyntaxMarkdown}

var alpha = Store{Key: "k-alpha", Name: "alpha", Kind: document}
var bravo = Store{Key: "k-bravo", Name: "bravo", Kind: document}

func rowPath(t testing.TB, id string) string {
	t.Helper()
	p, err := docformat.RowPath(id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func openIndex(t testing.TB, path string) *Index {
	t.Helper()
	x, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := x.Close(); err != nil {
			t.Error(err)
		}
	})
	return x
}

func newIndex(t testing.TB) *Index {
	t.Helper()
	return openIndex(t, filepath.Join(t.TempDir(), "index.db"))
}

func update(t testing.TB, x *Index, s Store, head string, r *repo) {
	t.Helper()
	if err := x.Update(t.Context(), s, head, r); err != nil {
		t.Fatal(err)
	}
}

// built returns a fresh index of one store at head.
func built(t testing.TB, s Store, head string, r *repo) *Index {
	t.Helper()
	x := newIndex(t)
	update(t, x, s, head, r)
	return x
}
