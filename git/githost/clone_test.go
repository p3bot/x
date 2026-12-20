package githost_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// remote is a host with a git repository: dir is that repository.
type remote struct {
	host  *githost.Host
	dir   string
	trace *events
}

// eachRemote runs test on the local driver and on the GitHub driver over the
// fake. files nil is an empty repository.
func eachRemote(t *testing.T, files map[string]string, test func(t *testing.T, r remote)) {
	t.Run("local", func(t *testing.T) {
		gittest.Hermetic(t)
		dir := gittest.EmptyBare(t)
		if files != nil {
			dir, _ = gittest.BareWithTree(t, files)
		}
		rec := &events{}
		test(t, remote{githost.New(newLocal(t, dir, githost.LocalOptions{Trace: rec.trace})), dir, rec})
	})
	t.Run("github", func(t *testing.T) {
		fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: files})
		rec := &events{}
		test(t, remote{githost.New(fake.Driver(rec.trace)), fake.Dir(), rec})
	})
}

func mustClone(t *testing.T, h *githost.Host) string {
	t.Helper()
	dir := t.TempDir()
	if err := h.Clone(t.Context(), dir); err != nil {
		t.Fatalf("clone: %v", err)
	}
	return dir
}

// objects lists the ids in the repository of each kind.
func objects(t *testing.T, dir string) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	for line := range strings.Lines(gittest.Run(t, dir, "cat-file", "--batch-all-objects", "--batch-check=%(objecttype) %(objectname)")) {
		kind, id, _ := strings.Cut(strings.TrimSpace(line), " ")
		got[kind] = append(got[kind], id)
	}
	return got
}

// extend commits files on parent in the repository dir, on the branch, and
// returns the commit.
func extend(t *testing.T, dir, parent, branch, path, content string) string {
	t.Helper()
	gittest.RunInput(t, dir, fmt.Sprintf("commit refs/heads/%s\ncommitter a <a@example.com> 1700000100 +0000\ndata 5\nnext\nfrom %s\n%s",
		branch, parent, inline(path, content)), "fast-import", "--quiet")
	return gittest.Run(t, dir, "rev-parse", "refs/heads/"+branch)
}

func TestCloneIsBloblessWithOneBranch(t *testing.T) {
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		first := gittest.Run(t, r.dir, "rev-parse", "main")
		head := extend(t, r.dir, first, "main", "docs/new.md", "new\n")
		hosted := objects(t, r.dir)
		extend(t, r.dir, first, "other", "other.md", "other\n")
		gittest.Run(t, r.dir, "tag", "v1", first)

		dir := mustClone(t, r.host)
		got := objects(t, dir)
		for _, kind := range []string{"commit", "tree"} {
			if !slices.Equal(got[kind], hosted[kind]) {
				t.Errorf("%ss %v, want every one of the default branch %v", kind, got[kind], hosted[kind])
			}
		}
		if len(got["blob"]) != 0 {
			t.Errorf("the clone holds blobs %v", got["blob"])
		}
		if refs := gittest.Run(t, dir, "for-each-ref", "--format=%(refname) %(objectname)"); refs != "refs/heads/main "+head {
			t.Errorf("refs %q, want main alone", refs)
		}
		if at := gittest.Run(t, dir, "symbolic-ref", "HEAD"); at != "refs/heads/main" {
			t.Errorf("HEAD names %s", at)
		}
		if bare := gittest.Run(t, dir, "config", "core.bare"); bare != "true" {
			t.Errorf("core.bare = %s", bare)
		}
	})
}

func TestCloneOfAnEmptyRepository(t *testing.T) {
	eachRemote(t, nil, func(t *testing.T, r remote) {
		gittest.Run(t, r.dir, "symbolic-ref", "HEAD", "refs/heads/trunk")
		dir := mustClone(t, r.host)
		if at := gittest.Run(t, dir, "symbolic-ref", "HEAD"); at != "refs/heads/trunk" {
			t.Errorf("HEAD names %s, want the host's default branch", at)
		}
	})
}

