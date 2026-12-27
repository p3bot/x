package githost_test

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// liveEnv names the repository, as owner/repo, that the live runs write to.
// Without it they are skipped, so go test ./... never reaches GitHub.
//
// A live run needs a token that can write the repository, from GITHUB_TOKEN
// or gh, except TestGitHubLiveCloneAndFetch and TestGitHubLiveBranchRule, which
// only read. It writes only refs named for the run, under refs/heads/ and
// refs/locks/, and removes them at the end; the default branch is read, never
// moved.
const liveEnv = "GITHOST_LIVE_REPO"

func liveRepo(t *testing.T) (owner, repo string) {
	t.Helper()
	spec := os.Getenv(liveEnv)
	if spec == "" {
		t.Skipf("set %s=owner/repo to run against GitHub", liveEnv)
	}
	owner, repo, ok := strings.Cut(spec, "/")
	if !ok {
		t.Fatalf("%s=%q is not owner/repo", liveEnv, spec)
	}
	return owner, repo
}

func liveDriver(t *testing.T, owner, repo string) *githost.GitHub {
	t.Helper()
	drv, err := githost.NewGitHub(t.Context(), owner, repo, githost.GitHubOptions{Env: githost.ProcessEnv()})
	if err != nil {
		t.Fatalf("driver for %s/%s: %v", owner, repo, err)
	}
	return drv
}

// The driver contract suite on the live repository, whose default branch
// must hold a commit with a non-empty tree and none of the paths the suite
// reads as missing, such as absent.md and docs/absent.md.
func TestGitHubLiveContract(t *testing.T) {
	owner, repo := liveRepo(t)
	gittest.DriverContract(t, func(t *testing.T) gittest.ContractDriver {
		return gittest.ContractDriver{Driver: liveDriver(t, owner, repo), AbsentBranchPush: githost.VerdictUnknown}
	})
}

// A ref that is absent reads as absent, and a repository the token cannot
// see is NOT_FOUND: matching-refs answers 404 for it.
func TestGitHubLiveRefReads(t *testing.T) {
	owner, repo := liveRepo(t)
	host := githost.New(liveDriver(t, owner, repo))
	name := "refs/locks/live-" + strings.ToLower(rand.Text()[:8])
	got, err := host.ReadRefs(t.Context(), name)
	if err != nil || !got[name].IsAbsent() {
		t.Errorf("read of an absent ref = %v, %v; want absent", got, err)
	}
	if _, ok, err := host.ReadRefCommit(t.Context(), name); err != nil || ok {
		t.Errorf("read ref commit of an absent ref = %t, %v; want absent", ok, err)
	}
	unseen := githost.New(liveDriver(t, owner, "no-such-repo-"+strings.ToLower(rand.Text()[:8])))
	if _, err := unseen.ReadRefs(t.Context(), name); codeOf(err) != "NOT_FOUND" {
		t.Errorf("read in a repository that does not exist = %v; want NOT_FOUND", err)
	}
	if _, err := unseen.Transact(t.Context(), githost.Transaction{Updates: []githost.RefUpdate{
		{Name: name, Old: githost.At("1111111111111111111111111111111111111111"), New: githost.Absent()},
	}}); codeOf(err) != "NOT_FOUND" {
		t.Errorf("release in a repository that does not exist = %v; want NOT_FOUND", err)
	}
}

