package docstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// syncRecord is what this machine knows of a hosted store's host: when its
// clone last synced, and this machine's last write to it. Its file is replaced
// whole, under the store's lock.
type syncRecord struct {
	// Synced is when the last sync that moved the clone's branch started, or
	// zero for never.
	Synced time.Time `json:"synced,omitzero"`
	Own    *ownWrite `json:"own_write,omitempty"`
}

// ownWrite is a write this machine made to a hosted store, which a read must
// not hide while the clone's branch lacks it. A later write's replaces it.
type ownWrite struct {
	Commit string `json:"commit"`
	// Uncertain reports that githost could not tell whether the write landed.
	Uncertain bool      `json:"uncertain,omitempty"`
	Made      time.Time `json:"made"`
}

// same reports whether o is the record of the same write.
func (w *ownWrite) same(o *ownWrite) bool {
	return w != nil && o != nil && w.Commit == o.Commit && w.Uncertain == o.Uncertain && w.Made.Equal(o.Made)
}

func (r syncRecord) validate() error {
	if r.Own == nil {
		return nil
	}
	if err := githost.ValidateObjectID(r.Own.Commit); err != nil {
		return fmt.Errorf("own write: %w", err)
	}
	if r.Own.Made.IsZero() {
		return errors.New("own write: no time")
	}
	return nil
}

// readSync reads a store's sync record. A store with none never synced.
func (s *Stores) readSync(key string) (syncRecord, error) {
	path := s.layout.syncFile(key)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return syncRecord{}, nil
	}
	if err != nil {
		return syncRecord{}, fmt.Errorf("docstore: read sync record: %w", err)
	}
	var rec syncRecord
	if err = json.Unmarshal(b, &rec); err == nil {
		err = rec.validate()
	}
	if err != nil {
		return syncRecord{}, fault.CodeConfigInvalid.New(fmt.Sprintf("the sync record %s is not valid: %v", path, err),
			"ask the user to delete "+path+", which the next sync of the store writes again").WithCause(err)
	}
	return rec, nil
}

// writeSync replaces a store's sync record. The caller holds the store's lock,
// or the store is not registered yet.
func (s *Stores) writeSync(key string, rec syncRecord) error {
	if err := rec.validate(); err != nil {
		return fmt.Errorf("docstore: encode sync record: %w", err)
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("docstore: encode sync record: %w", err)
	}
	if err := xdg.Ensure(s.layout.recordsDir(key)); err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	if err := atomicfile.Write(s.layout.syncFile(key), append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("docstore: write sync record: %w", err)
	}
	return nil
}

// SyncOutcome is how the sync of one store ended.
type SyncOutcome struct {
	// Store is the store as the sync left it: with its new address when the sync
	// found its repository renamed or transferred.
	Store Store
	// MovedFrom is the address the store's repository had before the sync found
	// it renamed or transferred, or the zero Repo.
	MovedFrom Repo
	// LastSync is when the store's clone last synced, as Sync left it. It is
	// zero for a local store.
	LastSync time.Time
	// Err is nil when the store's clone is at its host's head, or was moved past
	// it meanwhile, and holds every document, row, and config.cue there. A store
	// whose kind cannot be read there is synced, and Err says why its documents are
	// not served. A local store has nothing to sync, and never fails.
	Err error
}