func TestCloneNeedsAnEmptyDirectory(t *testing.T) {
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		dir := t.TempDir()
		kept := filepath.Join(dir, "kept")
		if err := os.WriteFile(kept, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := r.host.Clone(t.Context(), dir); err == nil {
			t.Error("cloned into a directory that holds a file")
		}
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("the file is gone: %v", err)
		}
	})
}

func TestCloneHoldsNoCredential(t *testing.T) {
	fake := gittest.SeededFakeGitHub(t)
	host := githost.New(fake.Driver(nil))
	dir := mustClone(t, host)
	if err := host.FetchObjects(t.Context(), dir, []string{gittest.Run(t, fake.Dir(), "rev-parse", "main:README.md")}); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Run(t, dir, "config", "remote.origin.url"); got != fake.GitURL()+fake.GitPath() {
		t.Errorf("remote URL = %s", got)
	}
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if bytes.Contains(data, []byte(fake.Token())) || bytes.Contains(bytes.ToLower(data), []byte("extraheader")) {
			t.Errorf("%s holds the credential", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func count(names []string, name string) int {
	n := 0
	for _, got := range names {
		if got == name {
			n++
		}
	}
	return n
}

// A host with bitmaps, as GitHub has, sends nothing for a blob that a commit
// the fetch claims to hold reaches.
func TestFetchObjectsIsOneRunOnABitmappedHost(t *testing.T) {
	files := map[string]string{}
	for i := range 40 {
		files[fmt.Sprintf("docs/%d.md", i)] = fmt.Sprintf("document %d\n", i)
	}
	eachRemote(t, files, func(t *testing.T, r remote) {
		gittest.Run(t, r.dir, "repack", "-adbq")
		dir := mustClone(t, r.host)
		blobs := objects(t, r.dir)["blob"]
		if len(blobs) != 40 {
			t.Fatalf("the host holds %d blobs, want 40", len(blobs))
		}
		if err := r.host.FetchObjects(t.Context(), dir, blobs); err != nil {
			t.Fatal(err)
		}
		if n := count(r.trace.names(), "git fetch"); n != 1 {
			t.Errorf("%d fetches, want 1", n)
		}
		for _, id := range blobs {
			if _, err := gittest.RunErr(t, dir, "cat-file", "blob", id); err != nil {
				t.Errorf("blob %s: %v", id, err)
			}
		}
	})
}

// git sends a request of over a megabyte in chunks, which takes some 20,000 ids.
func TestFetchOfVeryManyObjects(t *testing.T) {
	files := map[string]string{}
	for i := range 22000 {
		files[fmt.Sprintf("docs/%d/%d.md", i%100, i)] = fmt.Sprintf("document %d\n", i)
	}
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: files})
	host := githost.New(fake.Driver(nil))
	dir := mustClone(t, host)
	if err := host.FetchObjects(t.Context(), dir, objects(t, fake.Dir())["blob"]); err != nil {
		t.Fatal(err)
	}
	if n := len(objects(t, dir)["blob"]); n != len(files) {
		t.Errorf("the clone holds %d blobs, want %d", n, len(files))
	}
}

func TestFetchCommitsMovesNoRef(t *testing.T) {
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		dir := mustClone(t, r.host)
		head := gittest.Run(t, r.dir, "rev-parse", "main")
		before := gittest.Run(t, dir, "for-each-ref")
		next := extend(t, r.dir, head, "main", "docs/new.md", "new\n")
		lock := gittest.RunInput(t, r.dir, "lock", "commit-tree", gittest.RunInput(t, r.dir, "", "mktree"))
		gittest.Run(t, r.dir, "update-ref", "refs/locks/x", lock)

		if err := r.host.FetchCommits(t.Context(), dir, []string{next, lock}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{next, next + ":docs", lock} {
			if _, err := gittest.RunErr(t, dir, "cat-file", "-e", id); err != nil {
				t.Errorf("after the fetch: %v", err)
			}
		}
		if blobs := objects(t, dir)["blob"]; len(blobs) != 0 {
			t.Errorf("the fetch brought blobs %v", blobs)
		}
		if after := gittest.Run(t, dir, "for-each-ref"); after != before {
			t.Errorf("refs went from %q to %q", before, after)
		}
		if _, err := os.Stat(filepath.Join(dir, "FETCH_HEAD")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("FETCH_HEAD: %v, want none", err)
		}
	})
}

