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
	"github.com/p3bot/x/git/githost"
)

// NewLocalStore is a local store to create.
type NewLocalStore struct {
	// Name is the store's canonical name, which never changes.
	Name string
	// Alias is required when a registered store already has the name.
	Alias string
	// Schema is the row schema its config.cue starts with. It may be empty.
	Schema docformat.Schema
}

// CreatedStore is a store that InitLocal created.
type CreatedStore struct {
	Store Store
	// Path is its repository.
	Path string
	// Commit is its first commit, which holds only config.cue.
	Commit string
	Cost   githost.Cost
}

// InitLocal creates a store in a new repository on this machine and registers
// it. A failure leaves neither, unless it came after the store was registered,
// which leaves both and carries the CreatedStore with fault.WithResult.
func (s *Stores) InitLocal(ctx context.Context, n NewLocalStore) (_ CreatedStore, err error) {
	if err := checkStoreName("store name", n.Name); err != nil {
		return CreatedStore{}, err
	}
	if n.Alias != "" {
		if err := checkStoreName("alias", n.Alias); err != nil {
			return CreatedStore{}, err
		}
	}
	config, err := docformat.EncodeConfig(docformat.Config{Name: n.Name, Schema: n.Schema})
	if err != nil {
		return CreatedStore{}, invalidArgument("the field schema is not valid: "+err.Error(), "correct the schema").WithCause(err)
	}

	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return CreatedStore{}, err
	}
	if err := s.checkNew(reg, n.Name, n.Alias); err != nil {
		return CreatedStore{}, err
	}
	st := Store{Name: n.Name, Alias: n.Alias, Backend: BackendLocal}
	// The key is not minted yet, and "" is no other store's.
	with := reg.with(st)
	author, err := s.identity(ctx, with, with.byKey(""))
	if err != nil {
		return CreatedStore{}, err
	}

	if st.Key, err = s.makeRepoDir(reg, n.Name); err != nil {
		return CreatedStore{}, err
	}
	r := s.repo(st)
	defer func() {
		if err != nil {
			err = join(err, s.discardRepo(st.Key))
		}
	}()
	commit, cost, err := s.create(ctx, r, config, author, s.settings.CommitPrefix+"store init "+n.Name)
	if err != nil {
		return CreatedStore{}, fmt.Errorf("create store %s: %w", n.Name, err)
	}
	// The repository is built outside the Layout lock, so another process may
	// have taken the name since.
	reg, err = s.updateRegistry(ctx, func(reg registry) (registry, error) {
		if err := s.checkNew(reg, n.Name, n.Alias); err != nil {
			return registry{}, err
		}
		return reg.with(st), nil
	})
	if err != nil && !reg.has(st.Key) {
		return CreatedStore{}, err
	}
	created := CreatedStore{Store: reg.byKey(st.Key), Path: r.dir, Commit: commit, Cost: cost}
	if err != nil {
		err = fmt.Errorf("store %s is created, but not cleanly: %w", created.Store.AddressName, err)
		return created, fault.WithResult(err, created)
	}
	return created, nil
}

// discardRepo removes the repository of a store whose init failed. The registry
// can have been replaced before the failure, such as one to sync its directory,
// and a registered store keeps its repository.
func (s *Stores) discardRepo(key string) error {
	if reg, err := s.readRegistry(); err != nil || reg.has(key) {
		return err
	}
	return os.RemoveAll(s.layout.repoDir(key))
}

// makeRepoDir mints the key of a new store and creates its empty repository
// directory, which reserves the key. A key that is taken is an error, not a
// retry: random ids are too many for chance to repeat one.
func (s *Stores) makeRepoDir(reg registry, name string) (string, error) {
	if err := xdg.Ensure(s.layout.reposDir()); err != nil {
		return "", fmt.Errorf("docstore: %w", err)
	}
	id, err := docformat.MintID(s.rand)
	if err != nil {
		return "", fmt.Errorf("docstore: %w", err)
	}
	key := name + "-" + id
	if !reg.has(key) {
		err = os.Mkdir(s.layout.repoDir(key), 0o700)
	}
	if reg.has(key) || errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("docstore: the new store key %s is already taken, so the random source may be repeating itself", key)
	}
	if err != nil {
		return "", fmt.Errorf("docstore: %w", err)
	}
	return key, nil
}

// ForgottenStore is a store that Forget removed from this machine.
type ForgottenStore struct {
	Store Store
	// Path is the repository that was deleted.
	Path string
	// OnlyCopy reports that the repository was a local store's, which exists
	// nowhere else.
	OnlyCopy bool
}