// Sync brings the clone of each hosted store named, by name or alias, or of
// every registered store when none is, to the head of its host's default branch,
// whatever its sync TTL, and the store's index to the clone's head. A store
// whose outcome has no error can then be read with its host down.
//
// Every store is tried, and each one's failure is in its outcome: the error is
// only for what stopped them all, such as the end of ctx. It then carries the
// outcomes of the stores already tried, if any, with fault.WithResult. A failure
// after the clone's branch moved leaves it moved, and the sync time renewed.
func (s *Stores) Sync(ctx context.Context, stores ...string) (outcomes []SyncOutcome, err error) {
	ses, err := s.openSession(ctx, nil, s.pick(stores...))
	if err != nil {
		return nil, err
	}
	defer func() {
		err = join(err, ses.close())
		if err != nil && len(outcomes) > 0 {
			err = fault.WithResult(err, outcomes)
		}
	}()
	for _, st := range ses.covered {
		out := SyncOutcome{Store: st}
		if st.hosted() {
			var synced syncedHead
			synced, out.Err = s.syncClone(ctx, nil, st, 0)
			if synced.Store.Key != "" {
				out.Store, out.MovedFrom = synced.Store, synced.MovedFrom
			}
			if out.Err == nil {
				out.Err = ses.recovering(ctx, func() error { return ses.update(ctx, st) })
			}
			if ctx.Err() != nil && errors.Is(out.Err, ctx.Err()) {
				return outcomes, out.Err
			}
			rec, err := s.readSync(st.Key)
			out.LastSync, out.Err = rec.Synced, join(out.Err, err)
		}
		outcomes = append(outcomes, out)
	}
	return outcomes, nil
}

// syncedHead is where a sync found a hosted store's branch on its host. Its
// commit is in the clone, with the blob of config.cue there.
type syncedHead struct {
	// Branch is the host's default branch, as refs/heads/<name>.
	Branch string
	Head   string
	// Moved reports that the clone's branch is at Head. It is false when another
	// process moved the branch during the sync, which then left it there.
	Moved bool
	// Store is the store as the sync left its entry, once the host has said
	// which repository it is, with or without an error after that.
	Store Store
	// MovedFrom is the store's address before the sync found its repository
	// renamed or transferred, or the zero Repo.
	MovedFrom Repo
}

// syncClone brings the clone of a hosted store to the head of its host's default
// branch, without the store's index. It fetches the head's commit and its
// config.cue, but no other blob, and moves the clone's branch there from where
// it was before the first request to the host, renaming it when the host's
// default branch was renamed. A head whose config.cue is missing or invalid is
// synced like any other.
//
// A repository that the host has under another address, with the id the
// store's entry records, moves the entry and the clone's origin there before
// anything is fetched. One with another id is CodeRepoReplaced, and nothing is
// fetched from it. An entry with no id records the id of the one that answers.
//
// headWait, when not zero, bounds the reads of the host's branch and head,
// retries included. The host is the one rd holds, when rd is not nil. The error
// is githost's, or the clone's.
func (s *Stores) syncClone(ctx context.Context, rd *reading, st Store, headWait time.Duration) (out syncedHead, err error) {
	started := s.now()
	r := s.repo(st)
	var fromRef string
	var from githost.RefValue
	var own *ownWrite
	err = s.withStore(ctx, st.Key, func() error {
		var err error
		if fromRef, from, err = r.branch(ctx); err != nil {
			return r.unreadable(err)
		}
		rec, err := s.readSync(st.Key)
		own = rec.Own
		return err
	})
	if err != nil {
		return syncedHead{}, err
	}
	host, err := s.hostedRepo(ctx, rd, st)
	if err != nil {
		return syncedHead{}, fmt.Errorf("sync store %s: %w", st.AddressName, err)
	}
	at, err := s.hostHead(ctx, st, host, headWait)
	if err != nil {
		return syncedHead{}, fmt.Errorf("sync store %s: %w", st.AddressName, err)
	}
	if at.repo != st.Repo {
		was := st
		if st, err = s.adoptRepo(ctx, st, at.repo); err != nil {
			return syncedHead{}, fmt.Errorf("sync store %s: %w", was.AddressName, err)
		}
		if !st.Repo.same(was.Repo) {
			out.MovedFrom = was.Repo
		}
		if host, err = s.hostedRepo(ctx, rd, st); err != nil {
			return out, fmt.Errorf("sync store %s: %w", st.AddressName, err)
		}
	}
	out.Store = st
	branch, head := at.ref, at.head
	out.Branch, out.Head = branch, head

	var held bool
	err = s.withStore(ctx, st.Key, func() error {
		// Before the first fetch, and whether or not this sync moved the entry, as
		// a process that died between moving the entry and the origin left them
		// apart.
		if err := s.followEntry(ctx, r, st); err != nil {
			return err
		}
		commits, err := r.heldCommits(ctx, head)
		held = commits[head]
		return err
	})
	if err != nil {
		return out, err
	}
	if !held {
		if err := host.FetchCommits(ctx, r.dir, []string{head}); err != nil {
			return out, fmt.Errorf("sync store %s: %w", st.AddressName, s.hostError(st, err))
		}
	}
	// What moves the branch fetches its config.cue first, as a clone always holds it.
	err = s.fetching(ctx, nil, func() (lacked lack, err error) {
		err = s.withStore(ctx, st.Key, func() (err error) {
			lacked, err = s.lacking(ctx, st, func() ([]treeFile, error) { return r.file(ctx, head, docformat.ConfigFile) })
			return err
		})
		return lacked, err
	})
	if err != nil {
		return out, err
	}

	err = s.withStore(ctx, st.Key, func() error {
		ref, at, err := r.branch(ctx)
		if err != nil {
			return r.unreadable(err)
		}
		if ref != fromRef || at != from {
			return nil
		}
		if err := r.moveBranch(ctx, ref, from, branch, head); err != nil {
			return err
		}
		out.Moved = true
		rec, err := s.readSync(st.Key)
		if err != nil {
			return err
		}
		rec.Synced = started
		// Only a sync that read the host after the write can tell whether the host
		// holds it.
		if own.same(rec.Own) {
			contains, err := r.contains(ctx, head, own.Commit)
			if err != nil {
				return err
			}
			if !contains {
				rec.Own = nil
			}
		}
		return s.writeSync(st.Key, rec)
	})
	if err != nil {
		return out, err
	}
	return out, nil
}

