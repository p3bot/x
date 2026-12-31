package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
)

// Registration is the result of Register.
type Registration struct {
	// Repo is the repository, under the address the host has it at now.
	Repo Repo
	// MovedFrom is the address that a repository registered before had, when the host
	// showed that it was renamed or transferred since, or the zero Repo.
	MovedFrom Repo
	// Path is its clone, or empty when no store of it is registered.
	Path string
	// Stores is what became of each store of the repository: first those registered
	// before, by name, then each other one that it holds, by directory.
	Stores []RegisterOutcome
}

// RegisterOutcome is what became of one store of a repository that was registered.
type RegisterOutcome struct {
	// Store is the store as it is registered now, or the zero Store for one that is
	// not.
	Store Store
	// Name is the name that the store declares, or empty when it cannot be read.
	Name string
	// Directory is the store's directory, or for a registered store with an Err, the
	// one recorded for it.
	Directory string
	// Kind is the store's kind, which need not be the tool's own, or the zero kind
	// when it cannot be read.
	Kind docformat.StoreKind
	// Existing reports that the store was registered already. It is then as it was,
	// whatever alias was asked for, but for its directory.
	Existing bool
	// FormerDirectory is the directory that was recorded for the store until this
	// registration found it moved to Directory, or empty.
	FormerDirectory string
	// Err is why the store could not be added, or why one registered before is
	// unchanged although its directory does not hold it, or nil.
	Err error
}

// Register makes every store that a hosted repository holds known to this machine,
// whatever its kind, over one blobless clone. address is host/owner/repo or an HTTPS
// URL. aliases gives a store an alias for this machine, by the store's own name, and
// may be nil. A store needs one when a registered store already has its name.
//
// A store is a directory at the root of the repository whose config.cue declares
// the format docstore. Each one's failure is in its outcome, and stops no other: the
// error is only for what stopped them all. Two stores of one name are both
// refused, but for one that is registered already and still in its directory.
//
// Registering a repository again reads the host's current head, adds the stores that
// are not registered here, and corrects the directory of one that was moved. It
// changes nothing else of a store that is registered. The host says which
// repository is at the address: one registered under another address, as after a
// rename or a transfer, takes the address the host has it under now.
//
// A repository that holds no store, nor a broken one, is NO_STORE, unless one was
// registered from it. When no store of it is registered, neither entry nor clone is
// left. An error after a store was added carries the Registration with
// fault.WithResult.
func (s *Stores) Register(ctx context.Context, address string, aliases map[string]string) (Registration, error) {
	out, err := s.register(ctx, address, aliases)
	if err != nil && len(out.Stores) > 0 {
		err = landed("the stores of "+out.Repo.String()+" are registered", err, fixSaved)
		err = fault.WithResult(err, out)
	}
	return out, err
}

// errOvertaken ends an attempt to change the registry that another process made out
// of date, and that is to start again.
var errOvertaken = errors.New("another process changed the repository meanwhile")

func (s *Stores) register(ctx context.Context, address string, aliases map[string]string) (Registration, error) {
	repo, err := parseRepo(address)
	if err != nil {
		return Registration{}, err
	}
	for _, name := range sortedKeys(aliases) {
		if err := join(checkStoreName("store name", name), checkStoreName("alias", aliases[name])); err != nil {
			return Registration{}, err
		}
	}
	// What this machine refuses costs no request.
	if _, err := s.loadRegistry(ctx); err != nil {
		return Registration{}, err
	}
	g := &registration{stores: s, aliases: aliases}
	if g.repo, _, g.host, err = s.identify(ctx, repo); err != nil {
		return Registration{}, err
	}
	for range branchAttempts {
		reg, err := s.loadRegistry(ctx)
		if err != nil {
			return Registration{}, err
		}
		run := g.first
		if held, ok := reg.byRepo(g.repo); ok {
			run = func(ctx context.Context) (Registration, error) { return g.again(ctx, held) }
		}
		if out, err := run(ctx); !errors.Is(err, errOvertaken) {
			out.Repo, out.MovedFrom = g.repo, g.movedFrom
			return out, err
		}
	}
	return Registration{}, CodeContended.New(
		fmt.Sprintf("other processes changed the clone of %s on each of %d attempts", g.repo, branchAttempts), "run the command again")
}

