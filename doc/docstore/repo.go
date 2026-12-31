package docstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// repo is the bare repository on this machine that holds a store.
type repo struct {
	// store is its address name, for errors.
	store string
	dir   string
	git   *gitcli.Git
	// repair returns the fix of a repository that git cannot read.
	repair func() string
}

func (s *Stores) repo(st Store) repo {
	dir := s.layout.repoDir(st.repoKey)
	return repo{store: st.AddressName, dir: dir, git: s.git, repair: func() string {
		return s.settings.Vocabulary.repairFix(st, dir)
	}}
}

func (r repo) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	return r.git.Run(ctx, gitcli.Command{Dir: r.dir, Args: args, Stdin: stdin})
}

// read is run for a repository that is expected to be whole, so a failure of git
// is STORE_UNREADABLE.
func (r repo) read(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	out, err := r.run(ctx, stdin, args...)
	if err != nil {
		return nil, r.unreadable(err)
	}
	return out, nil
}

// unreadable is err as STORE_UNREADABLE, unless it has a code of its own or the
// context ended.
func (r repo) unreadable(err error) error {
	var coded fault.Coder
	if errors.As(err, &coded) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return CodeStoreUnreadable.New(
		fmt.Sprintf("the repository of store %s at %s cannot be read: %v", r.store, r.dir, err), r.repair()).WithCause(err)
}

// head returns the commit at the head of the content branch. Every other read
// starts from it, so it is also where a directory that is not a repository is
// caught: git would otherwise look for one in the directories above.
func (r repo) head(ctx context.Context) (string, error) {
	out, err := r.read(ctx, nil, "rev-parse", "--git-dir", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	gitDir, head, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if gitDir != "." {
		return "", r.unreadable(errors.New("it is not a bare repository"))
	}
	if err := githost.ValidateObjectID(head); err != nil {
		return "", r.unreadable(err)
	}
	return head, nil
}

// branch returns the content branch, which HEAD names, and where it is. Unlike
// head it accepts a repository with no commits, where the branch is absent.
func (r repo) branch(ctx context.Context) (string, githost.RefValue, error) {
	out, err := r.run(ctx, nil, "symbolic-ref", "HEAD")
	if err != nil {
		return "", githost.RefValue{}, err
	}
	ref := strings.TrimSpace(string(out))
	if out, err = r.run(ctx, nil, "for-each-ref", "--format=%(objectname)", ref); err != nil {
		return "", githost.RefValue{}, err
	}
	if id := strings.TrimSpace(string(out)); id != "" {
		return ref, githost.At(id), nil
	}
	return ref, githost.Absent(), nil
}

// entry returns the mode and the object id that commit holds at p, a path from
// the top of the repository, or "" for both when it holds nothing there. It
// reads trees alone, which a blobless clone has.
func (r repo) entry(ctx context.Context, commit, p string) (mode, id string, err error) {
	out, err := r.run(ctx, nil, "ls-tree", "--full-tree", commit, "--", pathspec(p))
	if err != nil || len(out) == 0 {
		return "", "", err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 3 {
		return "", "", fmt.Errorf("ls-tree printed %q", out)
	}
	return fields[0], fields[2], nil
}

// file returns the store's regular file p at a commit, or none.
func (r repo) file(ctx context.Context, at point, p string) ([]treeFile, error) {
	mode, id, err := r.entry(ctx, at.commit, at.path(p))
	if err != nil {
		return nil, r.unreadable(err)
	}
	if !isRegular(mode) {
		return nil, nil
	}
	return []treeFile{{dir: at.dir, path: p, mode: mode, blob: id}}, nil
}

// isRegular reports whether a tree entry's mode is a regular file's. As for a
// document, a symlink is not one.
func isRegular(mode string) bool { return strings.HasPrefix(mode, "100") }

// blob reads the store's file p at a commit.
func (r repo) blob(ctx context.Context, at point, p string) ([]byte, error) {
	return r.read(ctx, nil, "cat-file", "blob", at.commit+":"+at.path(p))
}

// blobSizes returns the byte size of each blob. A missing blob is an error.
func (r repo) blobSizes(ctx context.Context, ids []string) (map[string]int64, error) {
	if len(ids) == 0 {
		return map[string]int64{}, nil
	}
	out, err := r.read(ctx, strings.NewReader(strings.Join(ids, "\n")+"\n"), "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(ids) {
		return nil, r.unreadable(fmt.Errorf("cat-file returned %d sizes for %d blobs", len(lines), len(ids)))
	}
	sizes := make(map[string]int64, len(ids))
	for i, line := range lines {
		// <oid> SP <type> SP <size>, or "<oid> missing".
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, r.unreadable(fmt.Errorf("blob %s: %s", ids[i], line))
		}
		n, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return nil, r.unreadable(fmt.Errorf("blob %s: %s", ids[i], line))
		}
		sizes[ids[i]] = n
	}
	return sizes, nil
}