// hostState is what one read of a host found: its repository's info, its
// default branch, and that branch's head.
type hostState struct {
	info githost.RepoInfo
	// repo is the store's repository as the host has it now: its id, and its
	// current address. It differs from the entry's when the entry has no id yet,
	// or the repository was renamed or transferred.
	repo Repo
	// ref is the default branch, as refs/heads/<name>.
	ref, head string
}

// moved reports whether the host has the store's repository under another
// address than the entry's.
func (h hostState) moved(st Store) bool { return !h.repo.same(st.Repo) }

// hostHead reads the host's default branch and its head, within wait when it is
// not zero. A branch with no commit is NOT_FOUND, and a repository whose id is
// not the entry's is CodeRepoReplaced, found before its refs are read. The
// caller names its own operation in the error, and acts on a repository that
// moved.
func (s *Stores) hostHead(ctx context.Context, st Store, host *githost.Host, wait time.Duration) (hostState, error) {
	caller := ctx
	if wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	fail := func(err error) (hostState, error) {
		if ctx.Err() != nil && caller.Err() == nil {
			err = fault.CodeUpstreamError.New(fmt.Sprintf("%s did not answer within %s", st.Repo, wait),
				"run the command again once the host can be reached").WithCause(err)
		}
		return hostState{}, s.hostError(st, err)
	}
	info, err := host.RepoInfo(ctx)
	if err != nil {
		return fail(err)
	}
	repo := st.Repo
	if info.ID != "" {
		if st.Repo.ID != "" && info.ID != st.Repo.ID {
			return hostState{}, s.errReplaced(st, info.ID)
		}
		repo = Repo{Host: st.Repo.Host, Owner: info.Owner, Name: info.Name, ID: info.ID}
	}
	branch := "refs/heads/" + info.DefaultBranch
	refs, err := host.ReadRefs(ctx, branch)
	if err != nil {
		return fail(err)
	}
	head := refs[branch]
	if head.IsAbsent() {
		return hostState{}, fault.CodeNotFound.New(
			fmt.Sprintf("the default branch %s of %s, which holds store %s, has no commit", info.DefaultBranch, st.Repo, st.AddressName),
			"ask the user whether the repository's default branch on the host is the one that holds the store")
	}
	return hostState{info: info, repo: repo, ref: branch, head: head.ID()}, nil
}

