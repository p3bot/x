package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/xdg"

	"github.com/p3bot/x/git/githost"
)

// ReplacedClone is the result of ReplaceClone.
type ReplacedClone struct {
	// Store is the store named, with its new address when its repository was
	// found renamed or transferred.
	Store Store
	// MovedFrom is the address the repository had before that, or the zero Repo.
	MovedFrom Repo
	// Path is the clone.
	Path string
}

// ReplaceClone replaces the clone of a hosted store, which store names by its
// name or alias, with a new one from its host, and rebuilds the index of every
// store in the repository from it. It is the repair of a clone that is damaged or
// gone. The stores stay registered, with their aliases, settings, and checkouts.
//
// The new clone first gets the config.cue of every store, and what the checkouts
// were made from. Where the host no longer holds that, the error is CHECKED_OUT,
// naming the checkout. A store that is gone from its directory does not stop it, and
// then fails as before. A local
// store's repository is its only copy, and is refused with INVALID_ARGUMENT.
//
// A failure leaves the old clone in place, unless it came after the replacement:
// it then carries the ReplacedClone with fault.WithResult. After a process died
// on the way, running it again finishes the repair. Another operation on the
// repository that runs meanwhile can fail, and can be run again.
func (s *Stores) ReplaceClone(ctx context.Context, store string) (ReplacedClone, error) {
	out, err := s.replaceClone(ctx, store)
	if err != nil && out.Store != (Store{}) {
		err = landed(fmt.Sprintf("the clone of store %s is replaced", out.Store.AddressName), err, s.settings.Vocabulary.savedFix(out.Store))
		err = fault.WithResult(err, out)
	}
	return out, err
}

// replaceClone is ReplaceClone. It returns a ReplacedClone with any error after
// the new clone is in place.
func (s *Stores) replaceClone(ctx context.Context, store string) (out ReplacedClone, err error) {
	var st Store
	ses, err := s.openSession(ctx, nil, func(reg registry) (_ []Store, err error) {
		if st, err = s.findStore(reg, store); err != nil {
			return nil, err
		}
		if !st.hosted() {
			dir := s.layout.repoDir(st.repoKey)
			return nil, invalidArgument(
				fmt.Sprintf("store %s is local, so its repository at %s is its only copy, and not a clone that can be replaced", st.AddressName, dir),
				"ask the user to check the repository, and to restore it from a backup if it is damaged")
		}
		return reg.inRepo(st.repoKey), nil
	})
	if err != nil {
		return ReplacedClone{}, err
	}
	defer func() { err = join(err, ses.close()) }()

	c := &cloneSwap{stores: s, started: s.now()}
	if _, c.st, c.host, c.movedFrom, err = s.reachRepo(ctx, nil, st, 0); err != nil {
		return ReplacedClone{}, fmt.Errorf("replace the clone of %s: %w", st.Repo, err)
	}
	peers, err := c.run(ctx)
	if peers == nil {
		return ReplacedClone{}, err
	}
	out = ReplacedClone{Store: c.st, MovedFrom: c.movedFrom, Path: s.layout.repoDir(st.repoKey)}
	for _, peer := range peers {
		// An update would start from a commit that the new clone can lack.
		err = join(err, ses.recovering(ctx, func() error { return ses.rebuild(ctx, peer) }))
	}
	return out, err
}

// cloneSwap puts a new clone in the place of a hosted repository's.
type cloneSwap struct {
	stores *Stores
	st     Store
	host   *githost.Host
	// movedFrom is the address of the repository before the host was asked, when
	// that differs from its address now.
	movedFrom Repo
	// started is before the first request to the host.
	started time.Time
}

// run makes the new clone and swaps it in. It returns the stores of the
// repository once the new clone is in place, with an error or without.
func (c *cloneSwap) run(ctx context.Context) (peers []Store, err error) {
	s := c.stores
	if err := xdg.Ensure(s.layout.reposDir()); err != nil {
		return nil, fmt.Errorf("docstore: %w", err)
	}
	dir, err := os.MkdirTemp(s.layout.reposDir(), cloneDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("docstore: %w", err)
	}
	// Once the swap is done, this finds nothing.
	defer func() { err = join(err, os.RemoveAll(dir)) }()
	if err := c.host.Clone(ctx, dir); err != nil {
		return nil, cloneError(c.st.Repo, s.layout.reposDir(), err)
	}

	r := s.cloneAt(c.st.Repo, dir)
	old := dir + "-old"
	fetched := map[string]bool{}
	for {
		var need cloneNeed
		err := s.withRepo(ctx, c.st, func() error {
			reg, err := s.readRegistry()
			if err != nil {
				return err
			}
			stores := reg.inRepo(c.st.repoKey)
			if need, err = s.cloneNeeds(ctx, r, stores); err != nil || !need.none() {
				return err
			}
			if err := c.capSynced(); err != nil {
				return err
			}
			if err := swapDirs(dir, s.layout.repoDir(c.st.repoKey), old); err != nil {
				return fmt.Errorf("docstore: replace the clone: %w", err)
			}
			peers = stores
			return nil
		})
		if peers != nil {
			return peers, join(err, os.RemoveAll(old))
		}
		if err != nil {
			return nil, err
		}
		for _, id := range need.ids() {
			if fetched[id] {
				return nil, r.unreadable(fmt.Errorf("it does not hold %s, which was just fetched", id))
			}
			fetched[id] = true
		}
		if err := c.fetch(ctx, dir, need); err != nil {
			return nil, err
		}
	}
}

