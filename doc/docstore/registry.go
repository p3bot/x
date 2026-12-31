package docstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docaddress"
)

// Backend is where a store's repository lives.
type Backend string

// The backends. A BackendLocal store's repository is on this machine only.
const (
	BackendLocal  Backend = "local"
	BackendGitHub Backend = "github"
	BackendGitLab Backend = "gitlab"
)

// Repo is a hosted repository: its host's id of it, which is its identity, and
// its address on the host, which is only where it was last found.
type Repo struct {
	Host  string
	Owner string
	Name  string
	// ID is the host's id of the repository, which a rename or a transfer keeps.
	// It is empty only in an entry that a user wrote without one, until the
	// repository's next sync records the id of the one that answers.
	ID string
}

// String returns the address, host/owner/name, or "" for the zero Repo.
func (r Repo) String() string {
	if r.Host == "" {
		return ""
	}
	return r.Host + "/" + r.Owner + "/" + r.Name
}

// sameID reports whether r and o are one repository by its host's id. A repo
// with no id is none.
func (r Repo) sameID(o Repo) bool {
	return r.ID != "" && r.ID == o.ID && strings.EqualFold(r.Host, o.Host)
}

// address returns r without its id.
func (r Repo) address() Repo { return Repo{Host: r.Host, Owner: r.Owner, Name: r.Name} }

// same reports whether r and o have one address. GitHub compares owner and
// repository names without case.
func (r Repo) same(o Repo) bool {
	return strings.EqualFold(r.Host, o.Host) && strings.EqualFold(r.Owner, o.Owner) && strings.EqualFold(r.Name, o.Name)
}

// repoKey names what is kept for a repository on this machine: its directory, its
// lock file, and its sync record. It never changes and is never used again.
type repoKey string

// repository is a repository that holds registered stores.
type repository struct {
	key     repoKey
	backend Backend
	// repo is zero for a local store's.
	repo Repo
}

// Store is a registered store.
type Store struct {
	// Key names everything kept for the store alone on this machine. It never
	// changes and is never used again.
	Key string
	// Name is the store's canonical name, which its config.cue holds.
	Name string
	// Alias is the store's other name on this machine, or "".
	Alias string
	// Directory is the store's directory at the root of its repository, as Register
	// last found it, or as it was created. A store in a hosted repository can be moved
	// with git, and Register then corrects this.
	Directory string
	// Backend and Repo are those of the store's repository. Repo is zero for a
	// local store.
	Backend Backend
	Repo    Repo
	// AddressName is the name that addresses of the store are written with:
	// Name, or Alias when another registered store has the same Name.
	AddressName string
	repoKey     repoKey
}

// NonPortable reports whether addresses of the store are written with its
// alias, and so mean nothing on another machine.
func (s Store) NonPortable() bool { return s.AddressName != s.Name }

func (s Store) repository() repository {
	return repository{key: s.repoKey, backend: s.Backend, repo: s.Repo}
}

// hosted reports that the store's repository here is a blobless clone of one on
// a host.
func (s Store) hosted() bool { return s.Backend != BackendLocal }

// registry is the repositories that hold the registered stores. No change to one
// alters another that it was made from.
type registry struct {
	repos []repoEntry
	// stores is every store of repos, by name, then key.
	stores []Store
}

// repoEntry is a repository with the stores registered in it, of which there is
// at least one.
type repoEntry struct {
	repository
	stores []storeEntry
}

// storeEntry is what the registry records of a store beside its repository.
type storeEntry struct {
	key, name, alias, directory string
	settings                    StoreSettings
}