// errReplaced is the error of a store whose address on its host now holds the
// repository of id, another one.
func (s *Stores) errReplaced(st Store, id string) error {
	return CodeRepoReplaced.New(
		fmt.Sprintf("%s is no longer the repository of store %s: its id on the host is %s, and the store's is %s, so the store's repository was renamed, transferred, or deleted, and another took its address",
			st.Repo, st.AddressName, id, st.Repo.ID),
		"ask the user where the repository of store "+st.AddressName+" is now, then "+
			command(s.settings.Vocabulary.StoreRegister, "register that address", choice("<host>/<owner>/<repo>")),
	).WithDetails([2]string{"repo", st.Repo.String()}, [2]string{"repo_id", id}, [2]string{"store_repo_id", st.Repo.ID})
}

// followEntry points the clone r of a GitHub store's repository, from whose
// origin git fetches, at the address of st, its entry. The caller holds the
// store's lock.
func (s *Stores) followEntry(ctx context.Context, r repo, st Store) error {
	if st.Backend != BackendGitHub {
		return nil
	}
	urls, err := s.gitHub.URLs(st.Repo.Owner, st.Repo.Name)
	if err != nil {
		return fmt.Errorf("docstore: the address of %s: %w", st.Repo, err)
	}
	return r.setOrigin(ctx, urls[0])
}

// setOrigin sets the URL of the clone's origin remote, unless it is that already.
func (r repo) setOrigin(ctx context.Context, url string) error {
	out, err := r.read(ctx, nil, "config", "--get", "remote.origin.url")
	if err != nil || strings.TrimSpace(string(out)) == url {
		return err
	}
	_, err = r.read(ctx, nil, "config", "remote.origin.url", url)
	return err
}

// hostedRepo returns the host of a hosted store, as gitHubRepo does. It reaches no host.
func (s *Stores) hostedRepo(ctx context.Context, rd *reading, st Store) (*githost.Host, error) {
	if st.Backend != BackendGitHub {
		return nil, invalidArgument(fmt.Sprintf("store %s is hosted on %s, which this version cannot read", st.AddressName, st.Backend),
			"upgrade this tool, or name another store")
	}
	return s.gitHubRepo(ctx, rd, st.Repo)
}

// hostError is a host's error about a hosted store, with the fixes of a
// repository not found and of a clone that git could not write. With no lock
// held, the store can be forgotten under the request.
func (s *Stores) hostError(st Store, err error) error {
	if reg, regErr := s.readRegistry(); regErr == nil && !reg.has(st.Key) {
		return errForgotten(st.Key).WithCause(err)
	}
	return cloneError(st.Repo, s.layout.repoDir(st.Key), err)
}

// moveBranch moves the clone's branch ref from where it was to head, as branch.
// A branch of another name is created at head and named by HEAD before ref is
// removed, so that HEAD never names a missing branch. The caller holds the
// store's lock, and the clone holds head.
func (r repo) moveBranch(ctx context.Context, ref string, from githost.RefValue, branch, head string) error {
	if branch == ref {
		return r.updateRef(ctx, ref, from, head)
	}
	if _, err := r.run(ctx, nil, "update-ref", branch, head); err != nil {
		return r.unreadable(fmt.Errorf("create branch %s: %w", branch, err))
	}
	if _, err := r.run(ctx, nil, "symbolic-ref", "HEAD", branch); err != nil {
		return r.unreadable(fmt.Errorf("name branch %s: %w", branch, err))
	}
	if from.IsAbsent() {
		return nil
	}
	if _, err := r.run(ctx, nil, "update-ref", "-d", ref, from.ID()); err != nil {
		return r.unreadable(fmt.Errorf("remove branch %s: %w", ref, err))
	}
	return nil
}

// updateRef moves ref from where it was to commit, as git checks too.
func (r repo) updateRef(ctx context.Context, ref string, from githost.RefValue, commit string) error {
	line := "update " + ref + " " + commit + " " + from.ID() + "\n"
	if from.IsAbsent() {
		line = "create " + ref + " " + commit + "\n"
	}
	if _, err := r.run(ctx, strings.NewReader(line), "update-ref", "--stdin"); err != nil {
		return r.unreadable(fmt.Errorf("move branch %s: %w", ref, err))
	}
	return nil
}

