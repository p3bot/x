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
	// It is empty only in an entry written before ids were recorded, until the
	// store's next sync records the id of the repository that answers.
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

// Store is a registered store.
type Store struct {
	// Key names everything kept for the store on this machine. It never
	// changes and is never used again.
	Key string
	// Name is the store's canonical name, which its config.cue holds.
	Name string
	// Alias is the store's other name on this machine, or "".
	Alias   string
	Backend Backend
	// Repo is zero for a local store.
	Repo Repo
	// AddressName is the name that addresses of the store are written with:
	// Name, or Alias when another registered store has the same Name.
	AddressName string
}

// NonPortable reports whether addresses of the store are written with its
// alias, and so mean nothing on another machine.
func (s Store) NonPortable() bool { return s.AddressName != s.Name }

// hosted reports that the store's repository here is a blobless clone of one on
// a host.
func (s Store) hosted() bool { return s.Backend != BackendLocal }

// registry is the registered stores by name, then key.
type registry struct{ stores []Store }

func newRegistry(stores []Store) registry {
	stores = slices.Clone(stores)
	named := make(map[string]int, len(stores))
	for _, s := range stores {
		named[s.Name]++
	}
	for i := range stores {
		s := &stores[i]
		s.AddressName = s.Name
		if named[s.Name] > 1 && s.Alias != "" {
			s.AddressName = s.Alias
		}
	}
	slices.SortFunc(stores, func(a, b Store) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Key, b.Key))
	})
	return registry{stores: stores}
}

func (r registry) has(key string) bool {
	return slices.ContainsFunc(r.stores, func(s Store) bool { return s.Key == key })
}

func (r registry) byKey(key string) Store {
	i := slices.IndexFunc(r.stores, func(s Store) bool { return s.Key == key })
	if i < 0 {
		return Store{}
	}
	return r.stores[i]
}

func (r registry) with(st Store) registry {
	return newRegistry(append(slices.Clone(r.stores), st))
}

func (r registry) without(key string) registry {
	return newRegistry(slices.DeleteFunc(slices.Clone(r.stores), func(s Store) bool { return s.Key == key }))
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

// byRepo returns the store of a hosted repository, of which there is at most
// one: the store whose entry has its id, or else its address.
func (r registry) byRepo(repo Repo) (Store, bool) {
	if st, ok := r.byRepoID(repo); ok {
		return st, true
	}
	i := slices.IndexFunc(r.stores, func(s Store) bool { return s.hosted() && s.Repo.same(repo) })
	if i < 0 {
		return Store{}, false
	}
	return r.stores[i], true
}

// otherOf returns a hosted store other than key's whose entry has the id of repo
// or its address.
func (r registry) otherOf(key string, repo Repo) (Store, bool) {
	i := slices.IndexFunc(r.stores, func(s Store) bool {
		if s.Key == key || !s.hosted() {
			return false
		}
		return s.Repo.sameID(repo) || s.Repo.same(repo)
	})
	if i < 0 {
		return Store{}, false
	}
	return r.stores[i], true
}

// byRepoID returns the store whose entry has the id of repo on its host. A repo
// with no id has none.
func (r registry) byRepoID(repo Repo) (Store, bool) {
	i := slices.IndexFunc(r.stores, func(s Store) bool { return s.hosted() && s.Repo.sameID(repo) })
	if i < 0 {
		return Store{}, false
	}
	return r.stores[i], true
}

// checkNew reports why a store of this name and alias cannot be added: names
// and aliases are one input namespace, so each must mean one store. aliasFix is
// the fix of a name that is taken, which an alias settles.
func (s *Stores) checkNew(r registry, name, alias, aliasFix string) error {
	v := s.settings.Vocabulary
	if other, ok := r.aliasOwner(name); ok {
		return fault.CodeConflict.New(
			fmt.Sprintf("%q is the alias of store %s on this machine", name, describe(other)), v.aliasOtherFix(other.Alias))
	}
	if other, ok := r.nameOwner(name); ok && alias == "" {
		return fault.CodeConflict.New(
			fmt.Sprintf("a store named %q is already registered: %s", name, describe(other)), aliasFix)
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

// readRegistry reads the registry file. A missing file is an empty registry.
func (s *Stores) readRegistry() (registry, error) {
	path := s.layout.registryFile()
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
func registryOf(entries map[string]registryEntry) (registry, error) {
	var stores []Store
	for key, e := range entries {
		s := Store{Key: key, Name: e.Name, Alias: e.Alias, Backend: Backend(e.Backend)}
		if e.Repo != nil {
			s.Repo = Repo{Host: e.Repo.Host, Owner: e.Repo.Owner, Name: e.Repo.Name, ID: e.Repo.ID}
		}
		stores = append(stores, s)
	}
	reg := newRegistry(stores)
	for _, s := range reg.stores {
		if err := docaddress.CheckStoreName(s.Name); err != nil {
			return registry{}, fmt.Errorf("store %q: %w", s.Key, err)
		}
		switch s.Backend {
		case BackendLocal, BackendGitHub, BackendGitLab:
		default:
			return registry{}, fmt.Errorf("store %q: unknown backend %q", s.Key, s.Backend)
		}
		if id, ok := strings.CutPrefix(s.Key, s.Name+"-"); !ok || !docaddress.IsID(id) {
			return registry{}, fmt.Errorf("store %q: the key is not %s-<id>", s.Key, s.Name)
		}
		if local := s.Backend == BackendLocal; local != (s.Repo == Repo{}) ||
			!local && (s.Repo.Host == "" || s.Repo.Owner == "" || s.Repo.Name == "") {
			return registry{}, fmt.Errorf("store %q: a hosted store needs a repo host, owner, and name, and a local store has none", s.Key)
		}
		if other, ok := reg.byRepoID(s.Repo); ok && other.Key != s.Key {
			return registry{}, fmt.Errorf("stores %q and %q are one repository, of id %s", other.Key, s.Key, s.Repo.ID)
		}
		if s.Alias == "" {
			continue
		}
		if err := docaddress.CheckStoreName(s.Alias); err != nil {
			return registry{}, fmt.Errorf("store %q alias: %w", s.Key, err)
		}
		if err := checkAlias(reg, s.Key, s.Alias); err != nil {
			return registry{}, fmt.Errorf("store %q: alias %w", s.Key, err)
		}
	}
	for i, s := range reg.stores {
		if s.Alias == "" && i > 0 && slices.ContainsFunc(reg.stores[:i], func(o Store) bool { return o.Name == s.Name && o.Alias == "" }) {
			return registry{}, fmt.Errorf("two stores are named %q with no alias", s.Name)
		}
	}
	return reg, nil
}

// writeRegistry replaces the registry file. The caller holds the Layout lock
// and read reg's origin under it.
func (s *Stores) writeRegistry(reg registry) error {
	entries := make(map[string]registryEntry, len(reg.stores))
	keys := make([]string, len(reg.stores))
	for i, st := range reg.stores {
		e := registryEntry{Name: st.Name, Alias: st.Alias, Backend: string(st.Backend)}
		if st.Repo != (Repo{}) {
			e.Repo = &registryRepo{Host: st.Repo.Host, Owner: st.Repo.Owner, Name: st.Repo.Name, ID: st.Repo.ID}
		}
		keys[i], entries[st.Key] = st.Key, e
	}
	b, err := encodeRegistryFile(keys, entries)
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