func newRegistry(repos []repoEntry) registry {
	repos = slices.SortedFunc(slices.Values(repos), func(a, b repoEntry) int { return cmp.Compare(a.key, b.key) })
	named := map[string]int{}
	for _, r := range repos {
		for _, e := range r.stores {
			named[e.name]++
		}
	}
	var stores []Store
	for _, r := range repos {
		for _, e := range r.stores {
			st := Store{
				Key: e.key, Name: e.name, Alias: e.alias, Directory: e.directory, AddressName: e.name,
				Backend: r.backend, Repo: r.repo, repoKey: r.key,
			}
			if named[e.name] > 1 && e.alias != "" {
				st.AddressName = e.alias
			}
			stores = append(stores, st)
		}
	}
	slices.SortFunc(stores, func(a, b Store) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Key, b.Key))
	})
	return registry{repos: repos, stores: stores}
}

func (r registry) has(key string) bool {
	return slices.ContainsFunc(r.stores, func(s Store) bool { return s.Key == key })
}

func (r registry) hasRepo(key repoKey) bool {
	return slices.ContainsFunc(r.repos, func(e repoEntry) bool { return e.key == key })
}

func (r registry) byKey(key string) Store {
	i := slices.IndexFunc(r.stores, func(s Store) bool { return s.Key == key })
	if i < 0 {
		return Store{}
	}
	return r.stores[i]
}

// inRepo returns the stores of a repository.
func (r registry) inRepo(key repoKey) []Store {
	return slices.DeleteFunc(slices.Clone(r.stores), func(s Store) bool { return s.repoKey != key })
}

// settings returns what this machine keeps for a store, which is nothing for one
// that is not registered.
func (r registry) settings(key string) StoreSettings {
	for _, repo := range r.repos {
		for _, e := range repo.stores {
			if e.key == key {
				return e.settings
			}
		}
	}
	return StoreSettings{}
}

// with adds a store, and its repository when that has no other.
func (r registry) with(st Store) registry {
	e := storeEntry{key: st.Key, name: st.Name, alias: st.Alias, directory: st.Directory}
	repos := r.clone()
	if i := slices.IndexFunc(repos, func(e repoEntry) bool { return e.key == st.repoKey }); i >= 0 {
		repos[i].stores = append(repos[i].stores, e)
	} else {
		repos = append(repos, repoEntry{repository: st.repository(), stores: []storeEntry{e}})
	}
	return newRegistry(repos)
}

// without removes a store with its settings, and its repository when that has no
// other.
func (r registry) without(key string) registry {
	repos := r.clone()
	for i := range repos {
		repos[i].stores = slices.DeleteFunc(repos[i].stores, func(e storeEntry) bool { return e.key == key })
	}
	return newRegistry(slices.DeleteFunc(repos, func(e repoEntry) bool { return len(e.stores) == 0 }))
}

// editing returns r with the entry of a store as edit leaves it.
func (r registry) editing(key string, edit func(*storeEntry)) registry {
	repos := r.clone()
	for i := range repos {
		for j := range repos[i].stores {
			if e := &repos[i].stores[j]; e.key == key {
				edit(e)
			}
		}
	}
	return newRegistry(repos)
}

// relocated returns r with another address or id for a repository.
func (r registry) relocated(key repoKey, to Repo) registry {
	repos := r.clone()
	for i := range repos {
		if repos[i].key == key {
			repos[i].repo = to
		}
	}
	return newRegistry(repos)
}

func (r registry) clone() []repoEntry {
	repos := slices.Clone(r.repos)
	for i := range repos {
		repos[i].stores = slices.Clone(repos[i].stores)
	}
	return repos
}

var (
	errNoSuchStore = errors.New("no such store")
	errManyStores  = errors.New("several stores have the name, each under an alias")
)

// find returns the store that input names: the one with that alias, or that
// name. Of several stores with the name, it means the one with no alias, whose
// addresses are written with it.
func (r registry) find(input string) (Store, error) {
	var named, plain []Store
	for _, s := range r.stores {
		if s.Alias == input && input != "" {
			return s, nil
		}
		if s.Name == input {
			named = append(named, s)
			if s.Alias == "" {
				plain = append(plain, s)
			}
		}
	}
	switch {
	case len(named) == 1:
		return named[0], nil
	case len(plain) == 1:
		return plain[0], nil
	case len(named) == 0:
		return Store{}, errNoSuchStore
	}
	return Store{}, errManyStores
}

