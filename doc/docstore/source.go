package docstore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"time"

	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// source reads the history of a store in one directory of its repository, for
// docindex.
type source struct {
	repo repo
	dir  string
}

// Changes implements docindex.Source.
func (src source) Changes(ctx context.Context, _, since, head string) iter.Seq2[docindex.Change, error] {
	return func(yield func(docindex.Change, error) bool) {
		changes, err := src.repo.changes(ctx, src.dir, since, head)
		if err != nil {
			yield(docindex.Change{}, err)
			return
		}
		for _, c := range changes {
			if !yield(c, nil) {
				return
			}
		}
	}
}

// Blobs implements docindex.Source.
func (src source) Blobs(ctx context.Context, _ string, ids []string) (map[string][]byte, error) {
	objects, err := src.repo.objects(ctx, ids)
	if err != nil {
		return nil, err
	}
	blobs := make(map[string][]byte, len(ids))
	for i, o := range objects {
		if o.Kind != "blob" {
			return nil, src.repo.unreadable(fmt.Errorf("it has no blob %s", ids[i]))
		}
		blobs[ids[i]] = o.Body
	}
	return blobs, nil
}

func (r repo) changes(ctx context.Context, dir, since, head string) ([]docindex.Change, error) {
	if since == head {
		return nil, nil
	}
	pairs, err := r.firstParents(ctx, since, head)
	if err != nil {
		return nil, err
	}
	// A line of a commit and a parent has diff-tree compare just those two, so
	// a merge is compared with its first parent only.
	top := point{dir: dir}.path("")
	out, err := r.read(ctx, strings.NewReader(pairs), "diff-tree", "--stdin", "--root", "-r", "-z", "--raw",
		"--no-renames", "--no-abbrev", "--format=%H%x00%ct%x00%cI%x00%an", "--", pathspec(top))
	if err != nil {
		return nil, err
	}
	return parseChanges(string(out), top)
}

// firstParents lists head's first-parent chain after since, oldest first, one
// commit and its first parent on a line. An empty since is the whole chain.
func (r repo) firstParents(ctx context.Context, since, head string) (string, error) {
	args := []string{"rev-list", "--first-parent", "--reverse", "--parents", head}
	if since != "" {
		if githost.ValidateObjectID(since) != nil {
			return "", docindex.ErrNotAncestor
		}
		args = append(args, "^"+since)
	}
	out, err := r.read(ctx, nil, args...)
	if _, exited := errors.AsType[*gitcli.ExitError](err); exited && since != "" {
		found, findErr := r.objects(ctx, []string{since})
		if findErr == nil && found[0].Kind != "commit" {
			return "", fmt.Errorf("%w: %s is not in the repository", docindex.ErrNotAncestor, since)
		}
	}
	if err != nil {
		return "", err
	}
	var pairs strings.Builder
	oldest := ""
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		commit, parent := f[0], ""
		if len(f) > 1 {
			parent = f[1]
		}
		if pairs.Len() == 0 {
			oldest = parent
		}
		pairs.WriteString(strings.TrimSpace(commit+" "+parent) + "\n")
	}
	// since is on the chain only when the oldest commit after it is its child.
	if since != "" && oldest != since {
		return "", docindex.ErrNotAncestor
	}
	return pairs.String(), nil
}

// parseChanges reads diff-tree's output: for each commit with changes, the
// four fields of its format, then for each change ":<mode> <mode> <id> <id>
// <status>" and its path, every one ended by a NUL. Each path starts with top.
func parseChanges(out, top string) ([]docindex.Change, error) {
	var changes []docindex.Change
	var author string
	var when time.Time
	tokens := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if out == "" {
		return nil, nil
	}
	for len(tokens) > 0 {
		raw, isChange := strings.CutPrefix(strings.TrimPrefix(tokens[0], "\n"), ":")
		if !isChange {
			if len(tokens) < 4 {
				return nil, fmt.Errorf("diff-tree printed a short commit: %q", tokens)
			}
			when, author, tokens = commitTime(tokens[1], tokens[2]), tokens[3], tokens[4:]
			continue
		}
		f := strings.Fields(raw)
		if len(f) != 5 || len(tokens) < 2 {
			return nil, fmt.Errorf("diff-tree printed a malformed change: %q", tokens[0])
		}
		c := docindex.Change{
			Path:   strings.TrimPrefix(tokens[1], top),
			Author: author,
			Time:   when,
		}
		// Only a regular file is content: a symlink or a submodule holds no
		// document, and one that replaces a file removes it.
		if strings.HasPrefix(f[1], "100") {
			c.Blob = f[3]
		} else {
			c.Removed = true
		}
		changes = append(changes, c)
		tokens = tokens[2:]
	}
	return changes, nil
}

// commitTime is the committer's time, in the committer's zone when it is one
// that RFC 3339 can write. A date that git cannot read is the zero time: git
// keeps such a commit, and its content is still good.
func commitTime(unix, strict string) time.Time {
	seconds, err := strconv.ParseInt(unix, 10, 64)
	if err != nil {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, strict); err == nil && t.Unix() == seconds {
		return t
	}
	return time.Unix(seconds, 0).UTC()
}
