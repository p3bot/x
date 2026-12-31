package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// NewLocalStore is a local store to create.
type NewLocalStore struct {
	// Name is the store's canonical name, which never changes.
	Name string
	// Alias may be empty. It lets the store share a registered store's name,
	// which the fix of a name clash does not offer.
	Alias string
	// Schema is the row schema its config.cue starts with. It may be empty.
	Schema docformat.Schema
}

// CreatedStore is a store that InitLocal or InitHosted created.
type CreatedStore struct {
	Store Store
	// Path is its repository.
	Path string
	// Kind is the store's kind, which is the tool's own.
	Kind docformat.StoreKind
	// Commit is the commit that added its config.cue, and nothing else.
	Commit string
	Cost   githost.Cost
	// Visibility is who can read the repository, so that a caller can warn of a
	// public store. A local store is private.
	Visibility githost.Visibility
}

// InitLocal creates a store in a new repository on this machine, in a directory
// that has the store's name, and registers it. A failure leaves neither, unless it came after the store was registered,
// which leaves both and carries the CreatedStore with fault.WithResult.
func (s *Stores) InitLocal(ctx context.Context, n NewLocalStore) (_ CreatedStore, err error) {
	config, err := s.newConfig(n.Name, n.Alias, n.Schema)
	if err != nil {
		return CreatedStore{}, err
	}
	nameFix := s.settings.Vocabulary.localNameFix()

	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return CreatedStore{}, err
	}
	if err := s.checkNew(reg, n.Name, n.Alias, nameFix); err != nil {
		return CreatedStore{}, err
	}
	st, author, err := s.prepareNew(ctx, reg, Store{Name: n.Name, Alias: n.Alias, Directory: n.Name, Backend: BackendLocal})
	if err != nil {
		return CreatedStore{}, err
	}

	if st, err = s.makeRepoDir(reg, st); err != nil {
		return CreatedStore{}, err
	}
	r := s.repo(st)
	defer func() {
		if err != nil {
			err = join(err, s.discardRepo(st.repoKey))
		}
	}()
	commit, cost, err := s.create(ctx, r, st.Directory, config, author, s.settings.CommitPrefix+"store init "+n.Name)
	if err != nil {
		return CreatedStore{}, fmt.Errorf("create store %s: %w", n.Name, err)
	}
	// The repository is built outside the Layout lock, so another process may
	// have taken the name since.
	reg, err = s.updateRegistry(ctx, func(reg registry) (registry, error) {
		if err := s.checkNew(reg, n.Name, n.Alias, nameFix); err != nil {
			return registry{}, err
		}
		return reg.with(st), nil
	})
	if err != nil && !reg.has(st.Key) {
		return CreatedStore{}, err
	}
	created := CreatedStore{Store: reg.byKey(st.Key), Path: r.dir, Kind: s.kind.StoreKind, Commit: commit, Cost: cost, Visibility: githost.VisibilityPrivate}
	if err != nil {
		err = landed(fmt.Sprintf("store %s is created", created.Store.AddressName), err, fixSaved)
		return created, fault.WithResult(err, created)
	}
	return created, nil
}

// newConfig is the config.cue of a new store, once its name, alias, and schema
// are checked.
func (s *Stores) newConfig(name, alias string, schema docformat.Schema) ([]byte, error) {
	if err := checkStoreName("store name", name); err != nil {
		return nil, err
	}
	if err := checkNewAlias(alias); err != nil {
		return nil, err
	}
	config, err := docformat.EncodeConfig(docformat.Config{Name: name, Kind: s.kind.StoreKind, Schema: schema})
	if err != nil {
		return nil, invalidArgument("the field schema is not valid: "+err.Error(), "correct the schema").WithCause(err)
	}
	return config, nil
}

// checkNewAlias checks the form of a new store's alias, which may be empty.
func checkNewAlias(alias string) error {
	if alias == "" {
		return nil
	}
	return checkStoreName("alias", alias)
}

// prepareNew returns a store that has no keys yet as it would be addressed, and
// the author of its first commit.
func (s *Stores) prepareNew(ctx context.Context, reg registry, st Store) (Store, gitcli.Signature, error) {
	// No registered store has the empty key.
	st = reg.with(st).byKey("")
	author, err := s.identity(ctx, reg, st)
	return st, author, err
}

