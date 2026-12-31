package docstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
)

// lack is the files that a read needs and whose blobs its store's clone does not
// hold. The zero lack is nothing.
type lack struct {
	st    Store
	files []treeFile
	// wanted is files the read can do without when they cannot be fetched.
	wanted []treeFile
	// spare is told why, when a fetch of wanted alone fails as a *fetchError,
	// and the read then runs again without them.
	spare func(cause error)
}

func (l lack) none() bool { return len(l.files) == 0 && len(l.wanted) == 0 }

// fetching runs read, and again after one fetch of whatever it lacked, until it
// lacks nothing. read holds no lock when it returns, so the head can have moved
// each time it starts. A host that rd, when not nil, found unreachable is not
// asked again.
func (s *Stores) fetching(ctx context.Context, rd *reading, read func() (lack, error)) error {
	type blob struct {
		repo repoKey
		id   string
	}
	fetched := map[blob]bool{}
	for {
		l, err := read()
		if err != nil || l.none() {
			return err
		}
		for _, f := range slices.Concat(l.files, l.wanted) {
			b := blob{l.st.repoKey, f.blob}
			if fetched[b] {
				return s.repo(l.st).unreadable(fmt.Errorf("it does not hold blob %s, which was just fetched", f.blob))
			}
			fetched[b] = true
		}
		err = rd.unavailable(l.st)
		if err == nil {
			err = s.fetch(ctx, l)
		}
		if _, failed := errors.AsType[*fetchError](err); failed && len(l.files) == 0 && l.spare != nil && ctx.Err() == nil {
			l.spare(err)
			continue
		}
		if err != nil {
			return err
		}
	}
}

// lacking returns which of the files that set gives the clone of st lacks, by
// asking nothing of the host. A read of content takes it first, for every file it
// will read, as git would otherwise fetch each blob on its own. One that does not
// may read config.cue at the head alone, which a clone always holds. A local store
// holds all it has, so set is not run for one. The caller holds the lock of the
// store's repository.
func (s *Stores) lacking(ctx context.Context, st Store, set func() ([]treeFile, error)) (lack, error) {
	if !st.hosted() {
		return lack{}, nil
	}
	files, err := set()
	if err != nil {
		return lack{}, err
	}
	files, err = s.repo(st).lacking(ctx, files)
	return lack{st: st, files: files}, err
}

// lacking returns the files whose blobs the repository does not hold, by path, and
// only the first of those with the same blob.
func (r repo) lacking(ctx context.Context, files []treeFile) ([]treeFile, error) {
	if len(files) == 0 {
		return nil, nil
	}
	var ids strings.Builder
	for _, f := range files {
		ids.WriteString(f.blob + "\n")
	}
	// Any other lookup of a missing blob makes git fetch it. --ignore-missing is
	// read before --stdin: without it, git before 2.45 fails on a missing id.
	out, err := r.read(ctx, strings.NewReader(ids.String()),
		"rev-list", "--objects", "--missing=print", "--ignore-missing", "--no-walk", "--stdin")
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		id, _, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		known[id] = true
	}
	var missing []treeFile
	for _, f := range slices.SortedFunc(slices.Values(files), func(a, b treeFile) int { return cmp.Compare(a.path, b.path) }) {
		if !known[f.blob] {
			known[f.blob] = true
			missing = append(missing, f)
		}
	}
	return missing, nil
}

// fetch fetches what l lacks in one batch. The caller holds no lock. A failure
// of the host or of the clone is a *fetchError, which a read can serve an older
// commit despite.
func (s *Stores) fetch(ctx context.Context, l lack) error {
	st := l.st
	host, err := s.hostedRepo(ctx, nil, st)
	if err != nil {
		return &fetchError{fmt.Errorf("fetch the content of store %s: %w", st.AddressName, err)}
	}
	files := slices.Concat(l.files, l.wanted)
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = f.blob
	}
	err = host.FetchObjects(ctx, s.layout.repoDir(st.repoKey), ids)
	if err == nil {
		return nil
	}
	// With no lock held, the store can be forgotten under the fetch.
	if reg, regErr := s.readRegistry(); regErr == nil && !reg.has(st.Key) {
		return errForgotten(st.Key).WithCause(err)
	}
	if missing, ok := errors.AsType[*githost.MissingObjectError](err); ok {
		return s.errLostBlob(st, files, missing)
	}
	return &fetchError{fmt.Errorf("fetch the content of store %s: %w", st.AddressName, cloneError(st.Repo, s.layout.repoDir(st.repoKey), err))}
}

// fetchError is a failed fetch that a read can serve older content despite: the
// host could not give the content, or the clone could not take it.
type fetchError struct{ err error }

func (e *fetchError) Error() string { return e.err.Error() }

func (e *fetchError) Unwrap() error { return e.err }

// errLostBlob is the error of a blob that the host does not hold either. Its fix
// first syncs, which follows a branch rewritten on the host. A branch that still
// names the blob needs it restored there, and a new clone only for what neither
// mends.
func (s *Stores) errLostBlob(st Store, files []treeFile, missing *githost.MissingObjectError) error {
	file := "the file"
	for _, f := range files {
		if f.blob == missing.ID {
			file = docformat.StoreDir + "/" + f.path
			break
		}
	}
	v := s.settings.Vocabulary
	return CodeStoreUnreadable.New(
		fmt.Sprintf("store %s cannot be read: neither its clone nor %s holds blob %s, the content of %s", st.AddressName, st.Repo, missing.ID, file),
		"the branch may have been rewritten on the host, which a sync follows: "+v.syncFix(st)+", then run the command again; "+
			"if the content is still missing, ask the user to restore "+file+" in "+st.Repo.String()+
			" from a copy of the repository that holds it, then run the command again; "+
			"if the sync fails, or what they restore differs from the lost content, take a new clone: "+v.recloneFix(st)).WithCause(missing)
}