// heldCommits returns which of ids are commits the clone holds. Any other lookup
// of a commit it lacks makes git fetch it.
func (r repo) heldCommits(ctx context.Context, ids ...string) (map[string]bool, error) {
	// --ignore-missing is read before --stdin: without it, git before 2.45 fails
	// on a missing id.
	out, err := r.read(ctx, strings.NewReader(strings.Join(ids, "\n")+"\n"),
		"rev-list", "--missing=print", "--ignore-missing", "--no-walk", "--stdin")
	if err != nil {
		return nil, err
	}
	held := make(map[string]bool, len(ids))
	for line := range strings.Lines(string(out)) {
		held[strings.TrimSuffix(line, "\n")] = true
	}
	return held, nil
}

// contains reports whether commit head, which the clone holds, is commit id or
// descends from it. A commit the clone lacks is in none of its history.
func (r repo) contains(ctx context.Context, head, id string) (bool, error) {
	if head == id {
		return true, nil
	}
	held, err := r.heldCommits(ctx, id)
	if err != nil || !held[id] {
		return false, err
	}
	_, err = r.run(ctx, nil, "merge-base", "--is-ancestor", id, head)
	if err == nil {
		return true, nil
	}
	// Exit status 1 is a commit that is not an ancestor.
	if exit, ok := errors.AsType[*gitcli.ExitError](err); ok && exit.ExitCode == 1 {
		return false, nil
	}
	return false, r.unreadable(err)
}

// hostedWrite is how a write to a hosted store's branch ended, for settleWrite.
type hostedWrite struct {
	// from is the commit the clone's branch was at, read before the write's first
	// request to the host.
	from string
	// commit is the commit written on this machine and sent.
	commit string
	// stored is the id the host stored commit under, when that is another.
	stored string
	// unresolved reports that githost could not tell whether the write landed.
	unresolved bool
}

// settleWrite moves the clone's branch after a write to the host, and records the
// write as this machine's own, so that no read hides it. The branch moves only
// to a commit the clone holds, from where the write found it, or from an
// ancestor of the written commit that another process moved it to meanwhile.
func (s *Stores) settleWrite(ctx context.Context, st Store, w hostedWrite) error {
	r := s.repo(st)
	return s.withStore(ctx, st.Key, func() error {
		own := &ownWrite{Commit: w.commit, Made: s.now()}
		switch {
		case w.unresolved:
			own.Uncertain = true
		case w.stored != "" && w.stored != w.commit:
			own.Commit = w.stored
		default:
			if err := r.follow(ctx, w.from, w.commit); err != nil {
				return err
			}
		}
		rec, err := s.readSync(st.Key)
		if err != nil {
			return err
		}
		rec.Own = own
		return s.writeSync(st.Key, rec)
	})
}

// follow moves the clone's branch to commit, which landed on the host on top of
// from, unless the branch already contains it or holds what the clone lacks.
func (r repo) follow(ctx context.Context, from, commit string) error {
	ref, at, err := r.branch(ctx)
	if err != nil {
		return r.unreadable(err)
	}
	held, err := r.heldCommits(ctx, commit)
	if err != nil || !held[commit] || at.IsAbsent() {
		return err
	}
	if at.ID() != from {
		if contains, err := r.contains(ctx, at.ID(), commit); err != nil || contains {
			return err
		}
		if behind, err := r.contains(ctx, commit, at.ID()); err != nil || !behind {
			return err
		}
	}
	return r.updateRef(ctx, ref, at, commit)
}

// dropIndexedWrite drops this machine's own write from a hosted store's record
// once the store's index is built at head, a commit that contains it: a read
// that cannot reach the clone's head serves that commit, or a later one. The
// caller holds the store's lock.
func (s *Stores) dropIndexedWrite(ctx context.Context, st Store, head string) error {
	if !st.hosted() {
		return nil
	}
	rec, err := s.readSync(st.Key)
	if err != nil || rec.Own == nil {
		return err
	}
	contains, err := s.repo(st).contains(ctx, head, rec.Own.Commit)
	if err != nil || !contains {
		return err
	}
	rec.Own = nil
	return s.writeSync(st.Key, rec)
}