// discardRepo removes the repository of a local store whose init failed. The
// registry can have been replaced before the failure, such as one to sync its
// directory, and a registered store keeps its repository.
func (s *Stores) discardRepo(key repoKey) error {
	if reg, err := s.readRegistry(); err != nil || reg.hasRepo(key) {
		return err
	}
	return os.RemoveAll(s.layout.repoDir(key))
}

// makeRepoDir mints the keys of a new store and its repository, and creates the
// repository's empty directory, which reserves its key.
func (s *Stores) makeRepoDir(reg registry, st Store) (Store, error) {
	if err := xdg.Ensure(s.layout.reposDir()); err != nil {
		return Store{}, fmt.Errorf("docstore: %w", err)
	}
	return s.reserveKeys(reg, st, func(dir string) error { return os.Mkdir(dir, 0o700) })
}

// reserveKeys returns a new store with its own key and that of its new
// repository, whose directory reserve puts in place, which must fail when there
// is one. A key that is taken is an error, not a retry: random ids are too many
// for chance to repeat one.
func (s *Stores) reserveKeys(reg registry, st Store, reserve func(dir string) error) (Store, error) {
	var err error
	if st.Key, err = s.storeKey(reg, st.Name); err != nil {
		return Store{}, err
	}
	// The directory comes last, so that no failure leaves one.
	st.repoKey, err = s.repositoryKey(reg, st.Name, reserve)
	if err != nil {
		return Store{}, err
	}
	return st, nil
}

// storeKey mints the key of a new store.
func (s *Stores) storeKey(reg registry, name string) (string, error) {
	return s.mintKey("store", name, func(key string) (bool, error) { return reg.has(key), nil })
}

// repositoryKey mints the key of a new repository, named for a store in it, as
// reserveKeys says.
func (s *Stores) repositoryKey(reg registry, name string, reserve func(dir string) error) (repoKey, error) {
	key, err := s.mintKey("repository", name, func(key string) (bool, error) {
		if reg.hasRepo(repoKey(key)) {
			return true, nil
		}
		err := reserve(s.layout.repoDir(repoKey(key)))
		if errors.Is(err, fs.ErrExist) {
			return true, nil
		}
		return false, err
	})
	return repoKey(key), err
}

func (s *Stores) mintKey(what, name string, taken func(key string) (bool, error)) (string, error) {
	id, err := docformat.MintID(s.rand)
	if err != nil {
		return "", fmt.Errorf("docstore: %w", err)
	}
	key := name + "-" + id
	held, err := taken(key)
	if err != nil {
		return "", fmt.Errorf("docstore: %w", err)
	}
	if held {
		return "", fmt.Errorf("docstore: the new %s key %s is already taken, so the random source may be repeating itself", what, key)
	}
	return key, nil
}

// ForgottenStore is a store that Forget removed from this machine.
type ForgottenStore struct {
	Store Store
	// Path is the repository that was deleted, or empty when another registered
	// store of the repository keeps it.
	Path string
	// OnlyCopy reports that the repository was a local store's, which exists
	// nowhere else.
	OnlyCopy bool
}

// Forget removes a store from this machine: its registry entry with its settings,
// index partition, records, and files copied out for reading. Its repository's
// entry, clone, and sync record go with the last registered store there. A store
// with any checkout is refused with CHECKED_OUT, changing nothing. Whether to
// ask before deleting a local store's only copy is the caller's decision, from
// its Backend.
//
// An error after the registry entry is gone carries the ForgottenStore with
// fault.WithResult. What it left behind is never used again.
func (s *Stores) Forget(ctx context.Context, store string) (ForgottenStore, error) {
	forgotten, err := s.forget(ctx, store)
	if err != nil && forgotten != (ForgottenStore{}) {
		err = landed(fmt.Sprintf("store %s is forgotten", forgotten.Store.AddressName), err, fixSaved)
		err = fault.WithResult(err, forgotten)
	}
	return forgotten, err
}