// registration registers the stores of one repository.
type registration struct {
	stores  *Stores
	repo    Repo
	host    *githost.Host
	aliases map[string]string
	// movedFrom is the address of the repository's entry before the host was asked,
	// when that is another.
	movedFrom Repo
}

// first registers a repository that has no entry, in a clone of its own.
func (g *registration) first(ctx context.Context) (out Registration, err error) {
	s := g.stores
	if err := xdg.Ensure(s.layout.reposDir()); err != nil {
		return Registration{}, fmt.Errorf("docstore: %w", err)
	}
	dir, err := os.MkdirTemp(s.layout.reposDir(), cloneDirPrefix)
	if err != nil {
		return Registration{}, fmt.Errorf("docstore: %w", err)
	}
	// Once the clone has moved to its key, this finds nothing.
	defer func() { err = join(err, os.RemoveAll(dir)) }()
	started := s.now()
	// dir is gone once the register fails, so the fix names where it was.
	if err := g.host.Clone(ctx, dir); err != nil {
		return Registration{}, cloneError(g.repo, s.layout.reposDir(), err)
	}
	r := s.cloneAt(g.repo, dir)
	_, head, err := r.branch(ctx)
	if err != nil {
		return Registration{}, fmt.Errorf("find the head of %s: %w", g.repo, err)
	}
	var configs rootConfigs
	if !head.IsAbsent() {
		if configs, err = s.findNew(ctx, g.host, g.repo, r, head.ID()); err != nil {
			return Registration{}, err
		}
	}
	if !slices.ContainsFunc(configs, rootConfig.mayBeStore) {
		return Registration{}, CodeNoStore.New(fmt.Sprintf("%s holds no document store", g.repo), s.settings.Vocabulary.noStoreFix(g.repo))
	}
	if err := g.checkAliases(configs, nil); err != nil {
		return Registration{}, err
	}

	of := repository{backend: BackendGitHub, repo: g.repo}
	placed := false
	var e enrolment
	reg, err := s.updateRegistry(ctx, func(reg registry) (registry, error) {
		if _, ok := reg.byRepo(g.repo); ok {
			return registry{}, errOvertaken
		}
		// A key is named for a store, as a repository's own name can hold more than a
		// key may. With no valid store there is nothing to add.
		name := "none"
		if i := slices.IndexFunc(configs, func(c rootConfig) bool { return c.Store && c.err == nil }); i >= 0 {
			name = configs[i].Name
		}
		var err error
		if of.key, err = s.repositoryKey(reg, name, absent); err != nil {
			return registry{}, err
		}
		if e, err = g.enrol(ctx, reg, of, head, configs); err != nil {
			return registry{}, err
		}
		if !e.changed {
			return registry{}, errKeepRegistry
		}
		// The clone is in place before the entry that names it. One that dies between
		// the two leaves a directory that Doctor reports.
		if err := renameNew(dir, s.layout.repoDir(of.key)); err != nil {
			return registry{}, fmt.Errorf("docstore: %w", err)
		}
		placed = true
		return e.reg, nil
	})
	if !reg.hasRepo(of.key) {
		if placed {
			// No entry names the clone, which is never the only copy.
			err = join(err, s.discardRepoFiles(of.key))
		}
		if err != nil {
			return Registration{}, err
		}
		return Registration{Stores: e.outcomes(reg)}, nil
	}
	out = Registration{Path: s.layout.repoDir(of.key), Stores: e.outcomes(reg)}
	if err == nil {
		err = s.recordClone(ctx, reg.inRepo(of.key)[0], started)
	}
	return out, err
}

// absent is fs.ErrExist when there is anything at p.
func absent(p string) error {
	_, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = fs.ErrExist
	}
	return err
}