// findStore is find with a coded error.
func (s *Stores) findStore(r registry, input string) (Store, error) {
	st, err := r.find(input)
	switch {
	case errors.Is(err, errManyStores):
		var aliases []string
		for _, other := range r.stores {
			if other.Name == input {
				aliases = append(aliases, other.Alias)
			}
		}
		return Store{}, fault.Ambiguous("store", input, aliases,
			"name the store by one of these aliases", "name the store by its alias")
	case err != nil:
		return Store{}, fault.CodeNotFound.New(fmt.Sprintf("no store is registered as %q", input),
			s.settings.Vocabulary.storeFix())
	}
	return st, nil
}

// inRepoNamed returns the store of a repository with the canonical name, of which
// there is at most one.
func (r registry) inRepoNamed(key repoKey, name string) (Store, bool) {
	for _, s := range r.inRepo(key) {
		if s.Name == name {
			return s, true
		}
	}
	return Store{}, false
}

// nameOwner returns the store that has name as its canonical name.
func (r registry) nameOwner(name string) (Store, bool) {
	i := slices.IndexFunc(r.stores, func(s Store) bool { return s.Name == name })
	if i < 0 {
		return Store{}, false
	}
	return r.stores[i], true
}

func (r registry) aliasOwner(alias string) (Store, bool) {
	i := slices.IndexFunc(r.stores, func(s Store) bool { return s.Alias == alias })
	if i < 0 || alias == "" {
		return Store{}, false
	}
	return r.stores[i], true
}

// byRepo returns the first store of a hosted repository, of which the registry
// has at most one entry: the one with its id, or else its address.
func (r registry) byRepo(repo Repo) (Store, bool) {
	for _, same := range []func(Repo) bool{repo.sameID, repo.same} {
		if i := slices.IndexFunc(r.stores, func(s Store) bool { return s.hosted() && same(s.Repo) }); i >= 0 {
			return r.stores[i], true
		}
	}
	return Store{}, false
}

// otherOf returns a store of a hosted repository other than key's whose entry has
// the id of repo or its address.
func (r registry) otherOf(key repoKey, repo Repo) (Store, bool) {
	i := slices.IndexFunc(r.stores, func(s Store) bool {
		return s.repoKey != key && s.hosted() && (s.Repo.sameID(repo) || s.Repo.same(repo))
	})
	if i < 0 {
		return Store{}, false
	}
	return r.stores[i], true
}

// checkNew reports why a store of this name and alias cannot be added: names
// and aliases are one input namespace, so each must mean one store. nameFix is
// the fix of a name that is taken. It does not ask whether the store's repository
// has another of the name, which no alias allows.
func (s *Stores) checkNew(r registry, name, alias, nameFix string) error {
	v := s.settings.Vocabulary
	if other, ok := r.aliasOwner(name); ok {
		return fault.CodeConflict.New(
			fmt.Sprintf("%q is the alias of store %s on this machine", name, describe(other)), v.aliasOtherFix(other.Alias))
	}
	if other, ok := r.nameOwner(name); ok && alias == "" {
		return fault.CodeConflict.New(
			fmt.Sprintf("a store named %q is already registered: %s", name, describe(other)), nameFix)
	}
	if alias == "" {
		return nil
	}
	if alias == name {
		return fault.CodeConflict.New(fmt.Sprintf("the alias %q is the store's own name", alias), "choose another alias")
	}
	return checkAlias(r, "", alias)
}

// checkAlias reports why the store key cannot take alias.
func checkAlias(r registry, key, alias string) error {
	other, ok := r.nameOwner(alias)
	what := "name"
	if !ok {
		other, ok = r.aliasOwner(alias)
		what = "alias"
	}
	if !ok || (what == "alias" && other.Key == key) {
		return nil
	}
	return fault.CodeConflict.New(
		fmt.Sprintf("%q is already the %s of a registered store: %s", alias, what, describe(other)), "choose another alias")
}