// A blobless clone of the live repository, whose default branch must hold a
// file, then a fetch of one of its blobs by id. It writes nothing to GitHub.
func TestGitHubLiveCloneAndFetch(t *testing.T) {
	owner, repo := liveRepo(t)
	drv := liveDriver(t, owner, repo)
	gittest.Hermetic(t)
	host := githost.New(drv)
	info, err := host.RepoInfo(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dir := mustClone(t, host)
	if at := gittest.Run(t, dir, "symbolic-ref", "HEAD"); at != "refs/heads/"+info.DefaultBranch {
		t.Errorf("HEAD names %s, want the default branch %s", at, info.DefaultBranch)
	}
	held := objects(t, dir)
	if len(held["commit"]) == 0 || len(held["tree"]) == 0 || len(held["blob"]) != 0 {
		t.Errorf("the clone holds %d commits, %d trees, and %d blobs; want no blob", len(held["commit"]), len(held["tree"]), len(held["blob"]))
	}
	var blob string
	for line := range strings.Lines(gittest.Run(t, dir, "ls-tree", "-r", "HEAD")) {
		if fields := strings.Fields(line); fields[1] == "blob" {
			blob = fields[2]
			break
		}
	}
	if blob == "" {
		t.Fatal("the default branch holds no file")
	}
	if err := host.FetchObjects(t.Context(), dir, []string{blob}); err != nil {
		t.Fatal(err)
	}
	if _, err := gittest.RunErr(t, dir, "cat-file", "blob", blob); err != nil {
		t.Errorf("after the fetch: %v", err)
	}
	missing := strings.Repeat("1", 40)
	if err := host.FetchObjects(t.Context(), dir, []string{missing}); codeOf(err) != "NOT_FOUND" || !strings.Contains(err.Error(), missing) {
		t.Errorf("fetch of an id GitHub does not hold = %v, want NOT_FOUND naming it", err)
	}
	unseen := githost.New(liveDriver(t, owner, "no-such-repo-"+strings.ToLower(rand.Text()[:8])))
	if err := unseen.Clone(t.Context(), t.TempDir()); codeOf(err) != "NOT_FOUND" {
		t.Errorf("clone of a repository that does not exist = %v, want NOT_FOUND", err)
	}
}

// The push rule of the default branch is one of the three answers, whatever
// the rules are and however little the token may read. It writes nothing.
func TestGitHubLiveBranchRule(t *testing.T) {
	owner, repo := liveRepo(t)
	host := githost.New(liveDriver(t, owner, repo))
	info, err := host.RepoInfo(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Host fails an answer that is none of the three.
	rule, err := host.PushRule(t.Context(), "refs/heads/"+info.DefaultBranch)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("push rule of %s: %s", info.DefaultBranch, rule)
}

// liveBranch is a branch of this run, deleted when the test ends.
func liveBranch(t *testing.T, host *githost.Host, name string) string {
	t.Helper()
	ref := "refs/heads/live-" + name + "-" + strings.ToLower(rand.Text()[:8])
	t.Cleanup(func() {
		// The test's own context ends before its cleanups run.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		got, err := host.ReadRefs(ctx, ref)
		if err != nil {
			t.Errorf("clean up %s: %v", ref, err)
			return
		}
		if got[ref].IsAbsent() {
			return
		}
		if res, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: ref, Old: got[ref], New: githost.Absent()}}}); err != nil || res.Outcome != githost.Applied {
			t.Errorf("clean up %s: %+v %v", ref, res, err)
		}
	})
	return ref
}

// rootCommit builds a parentless commit of files in a new local repository
// and returns the repository and the commit.
func rootCommit(t *testing.T, files map[string][]byte, message string) (dir, commit string) {
	t.Helper()
	gittest.Hermetic(t)
	dir = t.TempDir()
	gittest.Run(t, dir, "init", "--quiet", "--initial-branch=main")
	for path, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, dir, "add", "--all")
	gittest.Run(t, dir, "commit", "--quiet", "--message", message)
	return dir, gittest.Run(t, dir, "rev-parse", "HEAD")
}

// A local commit sent to GitHub keeps its id: blobs, trees, and the commit
// (F15).
func TestGitHubLiveSendKeepsIDs(t *testing.T) {
	owner, repo := liveRepo(t)
	host := githost.New(liveDriver(t, owner, repo))
	dir, commit := rootCommit(t, map[string][]byte{
		"a/b/c.md": []byte("nested\n"),
		"top.md":   []byte("top\n"),
		"empty.md": nil,
	}, "live send\n\nbody\n")
	ref := liveBranch(t, host, "send")
	res, err := host.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: ref, Old: githost.Absent(), New: githost.At(commit)}},
	})
	if err != nil || res.Outcome != githost.Applied {
		t.Fatalf("transact = %+v, %v", res, err)
	}
	if res.Written != commit {
		t.Errorf("GitHub stored the commit as %s, not the local %s", res.Written, commit)
	}
}

// GitHub builds the tree git computed from the changes to its parent's tree,
// which the fake copies: a deep add, a change, a move, deletes that empty
// directories, and a file and a directory that take each other's place.
func TestGitHubLiveSendsTreeChanges(t *testing.T) {
	owner, repo := liveRepo(t)
	host := githost.New(liveDriver(t, owner, repo))
	dir, base := rootCommit(t, map[string][]byte{
		"keep.md": []byte("keep\n"), "change.md": []byte("old\n"), "move.md": []byte("move\n"),
		"gone/a/b/c.md": []byte("c\n"), "dir/x.md": []byte("x\n"), "file": []byte("file\n"),
	}, "live tree base\n")
	ref := liveBranch(t, host, "tree")
	send := func(old githost.RefValue, commit string) {
		t.Helper()
		res, err := host.Transact(t.Context(), githost.Transaction{
			Send:    &githost.Send{From: dir, Commit: commit},
			Updates: []githost.RefUpdate{{Name: ref, Old: old, New: githost.At(commit)}},
		})
		if err != nil || res.Outcome != githost.Applied || res.Written != commit {
			t.Fatalf("transact = %+v, %v; want applied, written %s", res, err, commit)
		}
	}
	send(githost.Absent(), base)

	entry := func(content string) string {
		return gittest.RunInput(t, dir, content, "hash-object", "-w", "--stdin")
	}
	remove := "0 " + strings.Repeat("0", 40) + "\t"
	gittest.Run(t, dir, "read-tree", base)
	gittest.RunInput(t, dir, remove+"move.md\n"+remove+"gone/a/b/c.md\n"+remove+"dir/x.md\n"+remove+"file\n"+
		"100644 "+entry("new\n")+"\tchange.md\n"+
		"100644 "+entry("move\n")+"\tto/move.md\n"+
		"100644 "+entry("deep\n")+"\tv/w/x/y/z/deep.md\n"+
		"100644 "+entry("now a file\n")+"\tdir\n"+
		"100644 "+entry("now in a directory\n")+"\tfile/y.md\n", "update-index", "--add", "--index-info")
	send(githost.At(base), gittest.Run(t, dir, "commit-tree", gittest.Run(t, dir, "write-tree"), "-p", base, "-m", "live tree changes"))
}