// again registers what is new in a repository that has an entry, that of held.
func (g *registration) again(ctx context.Context, held Store) (Registration, error) {
	s, was := g.stores, held.Repo
	held, err := s.adoptRepo(ctx, held, g.repo)
	if err != nil {
		return Registration{}, err
	}
	if !was.same(held.Repo) {
		g.movedFrom = was
	}
	synced, err := s.syncClone(ctx, nil, held, 0)
	if err != nil {
		return Registration{}, err
	}
	head := githost.At(synced.Head)
	configs, err := s.findIn(ctx, held, synced.Head)
	if err != nil {
		return Registration{}, err
	}
	var e enrolment
	reg, err := s.enter(ctx, held, func(reg registry) (registry, error) {
		// Only the head that the clone is at can be judged: another process that read
		// a later one may have corrected a directory by it.
		if _, at, err := s.repo(held).branch(ctx); err != nil {
			return registry{}, s.repo(held).unreadable(err)
		} else if at != head {
			return registry{}, errOvertaken
		}
		err := g.checkAliases(configs, reg.inRepo(held.repoKey))
		if err != nil {
			return registry{}, err
		}
		if e, err = g.enrol(ctx, reg, held.repository(), head, configs); err != nil {
			return registry{}, err
		}
		if !e.changed {
			return registry{}, errKeepRegistry
		}
		return e.reg, nil
	})
	if !reg.hasRepo(held.repoKey) {
		return Registration{}, err
	}
	return Registration{Path: s.layout.repoDir(held.repoKey), Stores: e.outcomes(reg)}, err
}

// enter changes the registry entry of the repository of st, under the repository's
// lock as well as the Layout's, so that no move of the clone's branch misses a store
// that change adds. The clone first holds the config.cue at its branch of each store
// that the changed registry has there. It is errOvertaken once the entry is gone. A
// registry returned with an error is in place.
func (s *Stores) enter(ctx context.Context, st Store, change func(registry) (registry, error)) (reg registry, err error) {
	r := s.repo(st)
	err = s.fetching(ctx, nil, func() (lacked lack, err error) {
		var lock *filelock.Lock
		defer func() {
			if lock != nil {
				err = join(err, lock.Release())
			}
		}()
		reg, err = s.updateRegistry(ctx, func(reg registry) (registry, error) {
			if !reg.hasRepo(st.repoKey) {
				return registry{}, errOvertaken
			}
			var err error
			if lock, err = s.lock(ctx, s.layout.repoLock(st.repoKey)); err != nil {
				return registry{}, err
			}
			changed, err := change(reg)
			if err != nil {
				return registry{}, err
			}
			_, at, err := r.branch(ctx)
			if err != nil {
				return registry{}, r.unreadable(err)
			}
			if at.IsAbsent() {
				return changed, nil
			}
			files, err := r.lackingConfigs(ctx, changed.inRepo(st.repoKey), at.ID())
			if err != nil {
				return registry{}, err
			}
			if len(files) > 0 {
				lacked = lack{st: st, files: files}
				return registry{}, errKeepRegistry
			}
			return changed, nil
		})
		if !lacked.none() {
			reg = registry{}
		}
		return lacked, err
	})
	return reg, err
}

