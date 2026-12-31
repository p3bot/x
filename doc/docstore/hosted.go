package docstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// gitHubHost is the only host whose repositories can hold a store.
const gitHubHost = "github.com"

// parseRepo reads the address of a hosted repository: host/owner/repo, or an
// HTTPS URL. An address that is not one is never quoted in the error, as a
// pasted URL can hold a token.
func parseRepo(address string) (Repo, error) {
	malformed := invalidArgument("the repository address is not host/owner/repo or an HTTPS URL",
		"name the repository as "+gitHubHost+"/<owner>/<repo>")
	// No host, owner, or name holds either: an @ follows a credential, and a %
	// would hide a slash.
	if strings.ContainsAny(address, "@%") {
		return Repo{}, malformed
	}
	at, isURL := address, strings.Contains(address, "://")
	var u *url.URL
	if isURL {
		var err error
		if u, err = url.Parse(address); err != nil {
			return Repo{}, malformed
		}
		at = u.Hostname() + strings.TrimSuffix(u.Path, "/")
	}
	host, rest, _ := strings.Cut(at, "/")
	host = strings.ToLower(host)
	owner, name, ok := strings.Cut(rest, "/")
	if host != "" && host != gitHubHost && (ok || strings.Contains(host, ".")) {
		return Repo{}, invalidArgument(fmt.Sprintf("stores on %q are not supported yet", host),
			"name a repository on "+gitHubHost)
	}
	if isURL && (u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") || u.RawQuery != "" || u.Fragment != "") {
		return Repo{}, malformed
	}
	repo := Repo{Host: host, Owner: owner, Name: strings.TrimSuffix(name, ".git")}
	if host != gitHubHost || errors.Join(githost.ValidateGitHubName(repo.Owner), githost.ValidateGitHubName(repo.Name)) != nil {
		return Repo{}, malformed
	}
	return repo, nil
}

// cloneDirPrefix starts the name of a directory that holds a clone not in use:
// a new one before Register or ReplaceClone puts it at its key, which never starts
// with a dot, and an old one that ReplaceClone took away.
const cloneDirPrefix = ".clone-"

// gitHubRepo returns the host of a GitHub repository, the same one each time for
// one rd: its driver keeps the node id that a read of the repository gives, which
// a ref update needs, and what the host holds of an upload. It reaches no host,
// and is UNAUTHENTICATED without a token.
func (s *Stores) gitHubRepo(ctx context.Context, rd *reading, repo Repo) (*githost.Host, error) {
	if rd != nil && rd.hosts[repo.address()] != nil {
		return rd.hosts[repo.address()], nil
	}
	driver, err := githost.NewGitHub(ctx, repo.Owner, repo.Name, s.gitHub)
	if err != nil {
		return nil, err
	}
	host := s.newHost(driver)
	if rd != nil {
		rd.hosts[repo.address()] = host
	}
	return host, nil
}

// identify asks the host which repository is at repo's address, and returns it
// with its id and the address the host has it under now, which differs when it
// was renamed or transferred, with the host of that address and the host's info.
func (s *Stores) identify(ctx context.Context, repo Repo) (Repo, githost.RepoInfo, *githost.Host, error) {
	host, err := s.gitHubRepo(ctx, nil, repo)
	if err != nil {
		return Repo{}, githost.RepoInfo{}, nil, err
	}
	info, err := host.RepoInfo(ctx)
	if err != nil {
		return Repo{}, githost.RepoInfo{}, nil, repoError(repo, err)
	}
	now := Repo{Host: repo.Host, Owner: info.Owner, Name: info.Name, ID: info.ID}
	if now.address() != repo.address() {
		if host, err = s.gitHubRepo(ctx, nil, now); err != nil {
			return Repo{}, githost.RepoInfo{}, nil, err
		}
	}
	return now, info, host, nil
}

// repoError is a host's error about repo. githost does not know how the user
// named the repository, so the fix of one not found is given here.
func repoError(repo Repo, err error) error {
	if !hasCode(err, fault.CodeNotFound) {
		return err
	}
	if _, ok := errors.AsType[*githost.MissingObjectError](err); ok {
		return withFix(err, "run the command again")
	}
	return withFix(err, "check the address "+repo.String()+", and that the token can read the repository")
}