// Forget removes a store from this machine: its registry entry, index
// partition, records, files copied out for reading, and repository. A store
// with any checkout is refused with CHECKED_OUT, changing nothing. Whether to
// ask before deleting a local store's only copy is the caller's decision, from
// its Backend.
//
// An error after the registry entry is gone carries the ForgottenStore with
// fault.WithResult. What it left behind is never used again.
func (s *Stores) Forget(ctx context.Context, store string) (ForgottenStore, error) {
	forgotten, err := s.forget(ctx, store)
	if err != nil && forgotten != (ForgottenStore{}) {
		err = fmt.Errorf("store %s is forgotten, but not cleanly: %w", forgotten.Store.AddressName, err)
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
	lock, err := s.lockStore(ctx, st.Key)
	if err != nil {
		return ForgottenStore{}, err
	}
	defer func() {
		if lock != nil {
			err = join(err, s.release(lock))
		}
	}()
	if err := s.refuseCheckouts(st); err != nil {
		return ForgottenStore{}, err
	}
	// Opened before the registry changes, so an index that cannot be opened
	// leaves the store registered.
	ses := &session{stores: s, reg: reg, covered: []Store{st}}
	if err := ses.open(ctx); err != nil {
		return ForgottenStore{}, err
	}
	defer func() { err = join(err, ses.close()) }()
	err = s.writeRegistry(reg.without(st.Key))
	if err != nil && !errors.Is(err, atomicfile.ErrNotDurable) {
		return ForgottenStore{}, err
	}

	// Nothing retries what follows, so no failure stops the rest.
	err = join(err, s.release(layoutLock))
	var removeErr error
	lock, removeErr = s.removeStore(ctx, ses, st.Key, lock)
	forgotten := ForgottenStore{Store: st, Path: s.layout.repoDir(st.Key), OnlyCopy: st.Backend == BackendLocal}
	return forgotten, join(err, removeErr)
}

// removeStore removes what is kept for a store that is out of the registry. It
// returns the store's lock, or nil when it no longer holds one, and then
// removes no files.
func (s *Stores) removeStore(ctx context.Context, ses *session, key string, lock *filelock.Lock) (*filelock.Lock, error) {
	lock, err := ses.forgetPartition(ctx, key, lock)
	if lock == nil {
		return nil, err
	}
	for _, dir := range []string{s.layout.recordsDir(key), s.layout.readsDir(key), s.layout.repoDir(key)} {
		err = join(err, os.RemoveAll(dir))
	}
	return lock, err
}

func (s *Stores) refuseCheckouts(st Store) error {
	entries, err := os.ReadDir(s.layout.checkoutsDir(st.Key))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("docstore: read checkout records: %w", err)
	}
	if len(entries) == 0 {
		return nil
	}
	return CodeCheckedOut.New(fmt.Sprintf("store %s has a checkout on this machine", st.AddressName),
		s.settings.Vocabulary.checkedOutFix())
}

// ListStores returns the registered stores, by name.
func (s *Stores) ListStores(ctx context.Context) ([]StoreStatus, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]StoreStatus, len(reg.stores))
	for i, st := range reg.stores {
		out[i] = s.status(reg, st)
	}
	return out, nil
}

// StoreStatus is a store with what this machine decides about it.
type StoreStatus struct {
	Store Store
	// ReadOnly reports that this machine refuses every write to the store.
	ReadOnly bool
	SyncTTL  time.Duration
	// LastSync is zero for a store never synced, which a local store never is.
	LastSync time.Time
}

func (s *Stores) status(reg registry, st Store) StoreStatus {
	set := s.settings.store(reg, st)
	return StoreStatus{Store: st, ReadOnly: set.ReadOnly, SyncTTL: s.settings.syncTTL(set)}
}

// StoreDetails is everything known about one store.
type StoreDetails struct {
	StoreStatus
	// Config is nil when config.cue at the head is missing or does not decode.
	Config *StoreConfig
	// ConfigErr says why Config is nil: STORE_CONFIG_MISSING or
	// STORE_CONFIG_INVALID.
	ConfigErr error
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

// Details returns everything known about a store. A config.cue that cannot be
// read as a config is reported in the result, not as an error.
func (s *Stores) Details(ctx context.Context, store string) (StoreDetails, error) {
	reg, st, src, err := s.headConfig(ctx, store)
	details := StoreDetails{StoreStatus: s.status(reg, st)}
	var cfg docformat.Config
	if err == nil {
		cfg, err = s.decodeConfig(st, src)
	}
	if coded, ok := errors.AsType[*fault.Error](err); ok &&
		(coded.Code() == CodeStoreConfigMissing.String() || coded.Code() == CodeStoreConfigInvalid.String()) {
		details.ConfigErr = err
		return details, nil
	}
	if err != nil {
		return StoreDetails{}, err
	}
	policy, err := cfg.Policies.Resolve("")
	if err != nil {
		return StoreDetails{}, err
	}
	details.Config = &StoreConfig{Driver: cfg.Driver, DefaultPolicy: policy, PolicyOverrides: cfg.Policies.Paths}
	return details, nil
}

// ReadConfig returns a store's config.cue as committed at the head, whether or
// not it decodes. A store with none is STORE_CONFIG_MISSING.
func (s *Stores) ReadConfig(ctx context.Context, store string) ([]byte, error) {
	_, _, src, err := s.headConfig(ctx, store)
	return src, err
}

// headConfig reads a store's config.cue at the head, under the store's lock so
// that the store cannot be forgotten meanwhile.
func (s *Stores) headConfig(ctx context.Context, store string) (_ registry, _ Store, _ []byte, err error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return registry{}, Store{}, nil, err
	}
	st, err := s.findStore(reg, store)
	if err != nil {
		return registry{}, Store{}, nil, err
	}
	lock, err := s.lockStore(ctx, st.Key)
	if err != nil {
		return registry{}, Store{}, nil, err
	}
	defer func() { err = join(err, s.release(lock)) }()
	head, err := s.repo(st).head(ctx)
	if err != nil {
		return reg, st, nil, fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	src, err := s.config(ctx, st, head)
	return reg, st, src, err
}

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
	var key string
	reg, err := s.updateRegistry(ctx, func(reg registry) (registry, error) {
		st, err := s.findStore(reg, store)
		if err != nil {
			return registry{}, err
		}
		key = st.Key
		if st.Alias, err = choose(reg, st); err != nil {
			return registry{}, err
		}
		return reg.without(key).with(st), nil
	})
	if err != nil && !reg.has(key) {
		return Store{}, err
	}
	st := reg.byKey(key)
	if err != nil {
		err = fmt.Errorf("the alias of store %s is changed, but not cleanly: %w", st.AddressName, err)
		return st, fault.WithResult(err, st)
	}
	return st, nil
}
