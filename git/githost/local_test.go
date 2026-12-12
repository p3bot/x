package githost_test

import (
	"context"
	"errors"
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

func TestNewLocalNeedsAbsolutePath(t *testing.T) {
	if _, err := githost.NewLocal("remote.git", githost.LocalOptions{}); err == nil {
		t.Error("a relative repository path was accepted")
	}
}

func TestLocalCommitRoundTrip(t *testing.T) {
	gittest.Hermetic(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := githost.New(newLocal(t, gittest.EmptyBare(t), githost.LocalOptions{Now: func() time.Time { return now }}))
	if got, err := h.Clock(t.Context()); err != nil || !got.Equal(now) {
		t.Errorf("clock = %s, %v; want %s", got, err, now)
	}

	message := "subject\n\n  body  \n\n"
	lock := mustCommit(t, h, githost.CommitSpec{Message: message, Author: githost.Signature{Name: "a", Email: "a@example.com"}})
	brisbane := time.Date(2025, 6, 7, 8, 9, 10, 0, time.FixedZone("AEST", 10*3600))
	content := mustCommit(t, h, githost.CommitSpec{
		Parents: []string{lock}, Message: "content\n",
		Author: githost.Signature{Name: "a", Email: "a@example.com", When: brisbane}, Committer: &sig,
	})
	mustApply(t, h, githost.Transaction{Updates: []githost.RefUpdate{create("refs/locks/a", lock), create("refs/heads/main", content)}})

	c, ok, err := h.ReadRefCommit(t.Context(), "refs/locks/a")
	if err != nil || !ok {
		t.Fatalf("read lock commit: %t, %v", ok, err)
	}
	if c.ID != lock || c.Message != message || len(c.Parents) != 0 || c.Tree != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		t.Errorf("lock commit %+v, want the verbatim message on the empty tree", c)
	}
	if !c.Author.When.Equal(now) || !c.Committer.When.Equal(now) || c.Committer.Name != "a" || c.Committer.Email != "a@example.com" {
		t.Errorf("lock commit signatures %+v, %+v; want the author, dated %s by the local clock", c.Author, c.Committer, now)
	}

	c, ok, err = h.ReadRefCommit(t.Context(), "refs/heads/main")
	if err != nil || !ok {
		t.Fatalf("read content commit: %t, %v", ok, err)
	}
	if !slices.Equal(c.Parents, []string{lock}) || !c.Author.When.Equal(brisbane) || !c.Committer.When.Equal(sig.When) || c.Committer.Name != sig.Name {
		t.Errorf("content commit %+v, want its parent and explicit dates", c)
	}
	if _, offset := c.Author.When.Zone(); offset != 10*3600 {
		t.Errorf("author offset %d, want +1000 kept", offset)
	}
	if _, ok, err := h.ReadRefCommit(t.Context(), "refs/locks"); ok || err != nil {
		t.Errorf("a ref above refs/locks/a: %t, %v; want not found", ok, err)
	}
}

func TestLocalReadBlob(t *testing.T) {
	gittest.Hermetic(t)
	dir, head := gittest.BareWithTree(t, map[string]string{"docs/a.md": "hello\n"})
	h := githost.New(newLocal(t, dir, githost.LocalOptions{}))
	if b, ok, err := h.ReadBlob(t.Context(), head, "docs/a.md"); err != nil || !ok || string(b) != "hello\n" {
		t.Errorf("blob = %q, %t, %v; want hello", b, ok, err)
	}
	if _, ok, err := h.ReadBlob(t.Context(), head, "docs/b.md"); err != nil || ok {
		t.Errorf("missing path: %t, %v; want not found", ok, err)
	}
	if _, _, err := h.ReadBlob(t.Context(), head, "docs"); err == nil {
		t.Error("a tree path read as a blob")
	}
	// git resolves the path through a tree or a tag too; neither is a commit.
	gittest.Run(t, dir, "tag", "-a", "-m", "tag", "v1", head)
	for name, id := range map[string]string{
		"tree": gittest.Run(t, dir, "rev-parse", head+"^{tree}"),
		"tag":  gittest.Run(t, dir, "rev-parse", "v1"),
	} {
		if b, ok, err := h.ReadBlob(t.Context(), id, "docs/a.md"); err != nil || ok {
			t.Errorf("read through a %s id = %q, %t, %v; want not found", name, b, ok, err)
		}
	}
}

func TestLocalRepository(t *testing.T) {
	gittest.Hermetic(t)
	dir, head := gittest.BareWithTree(t, map[string]string{"a": "a"})
	h := githost.New(newLocal(t, dir, githost.LocalOptions{}))
	if info, err := h.RepoInfo(t.Context()); err != nil || info != (githost.RepoInfo{DefaultBranch: gittest.Branch, Visibility: githost.VisibilityPrivate}) {
		t.Errorf("repo info %+v, %v", info, err)
	}
	if remote, err := h.Remote(); err != nil || remote.URL != gitcli.FileURL(dir) {
		t.Errorf("remote %+v, %v; want %s", remote, err, gitcli.FileURL(dir))
	}
	mustApply(t, h, githost.Transaction{Updates: []githost.RefUpdate{
		create("refs/locks/b", head), create("refs/locks/a", head), create("refs/locks/a2/x", head),
	}})
	refs, err := h.ListRefs(t.Context(), "refs/locks/")
	want := []githost.Ref{{Name: "refs/locks/a", ID: head}, {Name: "refs/locks/a2/x", ID: head}, {Name: "refs/locks/b", ID: head}}
	if err != nil || !slices.Equal(refs, want) {
		t.Errorf("locks %v, %v; want %v", refs, err, want)
	}
	got, err := h.ReadRefs(t.Context(), "refs/locks/a", "refs/locks/a2", "refs/heads/main")
	if err != nil || got["refs/locks/a"] != githost.At(head) || !got["refs/locks/a2"].IsAbsent() || got["refs/heads/main"] != githost.At(head) {
		t.Errorf("refs %v, %v; want a and main at head, a2 absent", got, err)
	}

	objects := func() int {
		return len(strings.Fields(gittest.Run(t, dir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")))
	}
	before := objects()
	for range 2 {
		cost, err := h.ProbeWrite(t.Context())
		if err != nil || cost != (githost.Cost{HostRequests: 1, HostWrites: 1}) {
			t.Errorf("probe write: %+v, %v", cost, err)
		}
	}
	if added := objects() - before; added != 2 {
		t.Errorf("two probes added %d objects, want 2: a repeat probe must write anew", added)
	}
}

func TestLocalSendsFromBloblessClone(t *testing.T) {
	gittest.Hermetic(t)
	remote, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n", "keep.md": "k\n"})
	clone := gittest.BloblessClone(t, remote)
	blob := gittest.RunInput(t, clone, "b\n", "hash-object", "-w", "--stdin")
	keep := gittest.Run(t, remote, "rev-parse", head+":keep.md")
	// keep.md's blob is on the remote and absent from the clone.
	tree := gittest.RunInput(t, clone, "100644 blob "+blob+"\tb.md\n100644 blob "+keep+"\tkeep.md\n", "mktree", "--missing")
	next := gittest.RunInput(t, clone, "next\n", "commit-tree", tree, "-p", head)

	h := githost.New(newLocal(t, remote, githost.LocalOptions{}))
	mustApply(t, h, githost.Transaction{
		Send:    &githost.Send{From: clone, Commit: next},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(head), New: githost.At(next)}},
	})
	gittest.Run(t, remote, "fsck", "--connectivity-only")
	if b, ok, err := h.ReadBlob(t.Context(), next, "keep.md"); err != nil || !ok || string(b) != "k\n" {
		t.Errorf("kept blob = %q, %t, %v", b, ok, err)
	}
}

func TestLocalSendsCommitFromClone(t *testing.T) {
	gittest.Hermetic(t)
	remote, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
	clone := filepath.Join(t.TempDir(), "clone.git")
	gittest.Run(t, filepath.Dir(clone), "clone", "--quiet", "--bare", remote, clone)
	blob := gittest.RunInput(t, clone, "b\n", "hash-object", "-w", "--stdin")
	tree := gittest.RunInput(t, clone, "100644 blob "+blob+"\tb.md\n", "mktree")
	next := gittest.RunInput(t, clone, "next\n", "commit-tree", tree, "-p", head)

	h := githost.New(newLocal(t, remote, githost.LocalOptions{}))
	res := mustApply(t, h, githost.Transaction{
		Send:    &githost.Send{From: clone, Commit: next},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(head), New: githost.At(next)}},
	})
	if res.Written != next || res.Cost != (githost.Cost{HostRequests: 2, HostWrites: 2}) {
		t.Errorf("written %s, cost %+v; want %s in one fetch and one update", res.Written, res.Cost, next)
	}
	if b, ok, err := h.ReadBlob(t.Context(), next, "b.md"); err != nil || !ok || string(b) != "b\n" {
		t.Errorf("sent blob = %q, %t, %v", b, ok, err)
	}
}