// syncDue reports whether a read must sync a hosted store first: when its last
// sync is as old as its TTL, or the clone's branch lacks this machine's own write.
// It also returns when that last sync was, or zero for never.
func (s *Stores) syncDue(ctx context.Context, reg registry, st Store) (last time.Time, due bool, err error) {
	err = s.withStore(ctx, st.Key, func() error {
		rec, err := s.readSync(st.Key)
		if err != nil {
			return err
		}
		last = rec.Synced
		age := s.now().Sub(rec.Synced)
		if rec.Synced.IsZero() || age < 0 || age >= s.settings.syncTTL(s.settings.store(reg, st)) {
			due = true
			return nil
		}
		if rec.Own == nil {
			return nil
		}
		r := s.repo(st)
		head, err := r.head(ctx)
		if err != nil {
			return err
		}
		contains, err := r.contains(ctx, head, rec.Own.Commit)
		due = !contains
		return err
	})
	return last, due, err
}

// Notice says what an operation found of a hosted store that its caller is to
// tell the user: that it served the store's clone without bringing it to its
// host's head, and why, or that the store's repository was renamed or
// transferred, or both.
type Notice struct {
	// Store is the store, with its new address when its repository moved.
	Store Store
	// MovedFrom is the address the store's repository had until the operation
	// found it renamed or transferred, and moved the store's entry to
	// Store.Repo, or the zero Repo. A write that found it finishes through the
	// host's redirect from the old address, and its result keeps the store as
	// it found it; the next operation uses the new address.
	MovedFrom Repo
	// LastSync is when the clone last synced, or zero for never.
	LastSync time.Time
	// Cause is why the sync, or the fetch of the head's content, failed, or nil
	// when the operation was not served stale.
	Cause error
	// Commit is what the store was read at, or "" when the read could not reach
	// one.
	Commit string
	// Lacks is this machine's own write that Commit, or the clone when there is no
	// Commit, does not hold, or nil.
	Lacks *OwnWrite
}

// OwnWrite is a write this machine made to a hosted store.
type OwnWrite struct {
	Commit string
	// Uncertain reports that the write may not have landed, so that what lacks
	// it may lack it, not does.
	Uncertain bool
	Made      time.Time
}

// reading is what one read learns of the hosted stores it covers, across the
// sessions it opens.
type reading struct {
	// tried is the stores whose sync is no longer due in this read.
	tried map[string]bool
	// unasked is when each store, by key, last synced, for those served from the
	// clone because no sync was due. A store that the operation then syncs is
	// removed.
	unasked map[string]time.Time
	// causes is why each store was served without reaching its host's head.
	causes map[string]error
	// spared is the blobs, by store key, that the read does without.
	spared map[string]map[string]bool
	// unreached is why each host could not be reached, by name. The read asks
	// it nothing more, so that it waits for each such host once.
	unreached map[string]error
	// replaced is the error of each store, by key, whose address holds another
	// repository, from which the read fetches nothing.
	replaced map[string]error
	// hosts is the host of each repository that the operation has reached, by
	// address.
	hosts   map[Repo]*githost.Host
	notices []Notice
}

func newReading() *reading {
	return &reading{
		tried: map[string]bool{}, unasked: map[string]time.Time{}, causes: map[string]error{},
		spared: map[string]map[string]bool{}, unreached: map[string]error{}, replaced: map[string]error{},
		hosts: map[Repo]*githost.Host{},
	}
}

// mark records the host of st as unreachable when cause says so, and the store
// as replaced. A failure of one repository or token, such as NOT_FOUND, says
// nothing of the others.
func (rd *reading) mark(st Store, cause error) {
	if !st.hosted() {
		return
	}
	if _, ok := rd.unreached[st.Repo.Host]; !ok && hasCode(cause, fault.CodeUpstreamError) {
		rd.unreached[st.Repo.Host] = cause
	}
	if _, ok := rd.replaced[st.Key]; !ok && hasCode(cause, CodeRepoReplaced) {
		rd.replaced[st.Key] = cause
	}
}

