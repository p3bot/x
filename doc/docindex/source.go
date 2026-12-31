package docindex

import (
	"context"
	"errors"
	"iter"
	"time"
)

// ErrNotAncestor is what a Source reports when the built-from commit is missing
// or not on the new head's first-parent chain. The index then does a full build.
var ErrNotAncestor = errors.New("built-from commit is not on the head's first-parent chain")

// Source supplies a store's history to the index. store is Store.Key.
type Source interface {
	// Changes yields the store's changes between since and head,
	// oldest first, along head's first-parent chain: each commit after since,
	// compared with its first parent, merge commits included, and the first
	// commit with the empty tree. An empty since is the whole chain. A rename
	// is a removal and a write. Applied in order, the changes end at exactly
	// head's tree. A since that is missing or off that chain is an error
	// wrapping ErrNotAncestor. An error ends the sequence.
	Changes(ctx context.Context, store, since, head string) iter.Seq2[Change, error]
	// Blobs returns the contents of the blobs named, keyed by id. Every id
	// requested must be present.
	Blobs(ctx context.Context, store string, ids []string) (map[string][]byte, error)
}

// Change is one path written or removed by one commit.
type Change struct {
	// Path is slash-separated and relative to the store's directory.
	Path    string
	Removed bool
	// Blob is the id of the content written; empty for a removal.
	Blob string
	// Author and Time are the commit's. Time is zero when it has no usable date.
	Author string
	Time   time.Time
}