// checkAliases refuses an alias for a store that the repository does not hold.
// registered is the stores registered from it.
func (g *registration) checkAliases(configs rootConfigs, registered []Store) error {
	var names []string
	for _, c := range configs {
		if c.Store && c.Name != "" {
			names = append(names, c.Name)
		}
	}
	for _, st := range registered {
		if configs.hold(st) {
			names = append(names, st.Name)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	for _, name := range sortedKeys(g.aliases) {
		if !slices.Contains(names, name) {
			return invalidArgument(fmt.Sprintf("the alias %s is for the store %s, which %s does not hold, so nothing was registered", g.aliases[name], name, g.repo),
				"give an alias to a store by the store's own name, or leave the alias out").WithValidValues(names...)
		}
	}
	return nil
}

// enrolment is the registry with the stores of a repository, and what became of
// each.
type enrolment struct {
	reg     registry
	changed bool
	stores  []RegisterOutcome
	// keys is the key of each of stores that is registered, or "".
	keys []string
}

// outcomes is what became of each store, as reg, the registry now in place, has it.
func (e *enrolment) outcomes(reg registry) []RegisterOutcome {
	for i, key := range e.keys {
		if key != "" {
			e.stores[i].Store = reg.byKey(key)
		}
	}
	return e.stores
}

func (e *enrolment) add(key string, out RegisterOutcome) {
	e.keys, e.stores = append(e.keys, key), append(e.stores, out)
}

// enrol corrects and adds the stores that the repository of holds at head, where
// configs is every config.cue at its root. The caller holds the repository's lock,
// or alone knows its clone.
func (g *registration) enrol(ctx context.Context, reg registry, of repository, head githost.RefValue, configs rootConfigs) (enrolment, error) {
	s := g.stores
	e := enrolment{reg: reg}
	// settled is the directories of the stores that were registered before.
	settled := map[string]bool{}
	for _, st := range reg.inRepo(of.key) {
		out := RegisterOutcome{Name: st.Name, Directory: st.Directory}
		dirs := configs.named(st.Name)
		switch {
		case configs.hold(st):
		case len(dirs) > 1:
			out.Err = s.errSameName(g.repo, st.Name, dirs, "")
		case len(dirs) == 0:
			var err error
			if out.Err, err = s.errGoneFromRepo(ctx, st, head, configs); err != nil {
				return enrolment{}, err
			}
		case checkDirectory(dirs[0]) != nil:
			out.Err = s.errDirectoryName(g.repo, dirs[0])
		default:
			out.FormerDirectory, out.Directory = st.Directory, dirs[0]
			e.changed = true
			e.reg = e.reg.editing(st.Key, func(e *storeEntry) { e.directory = out.Directory })
		}
		if out.Err == nil {
			c, _ := configs.in(out.Directory)
			settled[out.Directory], out.Existing, out.Kind = true, true, c.kind
		}
		e.add(st.Key, out)
	}
	for _, c := range configs {
		if settled[c.dir] || !c.mayBeStore() {
			continue
		}
		out := RegisterOutcome{Name: c.Name, Directory: c.dir, Kind: c.kind}
		if out.Err = g.refuse(e.reg, of, c, configs); out.Err != nil {
			e.add("", out)
			continue
		}
		key, err := s.storeKey(e.reg, c.Name)
		if err != nil {
			return enrolment{}, err
		}
		e.changed = true
		e.reg = e.reg.with(Store{
			Key: key, Name: c.Name, Alias: g.aliases[c.Name], Directory: c.dir, Backend: of.backend, Repo: of.repo, repoKey: of.key,
		})
		e.add(key, out)
	}
	return e, nil
}

// refuse returns why the store in c, which is not registered, cannot be added.
func (g *registration) refuse(reg registry, of repository, c rootConfig, configs rootConfigs) error {
	s, v := g.stores, g.stores.settings.Vocabulary
	if err := s.refuseHeld(reg, of.key, g.repo, c, configs); err != nil {
		return err
	}
	alias := g.aliases[c.Name]
	err := s.checkNew(reg, c.Name, alias, v.aliasRegisterFix(g.repo, c.Name))
	if other, ok := reg.aliasOwner(c.Name); err != nil && ok {
		return withFix(err, v.aliasOtherFix(other.Alias)+", then "+v.registerFix(g.repo))
	}
	if err != nil && alias != "" {
		return withFix(err, v.aliasRegisterFix(g.repo, c.Name))
	}
	return err
}

// refuseHeld returns why the store in c, which is not registered, cannot be added
// for what its repository holds, whatever this machine would call it. key is that of
// the repository's entry, and repo its address.
func (s *Stores) refuseHeld(reg registry, key repoKey, repo Repo, c rootConfig, configs rootConfigs) error {
	if c.unparsed {
		return s.errBroken(repo, c)
	}
	dirs, kept := configs.named(c.Name), ""
	held, registered := reg.inRepoNamed(key, c.Name)
	if registered && configs.hold(held) {
		kept = held.Directory
		if !slices.Contains(dirs, kept) {
			dirs = append(dirs, kept)
		}
	}
	switch {
	case registered || len(dirs) > 1:
		return s.errSameName(repo, c.Name, dirs, kept)
	case c.err != nil:
		return s.errBroken(repo, c)
	case checkDirectory(c.dir) != nil:
		return s.errDirectoryName(repo, c.dir)
	}
	return nil
}

// errSameName is the error of a store whose name several directories of its
// repository have: two would share their locks, whatever their aliases here. kept is
// the directory that a registered store of the name stays in, or empty.
func (s *Stores) errSameName(repo Repo, name string, dirs []string, kept string) error {
	slices.Sort(dirs)
	quoted := make([]string, len(dirs))
	for i, dir := range dirs {
		quoted[i] = shown(dir)
	}
	all := strings.Join(quoted, " and ")
	ask := "ask the user which of " + all + " is the copy"
	if kept != "" {
		ask = "store " + name + " stays registered from " + shown(kept) + ", so of " + all + " the others are the copies: ask the user to confirm that"
	}
	return fault.CodeConflict.New(
		fmt.Sprintf("the directories %s of %s each hold a store named %s, and two stores of one repository cannot share a name, as their locks would mix", all, repo, name),
		ask+", and then to give each copy another name in its config.cue, or to remove it, with git or on the host; then "+
			s.settings.Vocabulary.registerFix(repo))
}

// errBroken is the error of a config.cue that is, or may be, that of a store, and is
// not valid.
func (s *Stores) errBroken(repo Repo, c rootConfig) error {
	file := shown(point{dir: c.dir}.path(docformat.ConfigFile))
	message := fmt.Sprintf("the store config %s of %s is not valid: %v", file, repo, c.err)
	fix := "ask the user to correct " + file + " in " + repo.String() + " with git or on the host, then " + s.settings.Vocabulary.registerFix(repo)
	if c.unparsed {
		message = fmt.Sprintf("%s of %s cannot be parsed, so it may be the config of a broken store: %v", file, repo, c.err)
		fix = "ask the user whether " + shown(c.dir) + " is a store, and if it is, to correct " + file + " with git or on the host; then " +
			s.settings.Vocabulary.registerFix(repo)
	}
	return CodeStoreConfigInvalid.New(message, fix).WithCause(c.err)
}

// errDirectoryName is the error of a store in a directory whose name nothing on this
// machine can record.
func (s *Stores) errDirectoryName(repo Repo, dir string) error {
	return CodeInvalidFilename.New(fmt.Sprintf("the store in the directory %s of %s cannot be registered, as the name is not valid UTF-8", shown(dir), repo),
		"ask the user to rename the directory with git, then "+s.settings.Vocabulary.registerFix(repo))
}

// errGoneFromRepo is the error of a registered store that no directory of its
// repository holds at head. Whether it was removed on purpose is for the user to
// say, and another registration would find no more. err is a failure to read the
// clone, whose lock the caller holds.
func (s *Stores) errGoneFromRepo(ctx context.Context, st Store, head githost.RefValue, configs rootConfigs) (gone, err error) {
	v := s.settings.Vocabulary
	from := ""
	if _, there := configs.in(st.Directory); !there {
		last, err := s.repo(st).lastConfigCommit(ctx, st.at(head.ID()))
		if err != nil {
			return nil, fmt.Errorf("find the last config.cue of store %s: %w", st.AddressName, err)
		}
		from = lastHeld(last)
	}
	return CodeStoreConfigMissing.New(
		fmt.Sprintf("no directory of %s holds store %s, which was in %s, so it stays on this machine as it was, with its checkouts", st.Repo, st.AddressName, shown(st.Directory)),
		"ask the user whether the store was removed on purpose. If it was, have them confirm that no edit in its checkouts is needed ("+
			command(v.Checkouts, "list the checkouts")+"), then "+command(v.Discard, "discard each", choice("<path>"))+
			", and then "+command(v.StoreForget, "forget the store on this machine", arg(st.AddressName))+
			". If it was not, ask them to restore the directory "+shown(st.Directory)+" from the repository's history with git"+from+
			", and then "+v.syncFix(st)), nil
}

// findNew is findConfigs for a clone that no registered store has yet.
func (s *Stores) findNew(ctx context.Context, host *githost.Host, repo Repo, r repo, commit string) (rootConfigs, error) {
	return s.findConfigs(ctx, repo, r, commit,
		func(f func() error) error { return f() },
		func(ids []string) error {
			if err := host.FetchObjects(ctx, r.dir, ids); err != nil {
				return cloneError(repo, s.layout.reposDir(), err)
			}
			return nil
		})
}

// recordClone records the new clone that a store was registered with as its first
// sync, which started at started.
func (s *Stores) recordClone(ctx context.Context, st Store, started time.Time) error {
	return s.withRepo(ctx, st, func() error {
		rec, err := s.readSync(st.repoKey)
		if err != nil {
			return err
		}
		rec.Synced = started
		return s.writeSync(st.repoKey, rec)
	})
}

// discardRepoFiles removes the clone and the records of a repository that no
// registry entry names. Unlike discardRepo it does not need a readable registry.
func (s *Stores) discardRepoFiles(key repoKey) error {
	return join(os.RemoveAll(s.layout.repoDir(key)), os.RemoveAll(s.layout.repoStateDir(key)))
}