// GitHub stores a tree with a submodule entry under the id git computed. The
// submodule's commit is one that the repository does not hold.
func TestGitHubLiveSendsASubmodule(t *testing.T) {
	owner, repo := liveRepo(t)
	host := githost.New(liveDriver(t, owner, repo))
	dir, base := rootCommit(t, map[string][]byte{"top.md": []byte("top\n")}, "live submodule\n")
	sub := "160000 commit " + strings.Repeat("1", 40) + "\tlib"
	tree := gittest.RunInput(t, dir, gittest.Run(t, dir, "ls-tree", base)+"\n"+sub+"\n", "mktree")
	commit := gittest.Run(t, dir, "commit-tree", tree, "-m", "live submodule")
	ref := liveBranch(t, host, "submodule")
	res, err := host.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: ref, Old: githost.Absent(), New: githost.At(commit)}},
	})
	if err != nil || res.Outcome != githost.Applied {
		t.Fatalf("transact = %+v, %v", res, err)
	}
	stored, ok, err := host.ReadRefCommit(t.Context(), ref)
	if err != nil || !ok || stored.Tree != tree {
		t.Errorf("GitHub stored the tree as %s (%t, %v), not the local %s", stored.Tree, ok, err, tree)
	}
}

// GitHub serves the file a symlink names, which the fake copies. If this reads
// the link's text instead, the fake and the ReadBlob comments are wrong.
func TestGitHubLiveReadBlobOfASymlink(t *testing.T) {
	owner, repo := liveRepo(t)
	host := githost.New(liveDriver(t, owner, repo))
	const content = "the target's content\n"
	dir, _ := rootCommit(t, map[string][]byte{"docs/target.md": []byte(content)}, "live symlink target\n")
	if err := os.Symlink("docs/target.md", filepath.Join(dir, "link.md")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "add", "--all")
	gittest.Run(t, dir, "commit", "--quiet", "--message", "live symlink")
	commit := gittest.Run(t, dir, "rev-parse", "HEAD")
	ref := liveBranch(t, host, "symlink")
	res, err := host.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: ref, Old: githost.Absent(), New: githost.At(commit)}},
	})
	if err != nil || res.Outcome != githost.Applied {
		t.Fatalf("transact = %+v, %v", res, err)
	}
	if got, ok, err := host.ReadBlob(t.Context(), res.Written, "link.md"); err != nil || !ok || string(got) != content {
		t.Errorf("read of a symlink = %q, %t, %v; want the target's content %q", got, ok, err, content)
	}
}

// The default size cap of an attachment is 20 MiB. The result and the time
// of its upload are logged; a refusal by GitHub and a client timeout are told
// apart, since only a refusal is a reason to lower the cap.
func TestGitHubLiveLargeBlob(t *testing.T) {
	owner, repo := liveRepo(t)
	host := githost.New(liveDriver(t, owner, repo))
	content := make([]byte, 20<<20)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	dir, commit := rootCommit(t, map[string][]byte{"big.bin": content}, "live large blob\n")
	ref := liveBranch(t, host, "blob")
	driver := liveDriver(t, owner, repo)
	start := time.Now()
	_, _, err := driver.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: ref, Old: githost.Absent(), New: githost.At(commit)}},
	})
	took := time.Since(start).Round(time.Millisecond)
	if refused, ok := errors.AsType[*githost.RefusedError](err); ok {
		t.Errorf("GitHub refused the 20 MiB blob after %s: %v; lower the default attachment cap", took, refused)
		return
	}
	if err != nil {
		t.Errorf("the 20 MiB upload failed after %s without a refusal from GitHub (a timeout or a transport failure, not a reason to lower the cap): %v", took, err)
		return
	}
	t.Logf("GitHub accepted the 20 MiB blob; the upload and ref update took %s", took)
}