// describe tells two stores of one name apart.
func describe(s Store) string {
	if s.Backend == BackendLocal {
		return "local " + s.AddressName
	}
	return s.Repo.String()
}

func checkStoreName(what, name string) error {
	if err := docaddress.CheckStoreName(name); err != nil {
		return invalidArgument(fmt.Sprintf("invalid %s: %v", what, err),
			fmt.Sprintf("use lowercase letters and digits in hyphen-separated words, 1 to %d characters", docaddress.StoreNameMax)).
			WithCause(err)
	}
	return nil
}

func (s *Stores) readRegistry() (registry, error) { return s.layout.readRegistry() }

// readRegistry reads the registry file. A missing file is an empty registry.
func (l Layout) readRegistry() (registry, error) {
	path := l.registryFile()
	src, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return registry{}, nil
	}
	if err != nil {
		return registry{}, fmt.Errorf("docstore: read registry: %w", err)
	}
	entries, err := decodeRegistryFile(path, src)
	var reg registry
	if err == nil {
		reg, err = registryOf(entries)
	}
	if err != nil {
		return registry{}, fault.CodeConfigInvalid.New(
			fmt.Sprintf("the store registry %s is not valid: %v", path, err), "correct the file, or restore it from a backup").
			WithCause(err)
	}
	return reg, nil
}

// registryOf checks what the schema cannot say. A key becomes a path, so it is
// held to its exact form.
func registryOf(entries []registryRepository) (registry, error) {
	repos := make([]repoEntry, len(entries))
	seen := map[string]bool{}
	for i, e := range entries {
		r := repoEntry{repository: repository{key: repoKey(e.Key), backend: Backend(e.Backend)}}
		if e.Repo != nil {
			r.repo = Repo(*e.Repo)
		}
		if err := r.validate(); err != nil {
			return registry{}, fmt.Errorf("repository %q: %w", e.Key, err)
		}
		if len(e.Stores) == 0 || (len(e.Stores) > 1 && r.backend == BackendLocal) {
			return registry{}, fmt.Errorf("repository %q has %d stores: a local repository has one, and a hosted one has at least one", e.Key, len(e.Stores))
		}
		names := map[string]bool{}
		for _, st := range e.Stores {
			entry, err := storeEntryOf(st)
			switch {
			case err != nil:
			case seen[st.Key]:
				err = errors.New("another repository has the key too")
			case names[st.Name]:
				err = fmt.Errorf("another store of the repository is named %s too, and their locks would mix", st.Name)
			}
			if err != nil {
				return registry{}, fmt.Errorf("store %q: %w", st.Key, err)
			}
			seen[st.Key], names[st.Name] = true, true
			r.stores = append(r.stores, entry)
		}
		repos[i] = r
	}
	reg := newRegistry(repos)
	for _, r := range reg.repos {
		if other, ok := reg.otherOf(r.key, r.repo); ok && r.backend != BackendLocal {
			return registry{}, fmt.Errorf("repositories %q and %q are one repository, %s", r.key, other.repoKey, r.repo)
		}
	}
	for i, s := range reg.stores {
		if s.Alias != "" {
			if err := checkAlias(reg, s.Key, s.Alias); err != nil {
				return registry{}, fmt.Errorf("store %q: alias %w", s.Key, err)
			}
		} else if slices.ContainsFunc(reg.stores[:i], func(o Store) bool { return o.Name == s.Name && o.Alias == "" }) {
			return registry{}, fmt.Errorf("two stores are named %q with no alias", s.Name)
		}
	}
	return reg, nil
}