func TestFetchOfNothingRunsNoGit(t *testing.T) {
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		if err := r.host.FetchCommits(t.Context(), t.TempDir(), nil); err != nil {
			t.Error(err)
		}
		if err := r.host.FetchObjects(t.Context(), t.TempDir(), nil); err != nil {
			t.Error(err)
		}
		if names := r.trace.names(); len(names) != 0 {
			t.Errorf("git ran: %v", names)
		}
	})
}

func TestFetchOfAnIDTheHostLacksNamesIt(t *testing.T) {
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		dir := mustClone(t, r.host)
		held := gittest.Run(t, r.dir, "rev-parse", "main:README.md")
		for _, missing := range []string{strings.Repeat("1", 40), strings.Repeat("2", 64)} {
			for name, fetch := range map[string]func(context.Context, string, []string) error{
				"commits": r.host.FetchCommits, "objects": r.host.FetchObjects,
			} {
				err := fetch(t.Context(), dir, []string{held, missing})
				wantCode(t, err, "NOT_FOUND")
				if p := fault.Payload(err); !strings.Contains(p.Message, missing) {
					t.Errorf("%s: message %q does not name %s", name, p.Message, missing)
				}
				if lacks, ok := errors.AsType[*githost.MissingObjectError](err); !ok || lacks.ID != missing {
					t.Errorf("%s: %v does not match a MissingObjectError for %s", name, err, missing)
				}
			}
		}
	})
}

func TestLocalCloneOfAMissingRepository(t *testing.T) {
	gittest.Hermetic(t)
	h := githost.New(newLocal(t, filepath.Join(t.TempDir(), "none.git"), githost.LocalOptions{}))
	wantCode(t, h.Clone(t.Context(), t.TempDir()), "NOT_FOUND")
}

