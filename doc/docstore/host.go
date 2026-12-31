package docstore

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
)

// driverFor returns the driver in effect for a store of backend whose config.cue
// names named, which is empty when the config names none, is missing, or does
// not decode. It is empty for a local store, whose repository is its own host
// whatever the config names.
func driverFor(backend Backend, named docformat.Driver) docformat.Driver {
	switch backend {
	case BackendLocal:
		return ""
	case BackendGitHub:
		return cmp.Or(named, docformat.DriverGitHubAPI)
	case BackendGitLab:
	}
	return named
}

// namedDriver returns the driver that the store's config.cue names at head, or ""
// when it names none, does not decode, or is not there. A discard and the release
// of a lock need the driver of a store that its directory no longer holds.
func (s *Stores) namedDriver(ctx context.Context, st Store, head string) (docformat.Driver, error) {
	src, err := s.config(ctx, st, st.at(head))
	if configUnusable(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	cfg, err := docformat.DecodeConfig(src)
	if err != nil {
		return "", nil
	}
	return cfg.Driver, nil
}

// hostOf returns the host of a store's branch and locks, by the driver in
// effect. A hosted store's driver is read from config.cue at its clone's head,
// which the clone always holds: a config checkin keeps the driver while the
// repository has locks, so an older head names the driver of every lock there.
// Nothing is cached between operations; within one, rd holds the host, unless
// it is nil.
func (s *Stores) hostOf(ctx context.Context, rd *reading, st Store) (*githost.Host, *gitlock.Locks, error) {
	var named docformat.Driver
	if st.hosted() {
		err := s.withStore(ctx, st, func() error {
			head, err := s.repo(st).head(ctx)
			if err != nil {
				return fmt.Errorf("store %s: %w", st.AddressName, err)
			}
			named, err = s.namedDriver(ctx, st, head)
			return err
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return s.hostFor(ctx, rd, st, named)
}

// hostFor returns the host of a store's branch and locks, for a store whose
// config.cue names the driver named, as namedDriver reads it. It takes no lock
// and reaches no host, though a token helper may run.
func (s *Stores) hostFor(ctx context.Context, rd *reading, st Store, named docformat.Driver) (*githost.Host, *gitlock.Locks, error) {
	var host *githost.Host
	switch driver := driverFor(st.Backend, named); {
	case st.Backend == BackendLocal:
		local, err := githost.NewLocal(s.layout.repoDir(st.repoKey), githost.LocalOptions{Env: s.env, Trace: s.trace, Now: s.now})
		if err != nil {
			return nil, nil, err
		}
		host = s.newHost(local)
	case driver == docformat.DriverGitHubAPI && st.Backend == BackendGitHub:
		var err error
		if host, err = s.gitHubRepo(ctx, rd, st.Repo); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, invalidArgument(fmt.Sprintf("store %s is hosted on %s, which this version cannot write to", st.AddressName, st.Backend),
			"upgrade this tool, or name another store")
	}
	v := s.settings.Vocabulary
	locks, err := gitlock.New(gitlock.Config{
		Host: host, Namespace: st.Name, Now: s.now, Sleep: s.sleep,
		Vocabulary: gitlock.Vocabulary{Release: v.LockRelease, Get: v.Get},
	})
	return host, locks, err
}

func (s *Stores) newHost(d githost.Driver) *githost.Host {
	return githost.New(s.wrapDriver(d), githost.OnRateLimitWait(s.onWait))
}

// branchHead is a store's content branch as its host has it, with its head in
// the clone.
type branchHead struct {
	// ref is the branch, as refs/heads/<name>.
	ref  string
	head string
}

// bringHead reads the head of a store's branch on its host, and brings it into
// the clone: a hosted store's clone is synced without its index, and a local
// store's repository is its own host, so its branch is read. A write builds on
// the head returned, even when another process moved the clone's branch
// meanwhile. A move of the store's repository is noted in rd. The caller holds
// no lock.
func (s *Stores) bringHead(ctx context.Context, rd *reading, st Store) (branchHead, error) {
	if st.hosted() {
		synced, err := s.syncClone(ctx, rd, st, 0)
		rd.moved(synced.Store, synced.MovedFrom)
		if err == nil {
			rd.synced(st)
		}
		return branchHead{ref: synced.Branch, head: synced.Head}, err
	}
	r := s.repo(st)
	head, err := r.head(ctx)
	if err != nil {
		return branchHead{}, fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	out, err := r.read(ctx, nil, "symbolic-ref", "HEAD")
	if err != nil {
		return branchHead{}, err
	}
	return branchHead{ref: strings.TrimSpace(string(out)), head: head}, nil
}

// hostFailure is err from the host of st, with the fix of a hosted repository
// that is not found, which githost cannot word.
func hostFailure(st Store, err error) error {
	if err == nil || !st.hosted() {
		return err
	}
	return repoError(st.Repo, err)
}
