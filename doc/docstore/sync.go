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

// syncRecord is what this machine knows of a hosted repository's host: when its
// clone last synced, and this machine's last write to it, whichever store that
// was to. Its file is replaced whole, under the repository's lock.
type syncRecord struct {
	// Synced is when the last sync that moved the clone's branch started, or
	// zero for never.
	Synced time.Time `json:"synced,omitzero"`
	Own    *ownWrite `json:"own_write,omitempty"`
}

// ownWrite is a write this machine made to a hosted repository, which a read must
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

// readSync reads a repository's sync record. One with none never synced.
func (s *Stores) readSync(key repoKey) (syncRecord, error) {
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
			"ask the user to delete "+path+", which the next sync of the repository writes again").WithCause(err)
	}
	return rec, nil
}

// writeSync replaces a repository's sync record. The caller holds the
// repository's lock.
func (s *Stores) writeSync(key repoKey, rec syncRecord) error {
	if err := rec.validate(); err != nil {
		return fmt.Errorf("docstore: encode sync record: %w", err)
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("docstore: encode sync record: %w", err)
	}
	if err := xdg.Ensure(s.layout.repoStateDir(key)); err != nil {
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
	// whose kind cannot be read there, or that its directory no longer holds, is
	// synced, and Err says why its documents are not served. A local store has
	// nothing to sync, and never fails.
	Err error
}

// Synced is the result of Sync.
type Synced struct {
	// Stores is how the sync of each store ended.
	Stores []SyncOutcome
	// Unregistered is the stores in the repositories synced that are not registered
	// on this machine, copies of registered ones included, by repository and
	// directory. Sync adds none.
	Unregistered []UnregisteredStore
	// UnregisteredErr is why Unregistered may lack the stores of some repositories,
	// which it names, or nil.
	UnregisteredErr error
}

// UnregisteredStore is a store that a repository holds and this machine does not
// have registered, as where another machine created it, it was forgotten here, or
// its directory was copied.
type UnregisteredStore struct {
	Repo      Repo
	Name      string
	Directory string
	Kind      docformat.StoreKind
	// Fix says that adding the store is for the user to decide, as it may have been
	// left out on purpose, and how to add it. For one that a registration would
	// refuse for what the repository holds, it is the fix of that refusal.
	Fix string
}

// Sync brings the clone of each hosted store named, by name or alias, or of
// every registered store when none is, to the head of its host's default branch,
// whatever its sync TTL, and the store's index to the clone's head. A store
// whose outcome has no error can then be read with its host down. Stores of one
// repository share its clone, which is synced once for them all. The result also
// names each other store that the repositories hold, a broken one excepted.
//
// Every store is tried, and each one's failure is in its outcome: the error is
// only for what stopped them all, such as the end of ctx. It then carries the
// Synced of the stores already tried, if any, with fault.WithResult. A failure
// after the clone's branch moved leaves it moved, and the sync time renewed.
func (s *Stores) Sync(ctx context.Context, stores ...string) (all Synced, err error) {
	ses, err := s.openSession(ctx, nil, s.pick(stores...))
	if err != nil {
		return Synced{}, err
	}
	defer func() {
		err = join(err, ses.close())
		if err != nil && len(all.Stores) > 0 {
			err = fault.WithResult(err, all)
		}
	}()
	type repoSync struct {
		syncedHead
		err error
	}
	synced := map[repoKey]repoSync{}
	for _, st := range ses.covered {
		out := SyncOutcome{Store: st}
		if st.hosted() {
			repo, done := synced[st.repoKey]
			if !done {
				repo.syncedHead, repo.err = s.syncClone(ctx, nil, st, 0)
				synced[st.repoKey] = repo
				if repo.err == nil {
					left, err := s.unregistered(ctx, repo.Store, repo.Head)
					if err != nil && ctx.Err() != nil {
						return all, err
					}
					all.Unregistered = append(all.Unregistered, left...)
					all.UnregisteredErr = join(all.UnregisteredErr, err)
				}
			}
			if out.Err = repo.err; repo.Store.Key != "" {
				out.Store.Repo, out.MovedFrom = repo.Store.Repo, repo.MovedFrom
			}
			if out.Err == nil {
				out.Err = ses.recovering(ctx, func() error { return ses.update(ctx, st) })
			}
			if ctx.Err() != nil && errors.Is(out.Err, ctx.Err()) {
				return all, out.Err
			}
			rec, err := s.readSync(st.repoKey)
			out.LastSync, out.Err = rec.Synced, join(out.Err, err)
		}
		all.Stores = append(all.Stores, out)
	}
	return all, nil
}

// unregistered returns the stores that the repository of st holds at head, and that
// are not registered here. A registered one that was moved is not among them, while
// no other directory has its name, as a registration then follows it.
func (s *Stores) unregistered(ctx context.Context, st Store, head string) ([]UnregisteredStore, error) {
	configs, err := s.findIn(ctx, st, head)
	if err != nil {
		return nil, err
	}
	reg, err := s.readRegistry()
	if err != nil {
		return nil, err
	}
	var out []UnregisteredStore
	for _, c := range configs {
		if !c.Store || c.err != nil {
			continue
		}
		if held, ok := reg.inRepoNamed(st.repoKey, c.Name); ok {
			if configs.hold(held) {
				if held.Directory == c.dir {
					continue
				}
			} else if len(configs.named(c.Name)) == 1 {
				continue
			}
		}
		fix := s.settings.Vocabulary.addFix(st.Repo)
		if refused, ok := errors.AsType[*fault.Error](s.refuseHeld(reg, st.repoKey, st.Repo, c, configs)); ok {
			fix = refused.Fix()
		}
		out = append(out, UnregisteredStore{Repo: st.Repo, Name: c.Name, Directory: c.dir, Kind: c.cfg.Kind, Fix: fix})
	}
	return out, nil
}

// syncedHead is where a sync found a hosted store's branch on its host. Its
// commit is in the clone, with the config.cue of each store registered there.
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

// syncClone brings the clone of a hosted store's repository to the head of its
// host's default branch, for every store in it and without their indexes. It
// fetches the head's commit and the config.cue there of each registered store, but
// no other blob, and moves the clone's branch there from where it was before the
// first request to the host, renaming it when the host's default branch was
// renamed. A head where one of these is missing or invalid is synced like any
// other.
//
// A repository that the host has under another address, with the id the
// repository's entry records, moves the entry and the clone's origin there before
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
	err = s.withRepo(ctx, st, func() error {
		var err error
		if fromRef, from, err = r.branch(ctx); err != nil {
			return r.unreadable(err)
		}
		rec, err := s.readSync(st.repoKey)
		own = rec.Own
		return err
	})
	if err != nil {
		return syncedHead{}, err
	}
	at, st, host, movedFrom, err := s.reachRepo(ctx, rd, st, headWait)
	out.MovedFrom = movedFrom
	if err != nil {
		return out, fmt.Errorf("sync %s: %w", st.Repo, err)
	}
	out.Store = st
	branch, head := at.ref, at.head
	out.Branch, out.Head = branch, head

	var held bool
	err = s.withRepo(ctx, st, func() error {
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
			return out, fmt.Errorf("sync %s: %w", st.Repo, s.hostError(st, err))
		}
	}
	err = s.fetching(ctx, nil, func() (lacked lack, err error) {
		err = s.withRepo(ctx, st, func() error {
			// Asked in the same hold of the lock as the move, since a store can be
			// registered while the host is asked for the others' configs.
			reg, err := s.readRegistry()
			if err != nil {
				return err
			}
			files, err := r.lackingConfigs(ctx, reg.inRepo(st.repoKey), head)
			if lacked = (lack{st: st, files: files}); err != nil || !lacked.none() {
				return err
			}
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
			rec, err := s.readSync(st.repoKey)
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
			return s.writeSync(st.repoKey, rec)
		})
		return lacked, err
	})
	return out, err
}