func TestFailureToWriteTheCloneIsCloneUnwritable(t *testing.T) {
	classifiers := map[string]func(error) error{"github": githost.ClassifyFetch, "local": githost.ClassifyLocal}
	exit := func(stderr string) *gitcli.ExitError {
		return &gitcli.ExitError{Args: []string{"fetch"}, ExitCode: 128, Stderr: stderr}
	}
	// Each stderr, and the line of it the message keeps.
	for stderr, line := range map[string]string{
		"fatal: Unable to create temporary file '/c/objects/pack/tmp_pack_XXXXXX': Permission denied\nfatal: index-pack failed": "fatal: Unable to create temporary file '/c/objects/pack/tmp_pack_XXXXXX': Permission denied",
		"error: insufficient permission for adding an object to repository database ./objects":                                  "error: insufficient permission for adding an object to repository database ./objects",
		"fatal: cannot copy '/usr/share/git-core/templates/description' to '/c/description': Permission denied":                 "fatal: cannot copy '/usr/share/git-core/templates/description' to '/c/description': Permission denied",
		"fatal: write error: No space left on device":                                                                           "fatal: write error: No space left on device",
		"error: unable to write file: Read-only file system":                                                                    "error: unable to write file: Read-only file system",
		"fatal: sha1 file '/c/objects/pack/tmp_idx' write error: Disk quota exceeded":                                           "fatal: sha1 file '/c/objects/pack/tmp_idx' write error: Disk quota exceeded",
		"remote: Enumerating objects: 3, done.\n  fatal: Unable to create temporary file '/c/x': Permission denied":             "fatal: Unable to create temporary file '/c/x': Permission denied",
	} {
		for name, classify := range classifiers {
			want := exit(stderr)
			err := classify(want)
			wantCode(t, err, "CLONE_UNWRITABLE")
			if got, ok := errors.AsType[*gitcli.ExitError](err); !ok || got != want {
				t.Errorf("%s: %v does not wrap git's exit", name, err)
			}
			p := fault.Payload(err)
			if !strings.HasSuffix(p.Message, ": "+line) || p.RetryAfter != "" || !strings.Contains(p.Fix, "writable") {
				t.Errorf("%s: payload = %+v, want git's %q and no retry", name, p, line)
			}
			if code := fault.ExitCode(err); code != fault.ExitConfig {
				t.Errorf("%s: exit code = %d, want %d", name, code, fault.ExitConfig)
			}
		}
	}
	// The host's own failure to write, and failures that are not one to write.
	for _, stderr := range []string{
		"remote: fatal: Unable to create temporary file '/srv/r.git/objects/x': No space left on device\nfatal: the remote end hung up unexpectedly",
		"fatal: remote error: upload-pack: write error: No space left on device",
		"remote: error: insufficient permission for adding an object to repository database ./objects",
		"fatal: the remote end hung up unexpectedly",
		"fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com",
	} {
		for name, classify := range classifiers {
			if err := classify(exit(stderr)); codeOf(err) == "CLONE_UNWRITABLE" {
				t.Errorf("%s: %q = %v", name, stderr, err)
			}
		}
	}
	// A push writes nothing in the repository it pushes from.
	push := &gitcli.ExitError{Args: []string{"push"}, ExitCode: 1, Stderr: "fatal: write error: No space left on device"}
	if err := githost.ClassifyPush(push); codeOf(err) == "CLONE_UNWRITABLE" {
		t.Errorf("push = %v", err)
	}
}

// A clone that git cannot write fails a retry too, so its own line wins over a
// rate limit or a refusal in the same stderr.
func TestCloneUnwritableComesBeforeTheHostsFailures(t *testing.T) {
	for _, host := range []string{
		"fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 429",
		"fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403",
	} {
		stderr := "fatal: write error: No space left on device\n" + host
		err := githost.ClassifyFetch(&gitcli.ExitError{Args: []string{"fetch"}, ExitCode: 128, Stderr: stderr})
		wantCode(t, err, "CLONE_UNWRITABLE")
	}
	missing := strings.Repeat("1", 40)
	err := githost.ClassifyFetch(&gitcli.ExitError{Args: []string{"fetch"}, ExitCode: 128,
		Stderr: "fatal: remote error: upload-pack: not our ref " + missing + "\nfatal: write error: No space left on device"})
	if _, ok := errors.AsType[*githost.MissingObjectError](err); !ok {
		t.Errorf("%v does not name the missing id, which comes first", err)
	}
}