// forget is Forget with its cleanup inside. It returns a ForgottenStore with
// any error after the registry entry is gone.
func (s *Stores) forget(ctx context.Context, store string) (_ ForgottenStore, err error) {
	layoutLock, err := s.lockLayout(ctx)
	if err != nil {
		return ForgottenStore{}, err
	}
	defer func() { err = join(err, layoutLock.Release()) }()
	reg, err := s.readRegistry()
	if err != nil {
		return ForgottenStore{}, err
	}
	st, err := s.findStore(reg, store)
	if err != nil {
		return ForgottenStore{}, err
	}
	lock, err := s.lockStore(ctx, st)
	if err != nil {
		return ForgottenStore{}, err
	}
	defer func() {
		if lock != nil {
			err = join(err, s.release(lock))
		}
	}()
	if err := s.refuseCheckouts(ctx, st); err != nil {
		return ForgottenStore{}, err
	}
	// Opened before the registry changes, so an index that cannot be opened
	// leaves the store registered.
	ses := &session{stores: s, reg: reg, covered: []Store{st}}
	if err := ses.open(ctx); err != nil {
		return ForgottenStore{}, err
	}
	defer func() { err = join(err, ses.close()) }()
	left := reg.without(st.Key)
	err = s.writeRegistry(left)
	if err != nil && !errors.Is(err, atomicfile.ErrNotDurable) {
		return ForgottenStore{}, err
	}

	// Nothing retries what follows, so no failure stops the rest.
	err = join(err, s.release(layoutLock))
	var removeErr error
	last := !left.hasRepo(st.repoKey)
	lock, removeErr = s.removeStore(ctx, ses, st, last, lock)
	forgotten := ForgottenStore{Store: st, OnlyCopy: st.Backend == BackendLocal}
	if last {
		forgotten.Path = s.layout.repoDir(st.repoKey)
	}
	return forgotten, join(err, removeErr)
}

// removeStore removes what is kept for a store that is out of the registry, and
// for its repository when it was the last store there. No store is ever added to
// a repository whose entry is gone. It returns the repository's lock, or nil when
// it no longer holds one, and then removes no files.
func (s *Stores) removeStore(ctx context.Context, ses *session, st Store, last bool, lock *filelock.Lock) (*filelock.Lock, error) {
	lock, err := ses.forgetPartition(ctx, st, lock)
	if lock == nil {
		return nil, err
	}
	dirs := []string{s.layout.recordsDir(st.Key)}
	if last {
		dirs = append(dirs, s.layout.repoStateDir(st.repoKey), s.layout.repoDir(st.repoKey))
	}
	for _, dir := range dirs {
		err = join(err, os.RemoveAll(dir))
	}
	reads := s.layout.readsDir(st.Key)
	// Only this error. One joined earlier is a different leftover, and the path
	// agentErr names can be the reads root, which holds every store's copies.
	removed := s.agentErr(reads, os.RemoveAll(reads))
	if hasCode(removed, CodeAgentRootUnwritable) {
		removed = recode(removed, func(coded *fault.Error) *fault.Error {
			return coded.WithFix(coded.Fix() + ", then delete " + reads +
				", since the store is already forgotten and no command removes it")
		})
	}
	err = join(err, removed)
	return lock, err
}

// ListStores returns the registered stores of every kind, by name. It syncs none,
// and a store whose kind cannot be read is listed with the reason.
func (s *Stores) ListStores(ctx context.Context) ([]StoreStatus, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]StoreStatus, len(reg.stores))
	for i, st := range reg.stores {
		if out[i], err = s.status(reg, st); err != nil {
			return nil, err
		}
		if out[i].Kind, out[i].KindErr = s.kindNow(ctx, st); ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
	}
	return out, nil
}

// StoreStatus is a store with what this machine decides about it.
type StoreStatus struct {
	Store Store
	// ReadOnly reports that this machine refuses every write to the store.
	ReadOnly bool
	// SyncTTL is what this machine saves or defaults to, whatever
	// Options.OverrideSyncTTL is.
	SyncTTL time.Duration
	// LastSync is zero for a store never synced, which a local store never is.
	LastSync time.Time
	// Kind is the store's kind at the head it is read at, or the zero kind when
	// KindErr says why it cannot be read.
	Kind    docformat.StoreKind
	KindErr error
}

func (s *Stores) status(reg registry, st Store) (StoreStatus, error) {
	out := StoreStatus{Store: st, ReadOnly: reg.settings(st.Key).readOnly(), SyncTTL: s.savedTTL(reg, st)}
	if !st.hosted() {
		return out, nil
	}
	rec, err := s.readSync(st.repoKey)
	out.LastSync = rec.Synced
	return out, err
}

