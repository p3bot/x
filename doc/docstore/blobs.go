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
}

func (l lack) none() bool { return len(l.files) == 0 }

// fetching runs read, and again after one fetch of whatever it lacked, until it
// lacks nothing. read holds no lock when it returns, so the head can have moved
// each time it starts.
func (s *Stores) fetching(ctx context.Context, read func() (lack, error)) error {
	type blob struct{ store, id string }
	fetched := map[blob]bool{}
	for {
		l, err := read()
		if err != nil || l.none() {
			return err
		}
		for _, f := range l.files {
			b := blob{l.st.Key, f.blob}
			if fetched[b] {
				return s.repo(l.st).unreadable(fmt.Errorf("it does not hold blob %s, which was just fetched", f.blob))
			}
			fetched[b] = true
		}
		if err := s.fetch(ctx, l); err != nil {
			return err
		}
	}
}

// lacking returns which of the files that set gives the clone of st lacks, by
// asking nothing of the host. A read of content takes it first, for every file it
// will read, as git would otherwise fetch each blob on its own. One that does not
// may read config.cue at the head alone, which a clone always holds. A local store
// holds all it has, so set is not run for one. The caller holds the store's lock.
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

// fetch fetches what l lacks in one batch. The caller holds no lock.
func (s *Stores) fetch(ctx context.Context, l lack) error {
	st := l.st
	if st.Backend != BackendGitHub {
		return invalidArgument(fmt.Sprintf("store %s is hosted on %s, which this version cannot read", st.AddressName, st.Backend),
			"upgrade this tool, or name another store")
	}
	host, err := s.gitHubRepo(ctx, st.Repo)
	if err != nil {
		return fmt.Errorf("fetch the content of store %s: %w", st.AddressName, err)
	}
	ids := make([]string, len(l.files))
	for i, f := range l.files {
		ids[i] = f.blob
	}
	err = host.FetchObjects(ctx, s.layout.repoDir(st.Key), ids)
	if err == nil {
		return nil
	}
	// With no lock held, the store can be forgotten under the fetch.
	if reg, regErr := s.readRegistry(); regErr == nil && !reg.has(st.Key) {
		return errForgotten(st.Key).WithCause(err)
	}
	if missing, ok := errors.AsType[*githost.MissingObjectError](err); ok {
		return s.errLostBlob(l, missing)
	}
	return fmt.Errorf("fetch the content of store %s: %w", st.AddressName, repoError(st.Repo, err))
}

// errLostBlob is the error of a blob that the host does not hold either. Its fix
// first takes a new clone, for a branch rewritten on the host, since nothing else
// moves this one. A branch that still names the blob needs it restored there: a
// new clone would lack it too, and its register fails when the blob is config.cue.
func (s *Stores) errLostBlob(l lack, missing *githost.MissingObjectError) error {
	st, file := l.st, "the file"
	for _, f := range l.files {
		if f.blob == missing.ID {
			file = docformat.StoreDir + "/" + f.path
			break
		}
	}
	return CodeStoreUnreadable.New(
		fmt.Sprintf("store %s cannot be read: neither its clone nor %s holds blob %s, the content of %s", st.AddressName, st.Repo, missing.ID, file),
		"the branch may have been rewritten on the host, so take a new clone of it: "+s.settings.Vocabulary.reregisterFix(st)+
			"; if the register fails or the content is still missing, ask the user to restore "+
			file+" in "+st.Repo.String()+" from a copy of the repository that holds it, then run the command again, "+
			"or the register command if it failed; if what they restore differs from the lost content, "+
			"forget and register the store again").WithCause(missing)
}