func TestGitHubCloneAndFetchFailures(t *testing.T) {
	// A wait of a minute is past this deadline, so a rate limit returns at once.
	const deadline = 30 * time.Second
	driverWith := func(t *testing.T, fake *gittest.FakeGitHub, token string) *githost.GitHub {
		t.Helper()
		env := gittest.FakeGitHubEnv(token)
		// A user's locale does not change how a failure is read.
		env.Environ = append(env.Environ, "LANG=en_US.UTF-8", "LANGUAGE=de")
		drv, err := githost.NewGitHub(t.Context(), fake.Owner(), fake.Repo(), githost.GitHubOptions{
			Env: env, APIURL: fake.APIURL(), GitURL: fake.GitURL(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return drv
	}
	for name, tc := range map[string]struct {
		// fail breaks the host and returns the driver to use.
		fail func(t *testing.T, fake *gittest.FakeGitHub) *githost.GitHub
		code string
	}{
		"bad token": {func(t *testing.T, fake *gittest.FakeGitHub) *githost.GitHub {
			return driverWith(t, fake, "ghp_wrong")
		}, "AUTH_EXPIRED"},
		"forbidden": {func(t *testing.T, fake *gittest.FakeGitHub) *githost.GitHub {
			fake.ReplyNext("GET "+fake.GitPath(), gittest.Reply{Status: 403, Body: "denied"})
			return driverWith(t, fake, fake.Token())
		}, "PERMISSION_DENIED"},
		"hidden": {func(t *testing.T, fake *gittest.FakeGitHub) *githost.GitHub {
			fake.Hide()
			return driverWith(t, fake, fake.Token())
		}, "NOT_FOUND"},
		"rate limit": {func(t *testing.T, fake *gittest.FakeGitHub) *githost.GitHub {
			fake.ReplyNext("GET "+fake.GitPath(), gittest.Reply{Status: 429, Body: "slow down"})
			return driverWith(t, fake, fake.Token())
		}, "RATE_LIMITED"},
		"down": {func(t *testing.T, fake *gittest.FakeGitHub) *githost.GitHub {
			fake.Close()
			return driverWith(t, fake, fake.Token())
		}, "UPSTREAM_ERROR"},
	} {
		for _, op := range []string{"clone", "fetch"} {
			t.Run(name+" "+op, func(t *testing.T) {
				fake := gittest.SeededFakeGitHub(t)
				dir := t.TempDir()
				if op == "fetch" {
					dir = mustClone(t, githost.New(fake.Driver(nil)))
				}
				id := gittest.Run(t, fake.Dir(), "rev-parse", "main:README.md")
				host := githost.New(tc.fail(t, fake))
				ctx, cancel := context.WithTimeout(t.Context(), deadline)
				defer cancel()
				var err error
				if op == "clone" {
					err = host.Clone(ctx, dir)
				} else {
					err = host.FetchObjects(ctx, dir, []string{id})
				}
				wantCode(t, err, tc.code)
				if _, ok := errors.AsType[*githost.MissingObjectError](err); ok {
					t.Errorf("%v matches a MissingObjectError, but no object was missing", err)
				}
				p := fault.Payload(err)
				text := p.Message + "\n" + p.Fix
				if strings.Contains(text, "push") || strings.Contains(text, "write") || !strings.Contains(text, op) {
					t.Errorf("message and fix do not speak of a %s: %s", op, text)
				}
				if strings.Contains(err.Error(), "ghp_wrong") {
					t.Errorf("the error holds the token: %v", err)
				}
			})
		}
	}
}

// naming builds in the blobless clone at dir a commit on head whose tree is
// the named files, each a revision of a blob the clone lacks, and returns it.
func naming(t *testing.T, dir, head string, files map[string]string) string {
	t.Helper()
	var tree strings.Builder
	for name, rev := range files {
		blob := gittest.Run(t, dir, "rev-parse", rev)
		if _, err := gittest.RunErr(t, dir, "cat-file", "-e", blob); err == nil {
			t.Fatalf("the clone holds the blob %s", rev)
		}
		fmt.Fprintf(&tree, "100644 blob %s\t%s\n", blob, name)
	}
	return gittest.RunInput(t, dir, "move\n", "commit-tree", gittest.RunInput(t, dir, tree.String(), "mktree", "--missing"), "-p", head)
}

func TestSendFromABloblessCloneRestoresOldContent(t *testing.T) {
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		first := gittest.Run(t, r.dir, "rev-parse", "main")
		head := extend(t, r.dir, first, "main", "README.md", "rewritten\n")
		dir := mustClone(t, r.host)
		commit := naming(t, dir, head, map[string]string{"MOVED.md": head + ":docs/guide.md", "README.md": first + ":README.md"})
		mustApply(t, r.host, githost.Transaction{
			Send:    &githost.Send{From: dir, Commit: commit},
			Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(head), New: githost.At(commit)}},
		})
		if at := gittest.Run(t, r.dir, "rev-parse", "main"); at != commit {
			t.Errorf("main at %s, want %s", at, commit)
		}
		gittest.Run(t, r.dir, "fsck", "--connectivity-only")
		if blobs := objects(t, dir)["blob"]; len(blobs) != 0 {
			t.Errorf("the send brought blobs %v into the clone", blobs)
		}
	})
}