// cloneError is a host's error about the clone or fetch of repo into dir, with
// the fix of a clone that git could not write there.
func cloneError(repo Repo, dir string, err error) error {
	if !hasCode(err, githost.CodeCloneUnwritable) {
		return repoError(repo, err)
	}
	return withFix(err, "ask the user to make "+dir+" and everything in it writable by this user"+inSandbox+", or to free space on its disk, then run the command again")
}

// configBlob returns the blob of config.cue in the store that repo holds at
// head, or "" when it holds no .docstore entry. An entry that is not a store is
// STORE_CONFIG_MISSING. It reads the trees of the clone r alone.
func (r repo) configBlob(ctx context.Context, repo Repo, head githost.RefValue) (string, error) {
	if head.IsAbsent() {
		return "", nil
	}
	mode, _, err := r.entry(ctx, head.ID(), docformat.StoreDir)
	if err != nil {
		return "", fmt.Errorf("find the store in %s: %w", repo, err)
	}
	if mode == "" {
		return "", nil
	}
	mode, blob, err := r.entry(ctx, head.ID(), configPath)
	if err != nil {
		return "", fmt.Errorf("find config.cue in %s: %w", repo, err)
	}
	if !isRegular(mode) {
		return "", CodeStoreConfigMissing.New(
			fmt.Sprintf("%s holds %s, but no file %s", repo, docformat.StoreDir, configPath),
			"ask the user to restore "+configPath+" in "+repo.String()+" with git or on the host")
	}
	return blob, nil
}

// RegisteredStore is a store that Register made known to this machine.
type RegisteredStore struct {
	Store Store
	// Kind is the store's kind, which need not be the tool's own. It is the zero kind
	// for an existing store whose kind cannot be read.
	Kind docformat.StoreKind
	// Path is its clone.
	Path string
	// Existing reports that the repository was already registered, under the
	// address given or, as its id on the host showed, under one it moved from.
	// Store is then as it was, whatever alias was asked for, but for its address,
	// which a move changes in its entry and its clone.
	Existing bool
	// Notices holds a Notice with MovedFrom when the repository was registered
	// under an address it has since moved from, and the entry and the clone
	// followed it, as every operation reports a move it finds.
	Notices []Notice
}

// Register adds the store that a hosted repository holds to this machine, with
// a blobless clone of the repository. address is host/owner/repo or an HTTPS
// URL. alias may be empty, and is required when a registered store already has
// the store's name.
//
// An address that a registered store has is that store, and no host is asked.
// Otherwise the host says which repository is there: one that a registered
// store has under another address, as after a rename or a transfer, is that
// store, whose repository's entry and clone then take the address the host has
// it under now. A new store is registered under that address too.
//
// A repository that holds no store is NO_STORE. A failure leaves neither entry
// nor clone, unless it came after the store was registered, which leaves both
// and carries the RegisteredStore with fault.WithResult.
func (s *Stores) Register(ctx context.Context, address, alias string) (RegisteredStore, error) {
	out, err := s.register(ctx, address, alias)
	if err != nil && out.Store != (Store{}) {
		err = landed(fmt.Sprintf("store %s is registered", out.Store.AddressName), err, s.settings.Vocabulary.savedFix(out.Store))
		err = fault.WithResult(err, out)
	}
	return out, err
}