func (r repository) validate() error {
	switch r.backend {
	case BackendLocal, BackendGitHub, BackendGitLab:
	default:
		return fmt.Errorf("unknown backend %q", r.backend)
	}
	at := strings.LastIndex(string(r.key), "-")
	if at < 0 || docaddress.CheckStoreName(string(r.key[:at])) != nil || !docaddress.IsID(string(r.key[at+1:])) {
		return errors.New("the key is not <name>-<id>")
	}
	if local := r.backend == BackendLocal; local != (r.repo == Repo{}) ||
		!local && (r.repo.Host == "" || r.repo.Owner == "" || r.repo.Name == "") {
		return errors.New("a hosted repository needs a repo host, owner, and name, and a local one has none")
	}
	return nil
}

func storeEntryOf(e registryStore) (storeEntry, error) {
	if err := docaddress.CheckStoreName(e.Name); err != nil {
		return storeEntry{}, err
	}
	if id, ok := strings.CutPrefix(e.Key, e.Name+"-"); !ok || !docaddress.IsID(id) {
		return storeEntry{}, fmt.Errorf("the key is not %s-<id>", e.Name)
	}
	if e.Alias != "" {
		if err := docaddress.CheckStoreName(e.Alias); err != nil {
			return storeEntry{}, fmt.Errorf("alias: %w", err)
		}
	}
	if err := checkDirectory(e.Directory); err != nil {
		return storeEntry{}, err
	}
	set, err := decodeSettings(e.Settings)
	if err != nil {
		return storeEntry{}, err
	}
	return storeEntry{key: e.Key, name: e.Name, alias: e.Alias, directory: e.Directory, settings: set}, nil
}

// writeRegistry replaces the registry file. The caller holds the Layout lock
// and read reg's origin under it.
func (s *Stores) writeRegistry(reg registry) error {
	entries := make([]registryRepository, len(reg.repos))
	for i, r := range reg.repos {
		entries[i] = registryRepository{Key: string(r.key), Backend: string(r.backend)}
		if r.repo != (Repo{}) {
			repo := registryRepo(r.repo)
			entries[i].Repo = &repo
		}
		for _, e := range r.stores {
			entries[i].Stores = append(entries[i].Stores, registryStore{
				Key: e.key, Name: e.name, Alias: e.alias, Directory: e.directory, Settings: encodeSettings(e.settings),
			})
		}
	}
	b, err := encodeRegistryFile(entries)
	if err != nil {
		return fmt.Errorf("docstore: encode registry: %w", err)
	}
	if err := xdg.Ensure(s.layout.Config); err != nil {
		return fmt.Errorf("docstore: %w", err)
	}
	if err := atomicfile.Write(s.layout.registryFile(), b, 0o600); err != nil {
		return fmt.Errorf("docstore: write registry: %w", err)
	}
	return nil
}

// loadRegistry checks the state version and reads the registry.
func (s *Stores) loadRegistry(ctx context.Context) (_ registry, err error) {
	lock, err := s.lockLayout(ctx)
	if err != nil {
		return registry{}, err
	}
	defer func() { err = join(err, lock.Release()) }()
	return s.readRegistry()
}

// errKeepRegistry from a change leaves the registry file as it is.
var errKeepRegistry = errors.New("the registry needs no change")

// updateRegistry replaces the registry with what change makes of it, as one
// step under the Layout lock. A registry returned with an error is in place.
func (s *Stores) updateRegistry(ctx context.Context, change func(registry) (registry, error)) (_ registry, err error) {
	lock, err := s.lockLayout(ctx)
	if err != nil {
		return registry{}, err
	}
	defer func() { err = join(err, lock.Release()) }()
	reg, err := s.readRegistry()
	if err != nil {
		return registry{}, err
	}
	changed, err := change(reg)
	if errors.Is(err, errKeepRegistry) {
		return reg, nil
	}
	if err != nil {
		return registry{}, err
	}
	reg = changed
	err = s.writeRegistry(reg)
	if err != nil && !errors.Is(err, atomicfile.ErrNotDurable) {
		return registry{}, err
	}
	return reg, err
}
