package docstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
)

// NewHostedStore is a store to create in a hosted repository.
type NewHostedStore struct {
	// Repo is the repository, as host/owner/repo or an HTTPS URL. It must exist,
	// and may be empty, or hold other stores.
	Repo string
	// Directory is the store's directory at the root of the repository, such as
	// docs or .tickets. It is required, and must not exist there. It says nothing of
	// the store's kind.
	Directory string
	// Name is the store's canonical name, which never changes. No other store of the
	// repository can have it.
	Name string
	// Alias is required when a registered store already has the name.
	Alias string
	// Schema is the row schema its config.cue starts with. It may be empty.
	Schema docformat.Schema
}

// InitHosted creates a store in an existing hosted repository, with one commit
// on its default branch that adds the store's directory, and registers it, and no
// other store that is there. Every other file there stays. Where the repository
// has registered stores, the new one joins them, over their clone. All that can be
// refused is refused before the push, which cannot be taken back.
//
// A failure leaves nothing of the new store on this machine, unless it came after
// the store was registered: it then carries the CreatedStore with
// fault.WithResult. The end of ctx after the push does not stop the rest, which
// has its own short limit. A failure after the push says that the store exists in the
// repository, and its fix is to register it. A store that another process
// registered in between is a success with what that process registered.
func (s *Stores) InitHosted(ctx context.Context, n NewHostedStore) (CreatedStore, error) {
	out, err := s.initHosted(ctx, n)
	if err != nil && out != (CreatedStore{}) {
		err = landed(fmt.Sprintf("store %s is created", out.Store.AddressName), err, s.settings.Vocabulary.savedFix(out.Store))
		err = fault.WithResult(err, out)
	}
	return out, err
}

func (s *Stores) initHosted(ctx context.Context, n NewHostedStore) (_ CreatedStore, err error) {
	repo, err := parseRepo(n.Repo)
	if err != nil {
		return CreatedStore{}, err
	}
	config, err := s.newConfig(n.Name, n.Alias, n.Schema)
	if err != nil {
		return CreatedStore{}, err
	}
	if err := checkNewDirectory(n.Directory); err != nil {
		return CreatedStore{}, err
	}
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return CreatedStore{}, err
	}
	st := Store{Name: n.Name, Alias: n.Alias, Directory: n.Directory, Backend: BackendGitHub, Repo: repo}
	home, joins := reg.byRepo(repo)
	if joins {
		if err := s.nameFree(reg, home.repoKey, st); err != nil {
			return CreatedStore{}, err
		}
	}
	if err := s.checkNew(reg, n.Name, n.Alias, s.settings.Vocabulary.aliasInitFix(st)); err != nil {
		return CreatedStore{}, err
	}
	st, author, err := s.prepareNew(ctx, reg, st)
	if err != nil {
		return CreatedStore{}, err
	}
	repo, info, host, err := s.identify(ctx, repo)
	if err != nil {
		return CreatedStore{}, err
	}
	st.Repo = repo

	out := CreatedStore{Kind: s.kind.StoreKind, Visibility: info.Visibility}
	started := s.now()
	c := &creation{branchWriter: &branchWriter{stores: s, host: host, author: author, cost: &out.Cost}, config: config}
	if home, joins = reg.byRepo(repo); joins {
		if err := s.nameFree(reg, home.repoKey, st); err != nil {
			return CreatedStore{}, err
		}
		if home, err = s.adoptRepo(ctx, home, repo); err != nil {
			return CreatedStore{}, err
		}
		if st.Key, err = s.storeKey(reg, st.Name); err != nil {
			return CreatedStore{}, err
		}
		c.st = st
		c.join(home)
	} else {
		if c.st, err = s.makeRepoDir(reg, st); err != nil {
			return CreatedStore{}, err
		}
		c.repo = s.cloneAt(repo, s.layout.repoDir(c.st.repoKey))
	}
	registered := false
	defer func() {
		if !registered {
			err = join(err, c.discard())
		}
	}()
	if out.Commit, err = c.push(ctx); err != nil {
		return CreatedStore{}, err
	}

	// The push cannot be taken back, so an interrupt does not stop what is left.
	ctx, cancel := detached(ctx)
	defer cancel()
	held, clashFix, err := c.enlist(ctx)
	if held == (Store{}) {
		return CreatedStore{}, s.errPushed(repo, clashFix, err)
	}
	registered = held.Key == c.st.Key
	out.Store, out.Path = held, s.layout.repoDir(held.repoKey)
	if !registered {
		out.Kind, _ = s.kindNow(ctx, held)
	}
	if err == nil && registered && c.home == (Store{}) {
		err = s.recordClone(ctx, held, started)
	}
	return out, err
}