// capSynced keeps the sync record from claiming more than the new clone holds,
// when another process synced the old one since this began. Whichever clone is in
// place when the process dies, the record is true of it. The caller holds the
// repository's lock.
func (c *cloneSwap) capSynced() error {
	rec, err := c.stores.readSync(c.st.repoKey)
	if err != nil || !rec.Synced.After(c.started) {
		return err
	}
	rec.Synced = c.started
	return c.stores.writeSync(c.st.repoKey, rec)
}

// swapDirs moves what is at to, if anything, to old, and from to to. A failure
// leaves to as it was.
func swapDirs(from, to, old string) error {
	err := os.Rename(to, old)
	gone := errors.Is(err, fs.ErrNotExist)
	if err != nil && !gone {
		return err
	}
	if err = os.Rename(from, to); err != nil && !gone {
		err = join(err, os.Rename(old, to))
	}
	return err
}

// cloneNeed is what a new clone lacks, by object id, with the checkout that was
// made from each, or nil for the config.cue that a clone always holds.
type cloneNeed struct {
	commits, blobs map[string]*checkout
}

func (n cloneNeed) none() bool { return len(n.commits) == 0 && len(n.blobs) == 0 }

func (n cloneNeed) ids() []string {
	return slices.Concat(slices.Sorted(maps.Keys(n.commits)), slices.Sorted(maps.Keys(n.blobs)))
}

// cloneNeeds returns what the new clone r of the repository of stores must hold
// and does not: the config.cue of each store at its branch, and the commits, files,
// and rows that a checkout reads with no step that would fetch them. The blobs are known
// only once no commit is missing. The caller holds the repository's lock, so no
// checkout changes meanwhile.
func (s *Stores) cloneNeeds(ctx context.Context, r repo, stores []Store) (cloneNeed, error) {
	type use struct {
		co *checkout
		at point
		// rec is the checkout's record as it is, or will be, at that commit.
		rec record
	}
	var uses []use
	for _, st := range stores {
		recs, err := s.records(st.Key)
		if err != nil {
			return cloneNeed{}, err
		}
		for _, rec := range recs {
			co := &checkout{st: st, rec: rec, dir: s.layout.copyDir(st.Key, rec)}
			uses = append(uses, use{co, rec.base(), rec}, use{co, rec.rowBase(), rec})
			if p := rec.Pending; p != nil {
				uses = append(uses, use{co, p.head(), record{Kind: p.Kind, ID: rec.ID, Path: p.Path}})
			}
		}
	}
	// A checkout that never finished starting has no base.
	uses = slices.DeleteFunc(uses, func(u use) bool { return u.at == point{} })

	need := cloneNeed{commits: map[string]*checkout{}, blobs: map[string]*checkout{}}
	if len(uses) > 0 {
		for _, u := range uses {
			need.commits[u.at.commit] = u.co
		}
		held, err := r.heldCommits(ctx, slices.Sorted(maps.Keys(need.commits))...)
		if err != nil {
			return cloneNeed{}, err
		}
		maps.DeleteFunc(need.commits, func(id string, _ *checkout) bool { return held[id] })
		if len(need.commits) > 0 {
			return need, nil
		}
	}

	head, err := r.head(ctx)
	if err != nil {
		return cloneNeed{}, err
	}
	files, err := r.lackingConfigs(ctx, stores, head)
	if err != nil {
		return cloneNeed{}, err
	}
	owners := map[string]*checkout{}
	for _, u := range uses {
		t, err := r.tree(ctx, u.at)
		if err != nil {
			return cloneNeed{}, err
		}
		reads := slices.Collect(maps.Values(t.files(u.rec)))
		if u.rec.ID != "" {
			row, err := t.row(u.rec.ID)
			if err != nil {
				return cloneNeed{}, err
			}
			reads = append(reads, row...)
		}
		for _, f := range reads {
			owners[f.blob] = u.co
		}
		files = append(files, reads...)
	}
	missing, err := r.lacking(ctx, files)
	if err != nil {
		return cloneNeed{}, err
	}
	for _, f := range missing {
		need.blobs[f.blob] = owners[f.blob]
	}
	return need, nil
}

// fetch fetches what the new clone in dir lacks. The caller holds no lock.
func (c *cloneSwap) fetch(ctx context.Context, dir string, need cloneNeed) error {
	err := c.host.FetchCommits(ctx, dir, slices.Sorted(maps.Keys(need.commits)))
	if err == nil {
		err = c.host.FetchObjects(ctx, dir, slices.Sorted(maps.Keys(need.blobs)))
	}
	if missing, ok := errors.AsType[*githost.MissingObjectError](err); ok {
		for _, owners := range []map[string]*checkout{need.commits, need.blobs} {
			if co := owners[missing.ID]; co != nil {
				return c.stores.errCheckoutLost(co, c.st.Repo, missing)
			}
		}
	}
	if err != nil {
		return cloneError(c.st.Repo, c.stores.layout.reposDir(), err)
	}
	return nil
}

// errCheckoutLost is the error of a clone that is not replaced, since the new one
// could not hold what a checkout was made from, as after the branch was rewritten
// on the host. A checkin of it could not then tell what the holder changed.
func (s *Stores) errCheckoutLost(co *checkout, repo Repo, missing *githost.MissingObjectError) error {
	v := s.settings.Vocabulary
	live := s.live(co.st, co.rec)
	return s.errCheckedOut(fmt.Sprintf("the clone of store %s is not replaced: %s has a checkout on this machine, and %s no longer holds %s, which it was made from",
		co.st.AddressName, co.label(), repo, missing.ID), *live).
		WithFix(ifHeld(co.label(), live.Path, "copy its files elsewhere, note any metadata staged in it, which the discard drops, and "+
			command(v.Discard, "discard it", arg(live.Path))+
			", or where that is refused as WRONG_KIND, do the same in the tool that the error names, then run the command again")).
		WithCause(missing)
}