func (s *Stores) register(ctx context.Context, address, alias string) (out RegisteredStore, err error) {
	defer func() {
		if out.Existing && ctx.Err() == nil {
			// What is wrong with the config of a store already here is for its reads to say.
			out.Kind, _ = s.kindNow(ctx, out.Store)
		}
	}()
	repo, err := parseRepo(address)
	if err != nil {
		return RegisteredStore{}, err
	}
	if err := checkNewAlias(alias); err != nil {
		return RegisteredStore{}, err
	}
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return RegisteredStore{}, err
	}
	if held, ok := reg.byRepo(repo); ok {
		return RegisteredStore{Store: held, Path: s.layout.repoDir(held.repoKey), Existing: true}, nil
	}
	repo, _, host, err := s.identify(ctx, repo)
	if err != nil {
		return RegisteredStore{}, err
	}
	if held, ok := reg.byRepo(repo); ok {
		was := held.Repo
		if held, err = s.adoptRepo(ctx, held, repo); err == nil {
			err = s.withStore(ctx, held, func() error { return s.followEntry(ctx, s.repo(held), held) })
		}
		if err != nil {
			return RegisteredStore{}, err
		}
		out := RegisteredStore{Store: held, Path: s.layout.repoDir(held.repoKey), Existing: true}
		if !was.same(held.Repo) {
			out.Notices = []Notice{{Store: held, MovedFrom: was}}
		}
		return out, nil
	}

	if err := xdg.Ensure(s.layout.reposDir()); err != nil {
		return RegisteredStore{}, fmt.Errorf("docstore: %w", err)
	}
	// The store's name, and so its key, is known only from the clone.
	dir, err := os.MkdirTemp(s.layout.reposDir(), cloneDirPrefix)
	if err != nil {
		return RegisteredStore{}, fmt.Errorf("docstore: %w", err)
	}
	// Once the clone has moved to its key, this finds nothing.
	defer func() { err = join(err, os.RemoveAll(dir)) }()
	started := s.now()
	cfg, err := s.cloneStore(ctx, host, repo, dir)
	if err != nil {
		return RegisteredStore{}, err
	}

	name := cfg.Name
	st := Store{Name: name, Alias: alias, Backend: BackendGitHub, Repo: repo}
	if st, err = s.reserveKeys(reg, st, func(to string) error { return renameNew(dir, to) }); err != nil {
		return RegisteredStore{}, err
	}
	var held Store
	defer func() {
		if held.Key != st.Key {
			err = join(err, s.discardClone(st))
		}
	}()
	v := s.settings.Vocabulary
	held, err = s.addHosted(ctx, st, func(reg registry) error {
		return s.checkNew(reg, name, alias, v.aliasNewFix(v.StoreRegister, arg(repo.String())))
	})
	if held == (Store{}) {
		return RegisteredStore{}, err
	}
	if err == nil && held.Key == st.Key {
		err = s.recordClone(ctx, st, started)
	}
	return RegisteredStore{Store: held, Kind: cfg.Kind, Path: s.layout.repoDir(held.repoKey), Existing: held.Key != st.Key}, err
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

// renameNew renames the directory from to a path where there is nothing. A
// rename alone replaces an empty directory on some systems.
func renameNew(from, to string) error {
	if _, err := os.Lstat(to); !errors.Is(err, fs.ErrNotExist) {
		return cmp.Or(err, fs.ErrExist)
	}
	return os.Rename(from, to)
}

// cloneStore clones repo into the empty directory dir, fetches its config.cue,
// and returns the config of the store it holds.
func (s *Stores) cloneStore(ctx context.Context, host *githost.Host, repo Repo, dir string) (docformat.Config, error) {
	config, err := s.cloneConfig(ctx, host, repo, dir)
	if err != nil {
		return docformat.Config{}, err
	}
	cfg, err := docformat.DecodeConfig(config)
	if err != nil {
		return docformat.Config{}, CodeStoreConfigInvalid.New(fmt.Sprintf("the store config of %s is not valid: %v", repo, err),
			"ask the user to correct "+configPath+" in "+repo.String()+" with git or on the host").WithCause(err)
	}
	return cfg, nil
}

func (s *Stores) cloneConfig(ctx context.Context, host *githost.Host, repo Repo, dir string) ([]byte, error) {
	// dir is gone once the register fails, so the fix names where it was.
	if err := host.Clone(ctx, dir); err != nil {
		return nil, cloneError(repo, s.layout.reposDir(), err)
	}
	r := s.cloneAt(repo, dir)
	_, head, err := r.branch(ctx)
	if err != nil {
		return nil, fmt.Errorf("find the head of %s: %w", repo, err)
	}
	blob, err := r.configBlob(ctx, repo, head)
	if err != nil {
		return nil, err
	}
	if blob == "" {
		return nil, CodeNoStore.New(fmt.Sprintf("%s holds no document store", repo), s.settings.Vocabulary.noStoreFix(repo))
	}
	if err := host.FetchObjects(ctx, dir, []string{blob}); err != nil {
		return nil, cloneError(repo, s.layout.reposDir(), err)
	}
	src, err := r.run(ctx, nil, "cat-file", "blob", blob)
	if err != nil {
		return nil, fmt.Errorf("read config.cue of %s: %w", repo, err)
	}
	return src, nil
}