func TestLocalFirstPush(t *testing.T) {
	gittest.Hermetic(t)
	source, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
	other := gittest.RunInput(t, source, "other\n", "commit-tree", gittest.Run(t, source, "rev-parse", head+"^{tree}"))
	var rec events
	remote := gittest.EmptyBare(t)
	h := githost.New(newLocal(t, remote, githost.LocalOptions{Trace: rec.trace}))

	push := githost.FirstPush{From: source, Ref: "refs/heads/main", Commit: head, Expected: githost.Absent()}
	if res, err := h.PushFirstContent(t.Context(), push); err != nil || res.Outcome != githost.Applied {
		t.Fatalf("first push: %+v, %v; want applied", res, err)
	}
	if !slices.Contains(rec.names(), "git push") {
		t.Errorf("trace %v has no push", rec.names())
	}
	push.Commit = other
	res, err := h.PushFirstContent(t.Context(), push)
	if err != nil || res.Outcome != githost.Lost || res.Refs[0].Observed != githost.At(head) {
		t.Errorf("stale push: %+v, %v; want lost, observing the first head", res, err)
	}
	push.Expected = githost.At(head)
	if res, err := h.PushFirstContent(t.Context(), push); err != nil || res.Outcome != githost.Applied {
		t.Errorf("push leased on the fetched head: %+v, %v; want applied", res, err)
	}
}