// objects reads the named objects in one batch. One git does not find is the
// zero Object.
func (r repo) objects(ctx context.Context, names []string) ([]gitcli.Object, error) {
	out, err := r.read(ctx, strings.NewReader(strings.Join(names, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	objects := make([]gitcli.Object, len(names))
	for i := range names {
		if objects[i], out, err = gitcli.NextObject(out); err != nil {
			return nil, r.unreadable(err)
		}
	}
	return objects, nil
}

// config returns the config.cue of st at a commit as committed. It is
// STORE_CONFIG_MISSING where the store's directory does not hold the store, so
// every operation on the content of a head reads it first.
func (s *Stores) config(ctx context.Context, st Store, at point) ([]byte, error) {
	r := s.repo(st)
	// The tree tells a config that is not committed from one whose content is
	// lost, which a read of the content alone does not.
	held, err := r.holdsConfig(ctx, at)
	if err != nil {
		return nil, fmt.Errorf("find config.cue of store %s: %w", st.AddressName, err)
	}
	if !held {
		return nil, s.errNotHeld(ctx, st, at, "")
	}
	src, err := r.blob(ctx, at, docformat.ConfigFile)
	if err != nil {
		return nil, fmt.Errorf("read config.cue of store %s: %w", st.AddressName, err)
	}
	if other := declaredOther(src, st.Name); other != "" {
		return nil, s.errNotHeld(ctx, st, at, other)
	}
	return src, nil
}

// holdsConfig reports whether the store's directory at a commit has a config.cue
// that is a regular file.
func (r repo) holdsConfig(ctx context.Context, at point) (bool, error) {
	mode, _, err := r.entry(ctx, at.commit, at.path(docformat.ConfigFile))
	if err != nil {
		return false, r.unreadable(err)
	}
	return isRegular(mode), nil
}

// lastConfigCommit returns the last commit before head that held config.cue in its
// directory, where head does not, or "" when none did.
func (r repo) lastConfigCommit(ctx context.Context, head point) (string, error) {
	out, err := r.read(ctx, nil, "rev-list", "--first-parent", head.commit, "--", pathspec(head.path(docformat.ConfigFile)))
	if err != nil {
		return "", err
	}
	// The path changes only at these commits, newest first, so what one of them
	// holds lasts until the parent of the one after it.
	next := ""
	for _, commit := range strings.Fields(string(out)) {
		held, err := r.holdsConfig(ctx, point{commit, head.dir})
		if err != nil {
			return "", err
		}
		if held {
			out, err := r.read(ctx, nil, "rev-parse", "--verify", next+"^")
			return strings.TrimSpace(string(out)), err
		}
		next = commit
	}
	return "", nil
}

// decodeConfig decodes config.cue of st, or returns STORE_CONFIG_INVALID.
func (s *Stores) decodeConfig(st Store, src []byte) (docformat.Config, error) {
	cfg, err := docformat.DecodeConfig(src)
	if err != nil {
		return docformat.Config{}, CodeStoreConfigInvalid.New(
			fmt.Sprintf("the config of store %s is not valid: %v", st.AddressName, err),
			s.settings.Vocabulary.configInvalidFix(st.AddressName)).WithCause(err)
	}
	return cfg, nil
}

// defaultBranch is the content branch of a store created here.
const defaultBranch = "main"

// create makes the bare repository r in its existing empty directory, with one
// commit that holds config as the config.cue in dir.
func (s *Stores) create(ctx context.Context, r repo, dir string, config []byte, author gitcli.Signature, message string) (string, githost.Cost, error) {
	// An empty template keeps the user's git installation out of the store.
	if _, err := r.run(ctx, nil, "init", "--quiet", "--bare", "--template=", "--initial-branch="+defaultBranch, "."); err != nil {
		return "", githost.Cost{}, err
	}
	write := func(stdin []byte, args ...string) (string, error) {
		out, err := r.run(ctx, bytes.NewReader(stdin), args...)
		return strings.TrimSpace(string(out)), err
	}
	blob, err := write(config, "hash-object", "-w", "--stdin")
	if err != nil {
		return "", githost.Cost{}, err
	}
	tree, err := write(fmt.Appendf(nil, "100644 blob %s\t%s\n", blob, docformat.ConfigFile), "mktree")
	if err != nil {
		return "", githost.Cost{}, err
	}
	if tree, err = write(fmt.Appendf(nil, "%s tree %s\t%s\x00", treeMode, tree, dir), "mktree", "-z"); err != nil {
		return "", githost.Cost{}, err
	}

	driver, err := githost.NewLocal(r.dir, githost.LocalOptions{Env: s.env, Trace: s.trace, Now: s.now})
	if err != nil {
		return "", githost.Cost{}, err
	}
	host := githost.New(driver)
	commit, cost, err := host.CreateCommit(ctx, githost.CommitSpec{Tree: tree, Message: message, Author: author})
	if err != nil {
		return "", cost, err
	}
	result, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{
		{Name: "refs/heads/" + defaultBranch, Old: githost.Absent(), New: githost.At(commit)},
	}})
	cost.Add(result.Cost)
	cost.BranchAttempts++
	switch {
	case err != nil:
		return "", cost, err
	case result.Outcome != githost.Applied:
		// Nothing else knows this repository, so no writer can have raced it.
		return "", cost, fault.CodeUpstreamError.New(
			fmt.Sprintf("git did not confirm the first commit of the new store: %s", result.Outcome), "run the command again").
			WithCause(result.Cause)
	}
	return commit, cost, nil
}
