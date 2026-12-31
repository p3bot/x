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

	"github.com/p3bot/x/clikit/fault"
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

// renameNew renames the directory from to a path where there is nothing. A
// rename alone replaces an empty directory on some systems.
func renameNew(from, to string) error {
	if _, err := os.Lstat(to); !errors.Is(err, fs.ErrNotExist) {
		return cmp.Or(err, fs.ErrExist)
	}
	return os.Rename(from, to)
}

// cloneAt is a clone that no registered store has yet.
func (s *Stores) cloneAt(hosted Repo, dir string) repo {
	return repo{store: hosted.String(), dir: dir, git: s.git, repair: func() string { return "run the command again" }}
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