// nameFree refuses a new store whose name a registered store of its repository has,
// which no alias allows.
func (s *Stores) nameFree(reg registry, key repoKey, st Store) error {
	held, taken := reg.inRepoNamed(key, st.Name)
	if !taken {
		return nil
	}
	if held.Directory == st.Directory {
		return fault.CodeConflict.New(
			fmt.Sprintf("store %s in the directory %s of %s is already registered on this machine", held.AddressName, shown(held.Directory), held.Repo),
			"use store "+held.AddressName+", or "+s.otherNameFix(st))
	}
	return s.errNameInRepo(st, held.Directory)
}

// errNameInRepo refuses a new store whose name the store in dir of its repository
// has.
func (s *Stores) errNameInRepo(st Store, dir string) error {
	return fault.CodeConflict.New(
		fmt.Sprintf("%s already holds a store named %s, in the directory %s, and two stores of one repository cannot share a name, as their locks would mix",
			st.Repo, st.Name, shown(dir)), s.otherNameFix(st))
}

func (s *Stores) otherNameFix(st Store) string {
	return "choose another name for the new store: " +
		command(s.settings.Vocabulary.StoreInitHosted, "repeat the command with it", choice("<name>"), arg(st.Repo.String()), choice("<directory>"))
}

// errPushed is the error of an init that failed with err after its push landed.
// clashFix is the fix of a name or alias clash, or "" for another failure, whose
// own fix then comes first.
func (s *Stores) errPushed(repo Repo, clashFix string, err error) error {
	register := s.settings.Vocabulary.registerFix(repo)
	message := fmt.Sprintf("the store now exists in %s and can be registered, but this command did not register it: %v", repo, err)
	coded, ok := errors.AsType[*fault.Error](err)
	switch {
	case !ok:
		coded = fault.CodeUnknown.New(message, register)
	case clashFix != "":
		coded = coded.WithFix(clashFix)
	case coded.Fix() != "":
		coded = coded.WithFix(coded.Fix() + "; then " + register)
	default:
		coded = coded.WithFix(register)
	}
	return &reworded{message: message, coded: coded, original: err}
}

// creation creates a store in a hosted repository: it pushes the commit that adds
// the store's directory, and then registers the store.
type creation struct {
	// The store of the branchWriter is the new one.
	*branchWriter
	repo repo
	// home is a registered store of the repository, whose clone the creation then
	// uses, or the zero Store while it has a clone of its own.
	home   Store
	config []byte
	// head is where the next attempt builds, once an attempt has read it.
	head githost.RefValue
	// sent is the commits pushed so far.
	sent []sentCommit
	// landed is the one that landed, or the zero sentCommit.
	landed sentCommit
}

// sentCommit is a commit that an attempt pushed, with the head that it was built on.
type sentCommit struct {
	id   string
	base githost.RefValue
}

// join has the creation use the clone of home, a registered store of the
// repository.
func (c *creation) join(home Store) {
	c.home, c.st.repoKey, c.repo = home, home.repoKey, c.stores.repo(home)
}

// discard removes what the creation of a store that is not registered left on this
// machine. A clone that registered stores use is not its own.
func (c *creation) discard() error {
	s := c.stores
	err := os.RemoveAll(s.layout.recordsDir(c.st.Key))
	if c.home == (Store{}) {
		err = join(err, s.discardRepoFiles(c.st.repoKey))
	}
	return err
}

// hold runs f, which uses the clone, under the lock of its repository when other
// stores use it too.
func (c *creation) hold(ctx context.Context, f func() error) error {
	if c.home == (Store{}) {
		return f()
	}
	return c.stores.withRepo(ctx, c.home, f)
}