// StoreDetails is everything known about one store.
type StoreDetails struct {
	StoreStatus
	// Config is nil when config.cue is missing or does not decode.
	Config *StoreConfig
	// ConfigErr says why Config is nil: STORE_CONFIG_MISSING, for a store that its
	// directory does not hold, or STORE_CONFIG_INVALID.
	ConfigErr error
	// Commit is the commit config.cue was read at.
	Commit string
	// Driver is the driver in effect for a hosted store, also when Config is
	// nil, and empty for a local store, whose repository is its own host.
	Driver docformat.Driver
	// Notices is as in Resolution.
	Notices []Notice
}

// StoreConfig is what a store's config.cue says of its driver and policies.
type StoreConfig struct {
	// Driver is empty when the config names none.
	Driver docformat.Driver
	// DefaultPolicy is the policy at the top of the store.
	DefaultPolicy docformat.Policy
	// PolicyOverrides is the policy set for a directory, by path.
	PolicyOverrides map[string]docformat.Policy
}

// Details returns everything known about a store, from its config.cue at the
// head as a read serves it. A config.cue that cannot be read as a config is
// reported in the result, not as an error.
func (s *Stores) Details(ctx context.Context, store string) (StoreDetails, error) {
	details, err := s.details(ctx, store)
	return details, carry(err, details, details.Notices)
}

func (s *Stores) details(ctx context.Context, store string) (StoreDetails, error) {
	reg, file, err := s.headConfig(ctx, store)
	fail := func(err error) (StoreDetails, error) { return StoreDetails{Notices: file.Notices}, err }
	if file.Store == (Store{}) {
		return fail(err)
	}
	status, statusErr := s.status(reg, file.Store)
	if status.KindErr = err; err == nil {
		status.Kind, status.KindErr = s.decodeKind(file.Store, file.Source)
	}
	if statusErr != nil {
		return fail(join(err, statusErr))
	}
	details := StoreDetails{StoreStatus: status, Commit: file.Commit, Notices: file.Notices, Driver: driverFor(file.Store.Backend, "")}
	var cfg docformat.Config
	if err == nil {
		cfg, err = s.decodeConfig(file.Store, file.Source)
	}
	if configUnusable(err) {
		details.ConfigErr = err
		return details, nil
	}
	if err != nil {
		return fail(err)
	}
	policy, err := cfg.Policies.Resolve("")
	if err != nil {
		return fail(err)
	}
	details.Config = &StoreConfig{Driver: cfg.Driver, DefaultPolicy: policy, PolicyOverrides: cfg.Policies.Paths}
	details.Driver = driverFor(file.Store.Backend, cfg.Driver)
	return details, nil
}

// ConfigFile is a store's config.cue as committed.
type ConfigFile struct {
	Store  Store
	Source []byte
	// Commit is the commit it was read at.
	Commit string
	// Notices is as in Resolution.
	Notices []Notice
}

// ReadConfig returns a store's config.cue as committed at the head, as a read
// serves it, whether or not it decodes. A store with none is
// STORE_CONFIG_MISSING.
func (s *Stores) ReadConfig(ctx context.Context, store string) (ConfigFile, error) {
	_, file, err := s.headConfig(ctx, store)
	if err != nil {
		file = ConfigFile{Notices: file.Notices}
	}
	return file, carry(err, file, file.Notices)
}

// headConfig reads a store's config.cue at the head, under its repository's lock so
// that the store cannot be forgotten meanwhile. A hosted store is synced first
// when it is due, and read at the commit its index was built at when the clone
// lacks config.cue at the head and the host cannot give it. The ConfigFile's
// Store is zero when the store was not found.
func (s *Stores) headConfig(ctx context.Context, store string) (registry, ConfigFile, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return registry{}, ConfigFile{}, err
	}
	st, err := s.findStore(reg, store)
	if err != nil {
		return registry{}, ConfigFile{}, err
	}
	rd := newReading()
	file := ConfigFile{Store: st}
	if err := rd.syncFirst(ctx, s, st, s.syncTTL(reg, st)); err != nil {
		return reg, file, err
	}
	file.Source, file.Commit, err = s.configAt(ctx, rd, st, point{})
	if _, failed := errors.AsType[*fetchError](err); failed && ctx.Err() == nil {
		built, builtErr := s.built(ctx, st)
		if builtErr != nil || built == (point{}) {
			return reg, file, join(err, builtErr)
		}
		rd.fail(st.Key, err)
		file.Source, file.Commit, err = s.configAt(ctx, rd, st, built)
	}
	err = join(err, rd.notice(ctx, s, st, file.Commit))
	file.Notices = rd.notices
	return reg, file, err
}