// cloneAt is a clone that no registered store has yet.
func (s *Stores) cloneAt(hosted Repo, dir string) repo {
	return repo{store: hosted.String(), dir: dir, git: s.git, repair: func() string { return "run the command again" }}
}

// discardClone removes what is kept for a hosted store that was not registered.
// Unlike discardRepo it does not need a readable registry: addHosted has said
// that the store is not there, and a clone is never the only copy.
func (s *Stores) discardClone(st Store) error {
	var err error
	for _, dir := range []string{s.layout.repoDir(st.repoKey), s.layout.repoStateDir(st.repoKey), s.layout.recordsDir(st.Key)} {
		err = join(err, os.RemoveAll(dir))
	}
	return err
}

// addHosted adds st to the registry, unless check refuses it. It returns the
// store registered for the repository, with an error or without: that is
// another one when another process registered the repository first, under its
// id or its address, which is looked for before check runs, as that store has
// the same name.
func (s *Stores) addHosted(ctx context.Context, st Store, check func(registry) error) (Store, error) {
	reg, err := s.updateRegistry(ctx, func(reg registry) (registry, error) {
		if _, ok := reg.byRepo(st.Repo); ok {
			return registry{}, errKeepRegistry
		}
		if err := check(reg); err != nil {
			return registry{}, err
		}
		return reg.with(st), nil
	})
	held, _ := reg.byRepo(st.Repo)
	return held, err
}

// adoptRepo records repo, the repository that the host has at a hosted store's
// address or followed it from there, in the entry of the store's repository, and
// so for every store in it: an id where it has none, and the address the host has
// it under now. The caller holds no lock and has asked the host, so repo has an
// id. It returns the store as it is left. Another process may have recorded the
// same meanwhile; an id that now differs is CodeRepoReplaced.
func (s *Stores) adoptRepo(ctx context.Context, st Store, repo Repo) (Store, error) {
	reg, err := s.updateRegistry(ctx, func(reg registry) (registry, error) {
		peers := reg.inRepo(st.repoKey)
		if len(peers) == 0 {
			return registry{}, errForgotten(st.Key)
		}
		// st itself can be forgotten while another store keeps the repository.
		cur := peers[0]
		if reg.has(st.Key) {
			cur = reg.byKey(st.Key)
		}
		switch {
		case cur.Repo.ID != "" && cur.Repo.ID != repo.ID:
			return registry{}, s.errReplaced(cur, repo.ID)
		case cur.Repo == repo:
			return registry{}, errKeepRegistry
		}
		if other, ok := reg.otherOf(st.repoKey, repo); ok {
			return registry{}, s.errSameRepo(cur, other, repo)
		}
		return reg.relocated(st.repoKey, repo), nil
	})
	if err != nil {
		return Store{}, err
	}
	if reg.has(st.Key) {
		return reg.byKey(st.Key), nil
	}
	st.Repo = repo
	return st, nil
}

// errSameRepo is the error of two entries that would name one repository, which
// a registry never holds.
func (s *Stores) errSameRepo(st, other Store, repo Repo) error {
	v := s.settings.Vocabulary
	return fault.CodeConflict.New(
		fmt.Sprintf("stores %s and %s are both %s, the repository of id %s", st.AddressName, other.AddressName, repo, repo.ID),
		"ask the user which of stores "+st.AddressName+" and "+other.AddressName+" to keep, then "+
			command(v.StoreForget, "forget the other store on this machine", choice("<the other store>")))
}

// NewHostedStore is a store to create in a hosted repository.
type NewHostedStore struct {
	// Repo is the repository, as host/owner/repo or an HTTPS URL. It must exist,
	// and may be empty.
	Repo string
	// Name is the store's canonical name, which never changes.
	Name string
	// Alias is required when a registered store already has the name.
	Alias string
	// Schema is the row schema its config.cue starts with. It may be empty.
	Schema docformat.Schema
}

