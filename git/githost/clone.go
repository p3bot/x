package githost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
)

// CodeCloneUnwritable is the error code of a clone or fetch that git could not
// write on this machine, such as into a directory this user cannot write or
// onto a full disk. The host is not at fault, and a retry cannot help.
var CodeCloneUnwritable = fault.MustDomain("CLONE_UNWRITABLE", fault.ExitConfig)

// Clone makes a blobless bare clone of the repository's default branch, with
// no tags, in the existing empty directory dir: every commit and tree of the
// branch, and no blob. HEAD names the default branch, in a repository with no
// commits too. The clone's config holds the plain remote URL and no
// credential.
//
// It is bounded by ctx alone, not by RequestTimeout. A clone that fails
// leaves dir empty.
func (h *Host) Clone(ctx context.Context, dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("githost: clone directory %q is not an absolute path", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("githost: clone directory: %w", err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("githost: clone directory %s is not empty", dir)
	}
	_, err = retryRead(ctx, h, "clone", func() (struct{}, Usage, error) {
		// What an attempt before this one left.
		if err := emptyDir(dir); err != nil {
			return struct{}{}, Usage{}, err
		}
		return struct{}{}, Usage{}, h.driver.Clone(ctx, dir)
	})
	if err == nil {
		return nil
	}
	if cleanErr := emptyDir(dir); cleanErr != nil {
		return errors.Join(err, cleanErr)
	}
	return err
}

// emptyDir removes everything in dir and keeps dir.
func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("githost: empty the clone directory: %w", err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return fmt.Errorf("githost: empty the clone directory: %w", err)
		}
	}
	return nil
}

// FetchCommits fetches commits by id into the clone at dir, which Clone made,
// each with the history and trees the clone lacks and no blob. It moves no
// ref. No ids is no request.
//
// The fetch is one git run, bounded by ctx alone, and takes every id or none:
// one the host does not hold is NOT_FOUND, matching a *MissingObjectError that
// names it. A repository that is not found is NOT_FOUND with no such match.
func (h *Host) FetchCommits(ctx context.Context, dir string, ids []string) error {
	return h.fetch(ctx, "fetch commits", dir, ids, h.driver.FetchCommits)
}

// FetchObjects fetches objects by id, such as the blobs a read needs, into
// the clone at dir, which Clone made. It is otherwise FetchCommits.
func (h *Host) FetchObjects(ctx context.Context, dir string, ids []string) error {
	return h.fetch(ctx, "fetch objects", dir, ids, h.driver.FetchObjects)
}

func (h *Host) fetch(ctx context.Context, op, dir string, ids []string, run func(context.Context, string, []string) error) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("githost: %s: repository %q is not an absolute path", op, dir)
	}
	for _, id := range ids {
		if err := validateID(id); err != nil {
			return fmt.Errorf("githost: %s: %w", op, err)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := retryRead(ctx, h, op, func() (struct{}, Usage, error) {
		return struct{}{}, Usage{}, run(ctx, dir, ids)
	})
	return err
}

// cloneBlobless clones url into the empty directory dir. extra are more clone
// options.
func cloneBlobless(ctx context.Context, g *gitcli.Git, dir, url string, extra ...string) error {
	args := append([]string{"clone", "--quiet", "--bare", "--filter=blob:none", "--single-branch", "--no-tags"}, extra...)
	_, err := g.Run(ctx, gitcli.Command{Dir: dir, Args: append(args, url, ".")})
	return err
}

// fetchCommits fetches commits into the clone at dir. extra are more fetch
// options.
func fetchCommits(ctx context.Context, g *gitcli.Git, dir string, ids []string, extra ...string) error {
	return fetchIDs(ctx, g, dir, ids, nil, extra)
}

// fetchObjects fetches any objects into the clone at dir. It tells the host
// nothing of what the clone holds: told of a commit, a host may leave out
// every object the commit reaches, the blobs the clone lacks among them.
func fetchObjects(ctx context.Context, g *gitcli.Git, dir string, ids []string, extra ...string) error {
	return fetchIDs(ctx, g, dir, ids, []gitcli.ConfigEntry{{Key: "fetch.negotiationAlgorithm", Value: "noop"}}, extra)
}

// fetchIDs runs one fetch of ids. Auto maintenance is off, as it detaches and
// would outlive the fetch.
func fetchIDs(ctx context.Context, g *gitcli.Git, dir string, ids []string, config []gitcli.ConfigEntry, extra []string) error {
	args := append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance"}, extra...)
	_, err := g.Run(ctx, gitcli.Command{
		Dir:    dir,
		Args:   append(args, "--stdin", "origin"),
		Stdin:  strings.NewReader(strings.Join(ids, "\n") + "\n"),
		Config: config,
	})
	return err
}

// missingObject matches what git says of an id the host does not hold. It
// reads an id of the other hash length as a ref name.
var missingObject = regexp.MustCompile(`(?:not our ref|couldn't find remote ref) ([0-9a-f]{40,64})\b`)

// missingObjectRefusal returns the refusal of a fetch of an id that the host
// does not hold, or nil when exit is another failure.
func missingObjectRefusal(exit *gitcli.ExitError) error {
	m := missingObject.FindStringSubmatch(exit.Stderr)
	if m == nil {
		return nil
	}
	missing := &MissingObjectError{ID: m[1], Err: exit}
	return &RefusedError{Err: fault.CodeNotFound.New(missing.Error(), "").WithCause(missing)}
}

// localWriteFailures are what git's own lines say, lower-cased, when it cannot
// write the repository on this machine.
var localWriteFailures = []string{
	"unable to create temporary file",
	"insufficient permission for adding an object to repository database",
	"cannot copy",
	"no space left on device",
	"read-only file system",
	"disk quota exceeded",
}

// unwritableRefusal returns CLONE_UNWRITABLE for a clone or fetch that git
// could not write on this machine, or nil when exit is another failure. Lines
// that relay the host's words are skipped, so its own write failure is not taken
// for one here: its stderr, and an error its upload-pack sent.
func unwritableRefusal(exit *gitcli.ExitError) error {
	for line := range strings.Lines(exit.Stderr) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "remote:") || strings.Contains(line, "remote error:") {
			continue
		}
		lower := strings.ToLower(line)
		for _, failure := range localWriteFailures {
			if strings.Contains(lower, failure) {
				return &RefusedError{Err: CodeCloneUnwritable.New(
					"git could not write the repository on this machine: "+line,
					"Make the repository directory writable by this user, or free space on its disk; a retry cannot help",
				).WithCause(exit)}
			}
		}
	}
	return nil
}