// configAt reads a store's config.cue at a commit, or at the head for the zero
// point, and returns it with the commit.
func (s *Stores) configAt(ctx context.Context, rd *reading, st Store, commit point) ([]byte, string, error) {
	var src []byte
	var read string
	err := s.fetching(ctx, rd, func() (lacked lack, err error) {
		lock, err := s.lockStore(ctx, st)
		if err != nil {
			return lack{}, err
		}
		defer func() { err = join(err, s.release(lock)) }()
		r := s.repo(st)
		at := commit
		if at == (point{}) {
			head, err := r.head(ctx)
			if err != nil {
				return lack{}, fmt.Errorf("store %s: %w", st.AddressName, err)
			}
			at = st.at(head)
		}
		lacked, err = s.lacking(ctx, st, func() ([]treeFile, error) { return r.file(ctx, at, docformat.ConfigFile) })
		if err != nil || !lacked.none() {
			return lacked, err
		}
		read = at.commit
		src, err = s.config(ctx, st, at)
		return lack{}, err
	})
	return src, read, err
}

// built returns the commit the store's index was built at, or the zero point for a
// store never indexed.
func (s *Stores) built(ctx context.Context, st Store) (_ point, err error) {
	ses, err := s.openSession(ctx, nil, func(registry) ([]Store, error) { return nil, nil })
	if err != nil {
		return point{}, err
	}
	defer func() { err = join(err, ses.close()) }()
	build, err := ses.index.Built(ctx, st.Key)
	return builtAt(build), err
}

// builtAt is the commit that a partition of the index was built at.
func builtAt(b docindex.Build) point { return point{commit: b.Commit, dir: b.Store.Directory} }

// SetAlias sets or replaces a store's alias on this machine and returns the
// store as it is now addressed. Its current alias is accepted again. An error
// after the change carries the Store with fault.WithResult.
func (s *Stores) SetAlias(ctx context.Context, store, alias string) (Store, error) {
	if err := checkStoreName("alias", alias); err != nil {
		return Store{}, err
	}
	return s.changeAlias(ctx, store, func(reg registry, st Store) (string, error) {
		return alias, checkAlias(reg, st.Key, alias)
	})
}

// ClearAlias removes a store's alias and returns the store as it is now
// addressed. It is CONFLICT when another store has the same name, which would
// then mean both. An error after the change carries the Store with
// fault.WithResult.
func (s *Stores) ClearAlias(ctx context.Context, store string) (Store, error) {
	return s.changeAlias(ctx, store, func(reg registry, st Store) (string, error) {
		if other, ok := reg.without(st.Key).nameOwner(st.Name); ok {
			return "", fault.CodeConflict.New(
				fmt.Sprintf("another registered store is named %q, so this one needs an alias: %s", st.Name, describe(other)),
				"keep the alias, or set a different one")
		}
		return "", nil
	})
}

// changeAlias gives a store the alias that choose returns.
func (s *Stores) changeAlias(ctx context.Context, store string, choose func(registry, Store) (string, error)) (Store, error) {
	st, err := s.changeStore(ctx, store, "the alias", func(reg registry, st Store, e *storeEntry) (err error) {
		e.alias, err = choose(reg, st)
		return err
	})
	if err != nil && st != (Store{}) {
		return st, fault.WithResult(err, st)
	}
	return st, err
}

// changeStore replaces the entry of a store with what change makes of it, and
// returns the store as it is now addressed. An error beside a store came after
// the change to what, and says so.
func (s *Stores) changeStore(ctx context.Context, store, what string, change func(registry, Store, *storeEntry) error) (Store, error) {
	var key string
	reg, err := s.updateRegistry(ctx, func(reg registry) (registry, error) {
		st, err := s.findStore(reg, store)
		if err != nil {
			return registry{}, err
		}
		key = st.Key
		changed := reg.editing(key, func(e *storeEntry) { err = change(reg, st, e) })
		return changed, err
	})
	if err != nil && !reg.has(key) {
		return Store{}, err
	}
	st := reg.byKey(key)
	if err != nil {
		err = landed(fmt.Sprintf("%s of store %s changed", what, st.AddressName), err, fixSaved)
	}
	return st, err
}