// InitHosted creates a store in an existing hosted repository, with one commit
// on its default branch, and registers it. Every other file there stays. All
// that can be refused on this machine is refused before the push, which cannot
// be taken back: a repository that a registered store has, at its address or,
// as the host's id of it shows, at another, is CONFLICT.
//
// A failure leaves neither entry nor clone, unless it came after the store was
// registered, which leaves both and carries the CreatedStore with
// fault.WithResult. The end of ctx after the push does not stop the rest, which
// has its own short limit. A failure after the push says that the store exists in the
// repository, and its fix is to register it. A repository that another process
// registered in between is a success with that process's store.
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
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return CreatedStore{}, err
	}
	if held, ok := reg.byRepo(repo); ok {
		return CreatedStore{}, errRegisteredRepo(repo, held)
	}
	v := s.settings.Vocabulary
	aliasFix := v.aliasNewFix(v.StoreInitHosted, arg(n.Name), arg(repo.String()))
	if err := s.checkNew(reg, n.Name, n.Alias, aliasFix); err != nil {
		return CreatedStore{}, err
	}
	st, author, err := s.prepareNew(ctx, reg, Store{Name: n.Name, Alias: n.Alias, Backend: BackendGitHub, Repo: repo})
	if err != nil {
		return CreatedStore{}, err
	}
	repo, info, host, err := s.identify(ctx, repo)
	if err != nil {
		return CreatedStore{}, err
	}
	if held, ok := reg.byRepo(repo); ok {
		return CreatedStore{}, errRegisteredRepo(repo, held)
	}
	st.Repo = repo

	if st, err = s.makeRepoDir(reg, st); err != nil {
		return CreatedStore{}, err
	}
	var held Store
	defer func() {
		if held.Key != st.Key {
			err = join(err, s.discardClone(st))
		}
	}()
	out := CreatedStore{Kind: s.kind.StoreKind, Visibility: info.Visibility}
	started := s.now()
	first := &firstCommit{
		branchWriter: &branchWriter{stores: s, st: st, host: host, author: author, cost: &out.Cost},
		repo:         s.cloneAt(repo, s.layout.repoDir(st.repoKey)), config: config,
	}
	if out.Commit, err = first.push(ctx); err != nil {
		return CreatedStore{}, err
	}

	// The push cannot be taken back, so an interrupt does not stop what is left,
	// which is all on this machine.
	ctx, cancel := detached(ctx)
	defer cancel()
	var clashFix string
	if err = first.record(ctx, out.Commit); err == nil {
		held, err = s.addHosted(ctx, st, func(reg registry) error {
			err := s.checkNew(reg, n.Name, n.Alias, "")
			if err != nil {
				clashFix = v.clashAfterPushFix(reg, st)
			}
			return err
		})
	}
	if held == (Store{}) {
		return CreatedStore{}, s.errPushed(repo, clashFix, err)
	}
	out.Store, out.Path = held, s.layout.repoDir(held.repoKey)
	if held.Key != st.Key {
		out.Kind, _ = s.kindNow(ctx, held)
	}
	if err == nil && held.Key == st.Key {
		err = s.recordClone(ctx, st, started)
	}
	return out, err
}