// push pushes the commit, and returns its id. An error means that nothing landed,
// but for an UPSTREAM_ERROR that says it may have.
func (c *creation) push(ctx context.Context) (string, error) {
	if c.home == (Store{}) {
		// The clone is gone once the init fails, so the fix names where it was.
		if err := c.host.Clone(ctx, c.repo.dir); err != nil {
			return "", cloneError(c.st.Repo, c.stores.layout.reposDir(), err)
		}
		var err error
		if c.branch, c.head, err = c.repo.branch(ctx); err != nil {
			return "", fmt.Errorf("find the head of %s: %w", c.st.Repo, err)
		}
	}
	err := c.loop(ctx, "run the command again", c.attempt)
	return c.landed.id, err
}

// attempt builds the commit on the head and pushes it with a lease there. It
// reports false when another writer moved the branch first.
func (c *creation) attempt(ctx context.Context) (bool, error) {
	s, hosted := c.stores, c.st.Repo
	if !c.head.Known() {
		if err := c.readHead(ctx); err != nil {
			return false, repoError(hosted, err)
		}
		if err := c.findLanded(ctx); err != nil || c.landed.id != "" {
			return c.landed.id != "", err
		}
	}
	if err := c.checkRoom(ctx); err != nil {
		return false, err
	}
	var commit string
	err := c.hold(ctx, func() (err error) {
		commit, err = s.commit(ctx, c.st, c.head.ID(),
			[]change{{path: docformat.ConfigFile, mode: fileMode, data: c.config}},
			s.settings.CommitPrefix+"store init "+c.st.Name, c.author)
		return err
	})
	if err != nil {
		return false, err
	}
	c.cost.BranchAttempts++
	sent := sentCommit{id: commit, base: c.head}
	c.sent = append(c.sent, sent)
	res, err := c.host.PushFirstContent(ctx, githost.FirstPush{
		From: c.repo.dir, Ref: c.branch, Commit: commit, Expected: c.head,
	})
	c.cost.Add(res.Cost)
	if err != nil {
		return false, repoError(hosted, err)
	}
	switch res.Outcome {
	case githost.Applied:
		c.landed = sent
		return true, nil
	case githost.Lost:
		c.head = githost.RefValue{}
		return false, nil
	case githost.Unresolved:
	}
	v := s.settings.Vocabulary
	return false, errUnresolved("the commit that creates the store in "+hosted.String(),
		v.registerFix(hosted)+", or if that does not find store "+c.st.Name+", "+
			command(v.StoreInitHosted, "initialise the store", initArgs(c.st)...)+" again",
		causeOf(res.Cause))
}

// readHead reads the host's branch and brings its commit into the clone.
func (c *creation) readHead(ctx context.Context) error {
	if c.home != (Store{}) {
		synced, err := c.stores.syncClone(ctx, nil, c.home, 0)
		if err != nil {
			return err
		}
		c.home, c.branch, c.head = synced.Store, synced.Branch, githost.At(synced.Head)
		return nil
	}
	refs, err := c.host.ReadRefs(ctx, c.branch)
	if err != nil {
		return err
	}
	head := refs[c.branch]
	if !head.IsAbsent() {
		if err := c.host.FetchCommits(ctx, c.repo.dir, []string{head.ID()}); err != nil {
			return cloneError(c.st.Repo, c.stores.layout.reposDir(), err)
		}
	}
	c.head = head
	return nil
}

// checkRoom refuses a directory that the head already has at its root, whatever
// it is, and a name that another store there has.
func (c *creation) checkRoom(ctx context.Context) error {
	if c.head.IsAbsent() {
		return nil
	}
	s, st := c.stores, c.st
	var root []treeFile
	err := c.hold(ctx, func() (err error) {
		root, err = c.repo.rootEntries(ctx, c.head.ID())
		return err
	})
	if err != nil {
		return err
	}
	var configs rootConfigs
	if c.home == (Store{}) {
		configs, err = s.findNew(ctx, c.host, st.Repo, c.repo, c.head.ID())
	} else {
		configs, err = s.findIn(ctx, c.home, c.head.ID())
	}
	if err != nil {
		return err
	}
	named := configs.named(st.Name)
	if slices.Contains(named, st.Directory) {
		return fault.CodeConflict.New(fmt.Sprintf("%s already holds store %s, in the directory %s", st.Repo, st.Name, shown(st.Directory)),
			"if that is the store wanted, as after a command that was interrupted, "+s.settings.Vocabulary.registerFix(st.Repo)+
				"; otherwise "+s.otherNameFix(st))
	}
	if len(named) > 0 {
		return s.errNameInRepo(st, named[0])
	}
	// A checkout on macOS or Windows holds only one of two names that differ in case.
	i := slices.IndexFunc(root, func(e treeFile) bool { return strings.EqualFold(e.path, st.Directory) })
	if i < 0 {
		return nil
	}
	return fault.CodeConflict.New(fmt.Sprintf("%s already has %s at its root, and a new store needs a directory of its own", st.Repo, shown(root[i].path)),
		"choose another directory for the store: "+
			command(s.settings.Vocabulary.StoreInitHosted, "repeat the command with it", arg(st.Name), arg(st.Repo.String()), choice("<directory>")))
}