// reachRepo reads the head of a hosted store's branch on its host, as hostHead
// does, and has the store's entry follow a repository that moved. It returns the
// store as that left it, the host of its address now, and the address it moved
// from, or the zero Repo. The caller holds no lock.
func (s *Stores) reachRepo(ctx context.Context, rd *reading, st Store, headWait time.Duration) (at hostState, now Store, host *githost.Host, movedFrom Repo, err error) {
	if host, err = s.hostedRepo(ctx, rd, st); err != nil {
		return hostState{}, st, nil, Repo{}, err
	}
	if at, err = s.hostHead(ctx, st, host, headWait); err != nil || at.repo == st.Repo {
		return at, st, host, Repo{}, err
	}
	if now, err = s.adoptRepo(ctx, st, at.repo); err != nil {
		return hostState{}, st, nil, Repo{}, err
	}
	if !now.Repo.same(st.Repo) {
		movedFrom = st.Repo
	}
	host, err = s.hostedRepo(ctx, rd, now)
	return at, now, host, movedFrom, err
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
// repository's lock.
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
	if reg, regErr := s.readRegistry(); regErr == nil && !reg.hasRepo(st.repoKey) {
		return errForgotten(st.Key).WithCause(err)
	}
	return cloneError(st.Repo, s.layout.repoDir(st.repoKey), err)
}