// errRegisteredRepo is the error of an init in the repository of a registered
// store.
func errRegisteredRepo(repo Repo, held Store) error {
	return fault.CodeConflict.New(
		fmt.Sprintf("%s is already registered on this machine as store %s", repo, held.AddressName),
		"use store "+held.AddressName+"; to start a new store in the repository, ask the user whether to forget that one first")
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

// firstCommit writes the commit that creates a store in a hosted repository.
type firstCommit struct {
	*branchWriter
	repo   repo
	config []byte
	// head is where the next attempt builds, once an attempt has read it.
	head githost.RefValue
	// sent is the commits pushed so far.
	sent []string
	// commit is the one that landed.
	commit string
}

// push clones the repository and pushes the commit, and returns its id. An
// error means that nothing landed, but for an UPSTREAM_ERROR that says it may
// have.
func (f *firstCommit) push(ctx context.Context) (string, error) {
	// The clone is gone once the init fails, so the fix names where it was.
	if err := f.host.Clone(ctx, f.repo.dir); err != nil {
		return "", cloneError(f.st.Repo, f.stores.layout.reposDir(), err)
	}
	var err error
	if f.branch, f.head, err = f.repo.branch(ctx); err != nil {
		return "", fmt.Errorf("find the head of %s: %w", f.st.Repo, err)
	}
	err = f.loop(ctx, "run the command again", f.attempt)
	return f.commit, err
}

// attempt builds the commit on the head and pushes it with a lease there. It
// reports false when another writer moved the branch first.
func (f *firstCommit) attempt(ctx context.Context) (bool, error) {
	s, hosted := f.stores, f.st.Repo
	v := s.settings.Vocabulary
	if !f.head.Known() {
		if err := f.fetchHead(ctx); err != nil {
			return false, repoError(hosted, err)
		}
		if err := f.findLanded(ctx); err != nil || f.commit != "" {
			return f.commit != "", err
		}
	}
	blob, err := f.repo.configBlob(ctx, hosted, f.head)
	if err != nil {
		return false, err
	}
	if blob != "" {
		return false, fault.CodeConflict.New(fmt.Sprintf("%s already holds a document store", hosted), v.registerFix(hosted))
	}
	commit, err := s.commit(ctx, f.st, f.head.ID(),
		[]change{{path: docformat.ConfigFile, mode: fileMode, data: f.config}},
		s.settings.CommitPrefix+"store init "+f.st.Name, f.author)
	if err != nil {
		return false, err
	}
	f.cost.BranchAttempts++
	f.sent = append(f.sent, commit)
	res, err := f.host.PushFirstContent(ctx, githost.FirstPush{
		From: f.repo.dir, Ref: f.branch, Commit: commit, Expected: f.head,
	})
	f.cost.Add(res.Cost)
	if err != nil {
		return false, repoError(hosted, err)
	}
	switch res.Outcome {
	case githost.Applied:
		f.commit = commit
		return true, nil
	case githost.Lost:
		f.head = githost.RefValue{}
		return false, nil
	case githost.Unresolved:
	}
	return false, errUnresolved("the commit that creates the store in "+hosted.String(),
		v.registerFix(hosted)+", or if that finds no store, "+
			command(v.StoreInitHosted, "initialise the store", arg(f.st.Name), arg(hosted.String()))+" again",
		causeOf(res.Cause))
}

// fetchHead reads the host's branch and fetches its commit into the clone.
func (f *firstCommit) fetchHead(ctx context.Context) error {
	refs, err := f.host.ReadRefs(ctx, f.branch)
	if err != nil {
		return err
	}
	head := refs[f.branch]
	if !head.IsAbsent() {
		if err := f.host.FetchCommits(ctx, f.repo.dir, []string{head.ID()}); err != nil {
			return cloneError(f.st.Repo, f.stores.layout.reposDir(), err)
		}
	}
	f.head = head
	return nil
}

// findLanded looks for a commit of this init in the history of the head. The
// host reads as lost a push whose reply went missing and which another writer
// then built on.
func (f *firstCommit) findLanded(ctx context.Context) error {
	if f.head.IsAbsent() {
		return nil
	}
	for _, commit := range f.sent {
		_, err := f.repo.run(ctx, nil, "merge-base", "--is-ancestor", commit, f.head.ID())
		if err == nil {
			f.commit = commit
			return nil
		}
		// Exit status 1 is a commit that is not an ancestor.
		if exit, ok := errors.AsType[*gitcli.ExitError](err); !ok || exit.ExitCode != 1 {
			return fmt.Errorf("look for the first commit of store %s: %w", f.st.Name, err)
		}
	}
	return nil
}

// record moves the clone's branch to the commit that landed. The host's may be
// past it, but the clone holds the config.cue of this one.
func (f *firstCommit) record(ctx context.Context, commit string) error {
	if _, err := f.repo.run(ctx, nil, "update-ref", f.branch, commit); err != nil {
		return fmt.Errorf("record the first commit of store %s: %w", f.st.Name, err)
	}
	return nil
}