// findLanded looks for a commit of this init in the history of the head. The
// host reads as lost a push whose reply went missing and which another writer
// then built on.
func (c *creation) findLanded(ctx context.Context) error {
	if c.head.IsAbsent() {
		return nil
	}
	return c.hold(ctx, func() error {
		for _, sent := range c.sent {
			landed, err := c.repo.contains(ctx, c.head.ID(), sent.id)
			if err != nil {
				return fmt.Errorf("look for the first commit of store %s: %w", c.st.Name, err)
			}
			if landed {
				c.landed = sent
				return nil
			}
		}
		return nil
	})
}

// follow brings the clone to the commit that landed. The host's branch may be past
// it, but the clone holds the config.cue of this one.
func (c *creation) follow(ctx context.Context) error {
	if c.home != (Store{}) {
		// Not from c.head, which is past the commit when findLanded found it there.
		return c.stores.settleWrite(ctx, c.home, hostedWrite{from: c.landed.base.ID(), commit: c.landed.id})
	}
	if _, err := c.repo.run(ctx, nil, "update-ref", c.branch, c.landed.id); err != nil {
		return fmt.Errorf("record the first commit of store %s: %w", c.st.Name, err)
	}
	return nil
}

// enlist registers the store once its commit has landed, and returns it as it is
// registered, with an error or without: that is another entry than its own when
// another process registered the store meanwhile. clashFix is the fix of a name or an
// alias that was taken meanwhile, or "".
func (c *creation) enlist(ctx context.Context) (held Store, clashFix string, err error) {
	s, v := c.stores, c.stores.settings.Vocabulary
	if err := c.follow(ctx); err != nil {
		return Store{}, "", err
	}
	add := func(reg registry) (registry, error) {
		if _, ok := reg.inRepoNamed(c.st.repoKey, c.st.Name); ok {
			return registry{}, errKeepRegistry
		}
		if err := s.checkNew(reg, c.st.Name, c.st.Alias, ""); err != nil {
			clashFix = v.clashAfterPushFix(reg, c.st)
			return registry{}, err
		}
		return reg.with(c.st), nil
	}
	var reg registry
	if c.home == (Store{}) {
		reg, err = s.updateRegistry(ctx, func(reg registry) (registry, error) {
			if _, ok := reg.byRepo(c.st.Repo); ok {
				return registry{}, errOvertaken
			}
			return add(reg)
		})
		if errors.Is(err, errOvertaken) {
			if err := c.moveIn(ctx); err != nil {
				return Store{}, "", err
			}
			reg, err = s.enter(ctx, c.home, add)
		}
	} else {
		reg, err = s.enter(ctx, c.home, add)
	}
	if errors.Is(err, errOvertaken) {
		err = errForgotten(c.home.Key)
	}
	held, _ = reg.inRepoNamed(c.st.repoKey, c.st.Name)
	return held, clashFix, err
}

// moveIn gives up the creation's own clone for that of the repository's entry,
// which another process made meanwhile, and brings that to a head that holds the new
// store.
func (c *creation) moveIn(ctx context.Context) error {
	reg, err := c.stores.loadRegistry(ctx)
	if err != nil {
		return err
	}
	home, ok := reg.byRepo(c.st.Repo)
	if !ok {
		return errForgotten(c.st.Key)
	}
	if err := c.stores.discardRepoFiles(c.st.repoKey); err != nil {
		return err
	}
	c.join(home)
	return c.readHead(ctx)
}