func TestLocalTrace(t *testing.T) {
	gittest.Hermetic(t)
	var rec events
	dir, head := gittest.BareWithTree(t, map[string]string{"a": "a"})
	h := githost.New(newLocal(t, dir, githost.LocalOptions{Trace: rec.trace}))
	mustApply(t, h, githost.Transaction{Updates: []githost.RefUpdate{create("refs/locks/a", head)}})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	i := slices.IndexFunc(rec.list, func(e githost.Event) bool { return e.Name == "git update-ref" })
	if i < 0 {
		t.Fatalf("trace %v has no update-ref", rec.list)
	}
	if e := rec.list[i]; e.Git == nil || e.Git.Dir != dir || e.Start.IsZero() || e.Git.ExitCode != 0 {
		t.Errorf("update-ref event %+v, want the git invocation", e)
	}
}

func TestLocalGitUnavailableIsRefused(t *testing.T) {
	l, err := githost.NewLocal(t.TempDir(), githost.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := githost.New(l)
	res, err := h.Transact(t.Context(), githost.Transaction{Updates: []githost.RefUpdate{create("refs/heads/main", "1234567890123456789012345678901234567890")}})
	if p := fault.Payload(err); p.Code != "GIT_UNAVAILABLE" {
		t.Errorf("error %v, want GIT_UNAVAILABLE", err)
	}
	if res.Cost != (githost.Cost{HostRequests: 1}) {
		t.Errorf("cost %+v, want one refused request and no read-back", res.Cost)
	}
}

func TestLocalRequestTimeout(t *testing.T) {
	gittest.Hermetic(t)
	source, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
	l := newLocal(t, gittest.EmptyBare(t), githost.LocalOptions{})
	h := githost.New(l)
	if _, err := h.ReadRefs(t.Context(), "refs/heads/main"); err != nil {
		t.Fatal(err) // checks git's version before the bound is shortened
	}
	l.SetRequestTimeout(time.Nanosecond)
	if _, err := h.ReadRefs(t.Context(), "refs/heads/main"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("read under a 1ns request bound: %v, want the deadline exceeded", err)
	}
	// The first push may send a whole history, so the bound does not apply.
	push := githost.FirstPush{From: source, Ref: "refs/heads/main", Commit: head, Expected: githost.Absent()}
	if res, err := h.PushFirstContent(t.Context(), push); err != nil || res.Outcome != githost.Applied {
		t.Fatalf("first push under a 1ns request bound: %+v, %v; want applied", res, err)
	}
	l.SetRequestTimeout(githost.RequestTimeout)
	if got, err := h.ReadRefs(t.Context(), "refs/heads/main"); err != nil || got["refs/heads/main"] != githost.At(head) {
		t.Errorf("main = %v, %v; want the pushed head", got, err)
	}
}

func TestLocalSendOfAMissingCommitIsALocalFailure(t *testing.T) {
	gittest.Hermetic(t)
	remote, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
	missing := strings.Repeat("1", 40)
	res, err := githost.New(newLocal(t, remote, githost.LocalOptions{})).Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: gittest.EmptyBare(t), Commit: missing},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(head), New: githost.At(missing)}},
	})
	if unsent, ok := errors.AsType[*githost.NotSentError](err); !ok || !unsent.Local {
		t.Errorf("error = %v, want a local failure that sent nothing", err)
	}
	// The fetch alone: no read-back and no retry.
	if res.Cost.HostRequests != 1 || res.Cost.TransportRetries != 0 {
		t.Errorf("cost = %+v, want one request", res.Cost)
	}
}