// moveBranch moves the clone's branch ref from where it was to head, as branch.
// A branch of another name is created at head and named by HEAD before ref is
// removed, so that HEAD never names a missing branch. The caller holds the
// repository's lock, and the clone holds head.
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

// contains reports whether commit head is commit id or descends from it. A
// commit the clone lacks is in none of its history, and has none itself.
func (r repo) contains(ctx context.Context, head, id string) (bool, error) {
	if head == id {
		return true, nil
	}
	held, err := r.heldCommits(ctx, id, head)
	if err != nil || !held[id] || !held[head] {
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
// to a commit the clone holds, with the config.cue there of each registered store,
// from where the write found it, or from an ancestor of the written commit that
// another process moved it to meanwhile. Otherwise the next read syncs, as the
// branch lacks the write.
func (s *Stores) settleWrite(ctx context.Context, st Store, w hostedWrite) error {
	r := s.repo(st)
	return s.withRepo(ctx, st, func() error {
		own := &ownWrite{Commit: w.commit, Made: s.now()}
		switch {
		case w.unresolved:
			own.Uncertain = true
		case w.stored != "" && w.stored != w.commit:
			own.Commit = w.stored
		default:
			reg, err := s.readRegistry()
			if err != nil {
				return err
			}
			if err := r.follow(ctx, reg.inRepo(st.repoKey), w.from, w.commit); err != nil {
				return err
			}
		}
		rec, err := s.readSync(st.repoKey)
		if err != nil {
			return err
		}
		rec.Own = own
		return s.writeSync(st.repoKey, rec)
	})
}

// follow moves the clone's branch to commit, which landed on the host on top of
// from, unless the branch already contains it or the clone lacks it, or the
// config.cue of one of stores there, all those registered in the repository.
func (r repo) follow(ctx context.Context, stores []Store, from, commit string) error {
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
	if lacked, err := r.lackingConfigs(ctx, stores, commit); err != nil || len(lacked) > 0 {
		return err
	}
	return r.updateRef(ctx, ref, at, commit)
}

// dropIndexedWrite drops this machine's own write from the record of st's
// repository once the index of every registered store there is built at a commit
// that contains it: a read that cannot reach the clone's head serves the commit of
// its own store's index, or a later one. A store that was never indexed has none
// to serve, so it is not waited for. The caller holds the repository's lock.
func (ses *session) dropIndexedWrite(ctx context.Context, st Store) error {
	s := ses.stores
	if !st.hosted() {
		return nil
	}
	rec, err := s.readSync(st.repoKey)
	if err != nil || rec.Own == nil {
		return err
	}
	// Read again, as a store may have been registered since the session began.
	reg, err := s.readRegistry()
	if err != nil {
		return err
	}
	r := s.repo(st)
	for _, peer := range reg.inRepo(st.repoKey) {
		built, err := ses.index.Built(ctx, peer.Key)
		if err != nil {
			return err
		}
		if built.Commit == "" {
			continue
		}
		if contains, err := r.contains(ctx, built.Commit, rec.Own.Commit); err != nil || !contains {
			return err
		}
	}
	rec.Own = nil
	return s.writeSync(st.repoKey, rec)
}

// syncDue reports whether a read must sync the repository of a hosted store
// first: when its last sync is as old as ttl, or the clone's branch lacks this
// machine's own write. It also returns when that last sync was, or zero for never.
func (s *Stores) syncDue(ctx context.Context, st Store, ttl time.Duration) (last time.Time, due bool, err error) {
	err = s.withStore(ctx, st, func() error {
		rec, err := s.readSync(st.repoKey)
		if err != nil {
			return err
		}
		last = rec.Synced
		age := s.now().Sub(rec.Synced)
		if rec.Synced.IsZero() || age < 0 || age >= ttl {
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

// Notice says what an operation found of a store that its caller is to tell the
// user: that it served a hosted store's clone without bringing it to its host's
// head, and why, that it left a store of any backend out, and why, or that a
// hosted store's repository was renamed or transferred, which can come with either.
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
	// Cause is why the sync, or the fetch of the head's content, failed, or why the
	// store was left out, or nil when it was neither served stale nor left out.
	Cause error
	// LeftOut reports that the operation answered without the store, so its
	// documents may be missing from the answer. LastSync, Commit, and Lacks are then
	// not set.
	LeftOut bool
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

// reading is what one read learns of the hosted stores it covers, and of their
// repositories, across the sessions it opens.
type reading struct {
	// tried is the repositories whose sync is no longer due in this read.
	tried map[repoKey]bool
	// unasked is the repositories served from the clone because no sync was due.
	// One that the operation then syncs is removed.
	unasked map[repoKey]unasked
	// unsynced is why the sync of each repository failed, and causes why the
	// content of each store, by key, was served without reaching its host's head.
	unsynced map[repoKey]error
	causes   map[string]error
	// spared is the blobs, by store key, that the read does without.
	spared map[string]map[string]bool
	// unreached is why each host could not be reached, by name. The read asks
	// it nothing more, so that it waits for each such host once.
	unreached map[string]error
	// replaced is the error of each repository whose address holds another, from
	// which the read fetches nothing.
	replaced map[repoKey]error
	// hosts is the host of each repository that the operation has reached, by
	// address.
	hosts map[Repo]*githost.Host
	// relocated is where the read found each repository that moved.
	relocated map[repoKey]Repo
	notices   []Notice
}

// unasked is a repository whose last sync was younger than age, the least sync TTL
// that the read has judged it by.
type unasked struct {
	last time.Time
	age  time.Duration
}

func newReading() *reading {
	return &reading{
		tried: map[repoKey]bool{}, unasked: map[repoKey]unasked{}, unsynced: map[repoKey]error{}, causes: map[string]error{},
		spared: map[string]map[string]bool{}, unreached: map[string]error{}, replaced: map[repoKey]error{}, relocated: map[repoKey]Repo{},
		hosts: map[Repo]*githost.Host{},
	}
}

// mark records the host of st as unreachable when cause says so, and its
// repository as replaced. A failure of one repository or token, such as
// NOT_FOUND, says nothing of the others.
func (rd *reading) mark(st Store, cause error) {
	if !st.hosted() {
		return
	}
	if _, ok := rd.unreached[st.Repo.Host]; !ok && hasCode(cause, fault.CodeUpstreamError) {
		rd.unreached[st.Repo.Host] = cause
	}
	if _, ok := rd.replaced[st.repoKey]; !ok && hasCode(cause, CodeRepoReplaced) {
		rd.replaced[st.repoKey] = cause
	}
}

// unavailable returns a *fetchError when the read found the host of st
// unreachable, or another repository at its address. A nil reading found
// neither.
func (rd *reading) unavailable(st Store) error {
	if rd == nil {
		return nil
	}
	if cause, ok := rd.replaced[st.repoKey]; ok {
		return &fetchError{cause}
	}
	if cause, ok := rd.unreached[st.Repo.Host]; ok {
		return &fetchError{cause}
	}
	return nil
}

// synced records that the operation synced the repository of st after a lookup
// had served it from its clone.
func (rd *reading) synced(st Store) {
	if rd == nil {
		return
	}
	if _, served := rd.unasked[st.repoKey]; served {
		rd.tried[st.repoKey] = true
		delete(rd.unasked, st.repoKey)
	}
}

// moved adds the notice of a store whose repository moved from the address from,
// or adds the move to the store's notice. The read reports the move once, with
// the store whose sync found it.
func (rd *reading) moved(st Store, from Repo) {
	if rd == nil || from == (Repo{}) {
		return
	}
	rd.relocated[st.repoKey] = st.Repo
	for i := range rd.notices {
		if n := &rd.notices[i]; n.Store.Key == st.Key {
			n.Store, n.MovedFrom = st, from
			return
		}
	}
	rd.notices = append(rd.notices, Notice{Store: st, MovedFrom: from})
}

// cause is why st was served without reaching its host's head, or nil.
func (rd *reading) cause(st Store) error {
	if err := rd.unsynced[st.repoKey]; err != nil {
		return err
	}
	return rd.causes[st.Key]
}

// fail records why the content of a store's head could not be had. The first
// cause stays.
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

// syncFirst syncs the repository of a hosted store when the read has not tried it
// yet and its last sync is as old as ttl, within the head wait for the host's
// head. A failure is the cause for every store there, which the read serves the
// clone despite, and the end of ctx stops the read.
func (rd *reading) syncFirst(ctx context.Context, s *Stores, st Store, ttl time.Duration) error {
	key := st.repoKey
	if !st.hosted() || rd.tried[key] {
		return nil
	}
	if served, ok := rd.unasked[key]; ok && served.age <= ttl {
		return nil
	}
	last, due, err := s.syncDue(ctx, st, ttl)
	if err != nil {
		return err
	}
	if !due {
		rd.unasked[key] = unasked{last: last, age: ttl}
		return nil
	}
	rd.tried[key] = true
	delete(rd.unasked, key)
	if cause, ok := rd.unreached[st.Repo.Host]; ok {
		rd.unsynced[key] = cause
		return nil
	}
	synced, cause := s.syncClone(ctx, rd, st, s.headWait)
	rd.moved(synced.Store, synced.MovedFrom)
	if cause == nil {
		return nil
	}
	if ctx.Err() != nil {
		return cause
	}
	rd.unsynced[key] = cause
	rd.mark(st, cause)
	return nil
}

// notice adds the notice of a store read at commit, when it has a cause and no
// notice with one yet. A notice of the store's move takes the cause.
func (rd *reading) notice(ctx context.Context, s *Stores, st Store, commit string) error {
	cause := rd.cause(st)
	if cause == nil {
		return nil
	}
	if repo, moved := rd.relocated[st.repoKey]; moved {
		st.Repo = repo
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
	err := s.withStore(ctx, st, func() error {
		rec, err := s.readSync(st.repoKey)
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

// leftOut adds the notice of a store that the read answered without. A notice of
// the store's move takes it.
func (rd *reading) leftOut(st Store, cause error) {
	n := Notice{Store: st, Cause: cause, LeftOut: true}
	for i, was := range rd.notices {
		if was.Store.Key == st.Key {
			n.Store, n.MovedFrom = was.Store, was.MovedFrom
			rd.notices[i] = n
			return
		}
	}
	if repo, moved := rd.relocated[st.repoKey]; moved {
		n.Store.Repo = repo
	}
	rd.notices = append(rd.notices, n)
}

// carry is a read's error with its result, which holds its notices, when it has
// any.
func carry(err error, result any, notices []Notice) error {
	if err == nil || len(notices) == 0 {
		return err
	}
	return fault.WithResult(err, result)
}