func TestSendOfABlobNeitherSideHoldsMovesNoRef(t *testing.T) {
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		head := gittest.Run(t, r.dir, "rev-parse", "main")
		dir := mustClone(t, r.host)
		tree := gittest.RunInput(t, dir, "100644 blob "+strings.Repeat("3", 40)+"\tlost.md\n", "mktree", "--missing")
		commit := gittest.RunInput(t, dir, "lost\n", "commit-tree", tree, "-p", head)
		if _, err := r.host.Transact(t.Context(), githost.Transaction{
			Send:    &githost.Send{From: dir, Commit: commit},
			Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(head), New: githost.At(commit)}},
		}); err == nil {
			t.Error("the host took a commit whose blob nobody holds")
		}
		if at := gittest.Run(t, r.dir, "rev-parse", "main"); at != head {
			t.Errorf("main moved to %s", at)
		}
	})
}

func TestGitHubSendFromABloblessCloneFetchesNothing(t *testing.T) {
	fake := gittest.SeededFakeGitHub(t)
	// The fake's driver inherits none of this, so its git may fetch lazily.
	if env := fake.Env().Environ; slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "GIT_") }) {
		t.Fatalf("the driver's environment %v holds a git variable", env)
	}
	host := githost.New(fake.Driver(nil))
	ctx := t.Context()
	first := gittest.Run(t, fake.Dir(), "rev-parse", "main")
	head := extend(t, fake.Dir(), first, "main", "README.md", "rewritten\n")
	dir := mustClone(t, host)
	lock := mustCommit(t, host, githost.CommitSpec{Message: "lock", Author: sig})
	mustApply(t, host, githost.Transaction{Updates: []githost.RefUpdate{create("refs/locks/x", lock)}})
	// One file moves, and one returns with content only the history names.
	commit := naming(t, dir, head, map[string]string{"MOVED.md": head + ":docs/guide.md", "README.md": first + ":README.md"})

	before := fake.Count("GET "+fake.GitPath()) + fake.Count("POST "+fake.GitPath())
	res := mustApply(t, host, githost.Transaction{
		Send: &githost.Send{From: dir, Commit: commit},
		Updates: []githost.RefUpdate{
			{Name: "refs/heads/main", Old: githost.At(head), New: githost.At(commit)},
			{Name: "refs/locks/x", Old: githost.At(lock), New: githost.Absent()},
		},
	})
	requests := func() int { return fake.Count("GET "+fake.GitPath()) + fake.Count("POST "+fake.GitPath()) }
	if n := requests() - before; n != 0 {
		t.Errorf("the transaction made %d git requests, want none", n)
	}
	if res.Written != commit || gittest.Run(t, fake.Dir(), "rev-parse", "main") != commit {
		t.Errorf("written %s, want main at %s", res.Written, commit)
	}
	if n := objectPosts(fake); n != 3 { // the lock commit, then the tree and the commit
		t.Errorf("%d objects uploaded, want 3", n)
	}
	gittest.Run(t, fake.Dir(), "fsck", "--connectivity-only")

	// The count above sees a lazy fetch when there is one.
	env := fake.Env()
	plain, err := gitcli.New(gitcli.Options{Env: env.GitEnv()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plain.Run(ctx, gitcli.Command{Dir: dir, Args: []string{"cat-file", "-e", lock}}); err == nil {
		t.Error("the clone holds the lock commit")
	}
	if requests() == before {
		t.Error("a lookup of an absent object made no git request, so this test proves nothing")
	}
}