// unavailable returns a *fetchError when the read found the host of st
// unreachable, or another repository at its address. A nil reading found
// neither.
func (rd *reading) unavailable(st Store) error {
	if rd == nil {
		return nil
	}
	if cause, ok := rd.replaced[st.Key]; ok {
		return &fetchError{cause}
	}
	if cause, ok := rd.unreached[st.Repo.Host]; ok {
		return &fetchError{cause}
	}
	return nil
}

// synced records that the operation synced a store after a lookup had served it
// from its clone.
func (rd *reading) synced(st Store) {
	if rd != nil {
		delete(rd.unasked, st.Key)
	}
}

// moved adds the notice of a store whose repository moved from the address from,
// or adds the move to the store's notice.
func (rd *reading) moved(st Store, from Repo) {
	if rd == nil || from == (Repo{}) {
		return
	}
	for i := range rd.notices {
		if n := &rd.notices[i]; n.Store.Key == st.Key {
			n.Store, n.MovedFrom = st, from
			return
		}
	}
	rd.notices = append(rd.notices, Notice{Store: st, MovedFrom: from})
}

// fail records why a store was not brought to its host's head. The first cause
// stays.
func (rd *reading) fail(key string, cause error) {
	if _, ok := rd.causes[key]; !ok && cause != nil {
		rd.causes[key] = cause
	}
}

func (rd *reading) spare(key string, files []treeFile) {
	if rd.spared[key] == nil {
		rd.spared[key] = map[string]bool{}
	}
	for _, f := range files {
		rd.spared[key][f.blob] = true
	}
}

// syncFirst syncs a hosted store when the read has not tried it yet and it is
// due, within the head wait for the host's head. A failure is the store's cause,
// which the read serves the clone despite, and the end of ctx stops the read.
func (rd *reading) syncFirst(ctx context.Context, s *Stores, reg registry, st Store) error {
	if !st.hosted() || rd.tried[st.Key] {
		return nil
	}
	rd.tried[st.Key] = true
	last, due, err := s.syncDue(ctx, reg, st)
	if err != nil {
		return err
	}
	if !due {
		rd.unasked[st.Key] = last
		return nil
	}
	if cause, ok := rd.unreached[st.Repo.Host]; ok {
		rd.fail(st.Key, cause)
		return nil
	}
	synced, cause := s.syncClone(ctx, rd, st, s.headWait)
	rd.moved(synced.Store, synced.MovedFrom)
	if cause != nil && ctx.Err() != nil {
		return cause
	}
	rd.fail(st.Key, cause)
	rd.mark(st, cause)
	return nil
}

// notice adds the notice of a store read at commit, when it has a cause and no
// notice with one yet. A notice of the store's move takes the cause.
func (rd *reading) notice(ctx context.Context, s *Stores, st Store, commit string) error {
	cause, ok := rd.causes[st.Key]
	if !ok {
		return nil
	}
	at := -1
	for i, n := range rd.notices {
		if n.Store.Key == st.Key {
			if n.Cause != nil {
				return nil
			}
			at, st = i, n.Store
		}
	}
	n := Notice{Store: st, Cause: cause, Commit: commit}
	if at >= 0 {
		n.MovedFrom = rd.notices[at].MovedFrom
	}
	err := s.withStore(ctx, st.Key, func() error {
		rec, err := s.readSync(st.Key)
		if err != nil {
			return err
		}
		n.LastSync = rec.Synced
		if rec.Own == nil {
			return nil
		}
		r, at, held := s.repo(st), commit, false
		if at == "" {
			// A clone whose head cannot be read is said to lack the write.
			if head, headErr := r.head(ctx); headErr == nil {
				at = head
			}
		}
		if at != "" {
			if held, err = r.contains(ctx, at, rec.Own.Commit); err != nil {
				return err
			}
		}
		if !held {
			n.Lacks = &OwnWrite{Commit: rec.Own.Commit, Uncertain: rec.Own.Uncertain, Made: rec.Own.Made}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if at >= 0 {
		rd.notices[at] = n
		return nil
	}
	rd.notices = append(rd.notices, n)
	return nil
}

// carry is a read's error with its result, which holds its notices, when it has
// any.
func carry(err error, result any, notices []Notice) error {
	if err == nil || len(notices) == 0 {
		return err
	}
	return fault.WithResult(err, result)
}
