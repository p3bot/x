package gittest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/git/githost"
)

// ContractFiles is the content of the one commit a contract repository holds
// on its default branch, which the suite reads and never moves. The suite
// reads other paths as missing.
var ContractFiles = map[string]string{
	"README.md":        "contract seed\n",
	"docs/guide.md":    "a file in a directory\n",
	"docs/space in.md": "a name with spaces\n",
}

// ContractDriver is a driver under the driver contract suite, over a
// repository that already holds one commit on its default branch, with a
// non-empty tree that has none of the paths the suite reads as missing, so a
// host that refuses object writes to an empty repository can run the suite.
type ContractDriver struct {
	Driver githost.Driver
	// Files is the content of that commit, keyed by path, when the harness
	// knows it, as the fixtures' is ContractFiles. The suite then reads each
	// file back; nil skips that check.
	Files map[string]string
	// DefaultBranch is the repository's default branch, without refs/heads/,
	// when the harness knows it, as the fixtures' is Branch. The suite then
	// checks the reported name against it; with "" it checks only that the
	// reported branch exists.
	DefaultBranch string
	// Inject queues a fault for the driver's next transaction. Nil means the
	// driver has no fault injector, and the host-ambiguity group is skipped.
	Inject func(githost.Fault)
	// SetPushRule sets the driver's answer on a branch. Nil means that a test
	// cannot set one, and the check of set answers is skipped.
	SetPushRule func(ref string, rule githost.PushRule)
	// DefaultBranchPush is the verdict on the default branch, when the harness
	// knows its rules; zero checks only that there is one.
	DefaultBranchPush githost.PushVerdict
	// AbsentBranchPush is the verdict on a branch that does not exist.
	AbsentBranchPush githost.PushVerdict
}

// DriverContract runs the driver contract suite through githost.Host.
// newDriver returns a driver over a contract repository for each subtest; a
// shared repository, such as a live one, is fine.
//
// The suite never touches the default branch. Every content branch and lock
// it uses is named for its run and subtest, and removed when the subtest
// ends, so concurrent and repeated runs on one repository do not meet.
//
// The compare-and-swap and object-read groups run against every driver. The
// host-ambiguity group needs a fault injector; without one it is skipped by name.
func DriverContract(t *testing.T, newDriver func(t *testing.T) ContractDriver) {
	run := strings.ToLower(rand.Text()[:8])
	t.Run("compare-and-swap", func(t *testing.T) {
		for name, test := range casContract {
			t.Run(name, func(t *testing.T) {
				d := newDriver(t)
				test(t, newContract(t, d, run))
			})
		}
	})
	t.Run("object-reads", func(t *testing.T) {
		for name, test := range readContract {
			t.Run(name, func(t *testing.T) {
				d := newDriver(t)
				test(t, newContract(t, d, run))
			})
		}
	})
	t.Run("host-ambiguity", func(t *testing.T) {
		if newDriver(t).Inject == nil {
			t.Skip("host-ambiguity group skipped: the driver has no fault injector")
		}
		for name, test := range ambiguityContract {
			t.Run(name, func(t *testing.T) {
				d := newDriver(t)
				test(t, newContract(t, d, run), d.Inject)
			})
		}
	})
}

var casContract = map[string]func(t *testing.T, c *contract){
	"absent to value": func(t *testing.T, c *contract) {
		head := c.commit(t, "head")
		res := c.transact(t, githost.RefUpdate{Name: c.branch, Old: githost.Absent(), New: githost.At(head)})
		c.wantOutcome(t, res, githost.Applied, githost.RefApplied)
		c.wantRefs(t, map[string]githost.RefValue{c.branch: githost.At(head)})
	},
	"value to absent": func(t *testing.T, c *contract) {
		head := c.seed(t, c.branch, "head")
		res := c.transact(t, githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.Absent()})
		c.wantOutcome(t, res, githost.Applied, githost.RefApplied)
		c.wantRefs(t, map[string]githost.RefValue{c.branch: githost.Absent()})
	},
	"lost race reports the observed refs": func(t *testing.T, c *contract) {
		base := c.seed(t, c.branch, "base")
		theirs, ours := c.commit(t, "theirs"), c.commit(t, "ours")
		c.transact(t, githost.RefUpdate{Name: c.branch, Old: githost.At(base), New: githost.At(theirs)})
		res := c.transact(t, githost.RefUpdate{Name: c.branch, Old: githost.At(base), New: githost.At(ours)})
		c.wantOutcome(t, res, githost.Lost, githost.RefLost)
		c.wantObserved(t, res, githost.At(theirs))
		c.wantRetries(t, res.Cost, 0)
		c.wantRefs(t, map[string]githost.RefValue{c.branch: githost.At(theirs)})
	},
	"multi-ref update with one wrong old value changes nothing": func(t *testing.T, c *contract) {
		head := c.seed(t, c.branch, "head")
		lock := c.seed(t, c.lock, "lock")
		stale, next := c.commit(t, "stale"), c.commit(t, "next")
		res := c.transact(t,
			githost.RefUpdate{Name: c.branch, Old: githost.At(stale), New: githost.At(next)},
			githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Lost, githost.RefLost, githost.RefUnchanged)
		c.wantObserved(t, res, githost.At(head), githost.At(lock))
		c.wantRefs(t, map[string]githost.RefValue{c.branch: githost.At(head), c.lock: githost.At(lock)})
	},
	"force-released lock with an unmoved branch reports the delete lost": func(t *testing.T, c *contract) {
		head := c.seed(t, c.branch, "head")
		lock := c.seed(t, c.lock, "lock")
		next := c.commit(t, "next")
		c.transact(t, githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.Absent()})
		res := c.transact(t,
			githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Lost, githost.RefUnchanged, githost.RefLost)
		c.wantObserved(t, res, githost.At(head), githost.Absent())
		c.wantRefs(t, map[string]githost.RefValue{c.branch: githost.At(head), c.lock: githost.Absent()})
	},
	"lock taken by another value is lost and not retried": func(t *testing.T, c *contract) {
		head := c.seed(t, c.branch, "head")
		lock := c.seed(t, c.lock, "lock")
		taker, next := c.commit(t, "taker"), c.commit(t, "next")
		c.transact(t, githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.At(taker)})
		res := c.transact(t,
			githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Lost, githost.RefUnchanged, githost.RefLost)
		c.wantObserved(t, res, githost.At(head), githost.At(taker))
		c.wantRetries(t, res.Cost, 0)
		c.wantRefs(t, map[string]githost.RefValue{c.branch: githost.At(head), c.lock: githost.At(taker)})
	},
}

var readContract = map[string]func(t *testing.T, c *contract){
	"missing blob path is not found": func(t *testing.T, c *contract) {
		head := c.head(t)
		for _, path := range []string{"absent.md", "no such.md", "no such file.md", "dir name/absent.md", "docs/absent.md", "README.md/inside"} {
			b, ok, err := c.host.ReadBlob(t.Context(), head, path)
			if err != nil || ok {
				t.Errorf("read blob %q = %q, %t, %v; want not found", path, b, ok, err)
			}
		}
	},
	"blob at a path is read": func(t *testing.T, c *contract) {
		if c.files == nil {
			t.Skip("the harness did not name the files of the default branch")
		}
		head := c.head(t)
		for path, want := range c.files {
			b, ok, err := c.host.ReadBlob(t.Context(), head, path)
			if err != nil || !ok || string(b) != want {
				t.Errorf("read blob %q = %q, %t, %v; want %q", path, b, ok, err, want)
			}
		}
	},
	"repository names its default branch": func(t *testing.T, c *contract) {
		info, err := c.host.RepoInfo(t.Context())
		if err != nil || info.DefaultBranch == "" || info.Visibility.String() == "" || info.Visibility < githost.VisibilityPrivate || info.Visibility > githost.VisibilityPublic {
			t.Errorf("repository info = %+v, %v; want a default branch and a visibility", info, err)
		}
		if (info.ID == "") != (info.Owner == "" || info.Name == "") {
			t.Errorf("repository info = %+v; want an id with an owner and a name, or none of them", info)
		}
		if c.defaultBranch != "" && info.DefaultBranch != c.defaultBranch {
			t.Errorf("default branch = %q, want %q", info.DefaultBranch, c.defaultBranch)
		}
		// head fails the test when the reported branch does not exist.
		c.head(t)
	},
	"push rule of the default branch": func(t *testing.T, c *contract) {
		info, err := c.host.RepoInfo(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// Host fails an answer that is none of the three.
		rule, err := c.host.PushRule(t.Context(), "refs/heads/"+info.DefaultBranch)
		if err != nil || c.defaultBranchPush != 0 && rule.Verdict() != c.defaultBranchPush {
			t.Errorf("push rule = %s, %v; want %s", rule, err, c.defaultBranchPush)
		}
	},
	"push rule of an absent branch": func(t *testing.T, c *contract) {
		rule, err := c.host.PushRule(t.Context(), c.branch)
		if err != nil || rule.Verdict() != c.absentBranchPush {
			t.Errorf("push rule = %s, %v; want %s", rule, err, c.absentBranchPush)
		}
	},
	"push rule set by a test": func(t *testing.T, c *contract) {
		if c.setPushRule == nil {
			t.Skip("the driver takes no push rule from a test")
		}
		c.seed(t, c.branch, "head")
		for _, want := range []githost.PushRule{
			githost.PushBlocked("requires a pull request"), githost.PushUnknown("not readable"), githost.PushAllowed(),
		} {
			// c.other does not exist.
			for _, ref := range []string{c.branch, c.other} {
				c.setPushRule(ref, want)
				if got, err := c.host.PushRule(t.Context(), ref); err != nil || got != want {
					t.Errorf("push rule of %s = %s, %v; want %s", ref, got, err, want)
				}
			}
		}
	},
	"ref commit carries its message and dates": func(t *testing.T, c *contract) {
		sig := githost.Signature{Name: CommitName, Email: CommitEmail, When: time.Unix(1700000000, 0).UTC()}
		committer := githost.Signature{Name: "Committer", Email: "committer@example.com", When: time.Unix(1700000100, 0).UTC()}
		id, _, err := c.host.CreateCommit(t.Context(), githost.CommitSpec{Message: "subject\n\nbody\n", Author: sig, Committer: &committer})
		if err != nil {
			t.Fatal(err)
		}
		c.wantOutcome(t, c.transact(t, githost.RefUpdate{Name: c.branch, Old: githost.Absent(), New: githost.At(id)}), githost.Applied, githost.RefApplied)
		got, ok, err := c.host.ReadRefCommit(t.Context(), c.branch)
		if err != nil || !ok {
			t.Fatalf("read ref commit = %v, %t, %v", got, ok, err)
		}
		if got.ID != id || strings.TrimRight(got.Message, "\n") != "subject\n\nbody" || got.Author.Name != CommitName || !got.Author.When.Equal(sig.When) ||
			got.Committer.Name != "Committer" || got.Committer.Email != "committer@example.com" || !got.Committer.When.Equal(committer.When) {
			t.Errorf("ref commit = %+v, want id %s, the message, and both signatures", got, id)
		}
		if _, ok, err := c.host.ReadRefCommit(t.Context(), c.other); err != nil || ok {
			t.Errorf("read ref commit of an absent ref = %t, %v; want absent", ok, err)
		}
	},
	"commit with no date is dated by the host clock": func(t *testing.T, c *contract) {
		before, err := c.host.Clock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		id, _, err := c.host.CreateCommit(t.Context(), githost.CommitSpec{
			Message: "lock\n", Author: githost.Signature{Name: CommitName, Email: CommitEmail},
		})
		if err != nil {
			t.Fatal(err)
		}
		c.wantOutcome(t, c.transact(t, githost.RefUpdate{Name: c.lock, Old: githost.Absent(), New: githost.At(id)}), githost.Applied, githost.RefApplied)
		after, err := c.host.Clock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		got, ok, err := c.host.ReadRefCommit(t.Context(), c.lock)
		if err != nil || !ok {
			t.Fatalf("read ref commit = %v, %t, %v", got, ok, err)
		}
		slack := 2 * time.Second
		if got.Committer.When.Before(before.Add(-slack)) || got.Committer.When.After(after.Add(slack)) {
			t.Errorf("committer date %v is outside the host clock %v to %v", got.Committer.When, before, after)
		}
	},
	"reading a ref does not read one that starts with its name": func(t *testing.T, c *contract) {
		longer := c.track(c.lock + "2")
		c.seed(t, longer, "longer")
		got, err := c.host.ReadRefs(t.Context(), c.lock, longer)
		if err != nil || !got[c.lock].IsAbsent() || got[longer].IsAbsent() {
			t.Errorf("read refs = %v, %v; want %s absent and %s present", got, err, c.lock, longer)
		}
		_, ok, err := c.host.ReadRefCommit(t.Context(), c.lock)
		if err != nil || ok {
			t.Errorf("read ref commit of %s = %t, %v; want absent", c.lock, ok, err)
		}
	},
	"listing by prefix returns that prefix sorted": func(t *testing.T, c *contract) {
		second, first := c.track(c.lock+"-b"), c.track(c.lock+"-a")
		c.seed(t, second, "b")
		c.seed(t, first, "a")
		c.seed(t, c.branch, "branch")
		refs, err := c.host.ListRefs(t.Context(), c.lock[:strings.LastIndex(c.lock, "/")+1])
		if err != nil {
			t.Fatal(err)
		}
		var mine []string
		for _, r := range refs {
			if strings.HasPrefix(r.Name, c.lock) {
				mine = append(mine, r.Name)
			}
			if !strings.HasPrefix(r.Name, "refs/locks/") {
				t.Errorf("listing refs/locks/ returned %s", r.Name)
			}
		}
		if want := []string{first, second}; !slices.Equal(mine, want) {
			t.Errorf("listed %v, want %v", mine, want)
		}
	},
}

var ambiguityContract = map[string]func(t *testing.T, c *contract, inject func(githost.Fault)){
	"ref left at its old value is retried": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, c.branch, "head")
		next := c.commit(t, "next")
		inject(githost.DropBeforeApply())
		res := c.transact(t, githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.At(next)})
		c.wantOutcome(t, res, githost.Applied, githost.RefApplied)
		c.wantRetries(t, res.Cost, 1)
	},
	"ref left at its old value on every attempt is UPSTREAM_ERROR": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, c.branch, "head")
		next := c.commit(t, "next")
		for range 4 {
			inject(githost.DropBeforeApply())
		}
		res, err := c.host.Transact(t.Context(), githost.Transaction{Updates: []githost.RefUpdate{
			{Name: c.branch, Old: githost.At(head), New: githost.At(next)},
		}})
		wantCode(t, err, "UPSTREAM_ERROR")
		c.wantRetries(t, res.Cost, 3)
		c.wantRefs(t, map[string]githost.RefValue{c.branch: githost.At(head)})
	},
	"one ref applied to a new commit is unresolved": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, c.branch, "head")
		lock := c.seed(t, c.lock, "lock")
		next := c.commit(t, "next")
		inject(githost.ApplyOnly(c.branch))
		res := c.transact(t,
			githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Unresolved, githost.RefApplied, githost.RefUnchanged)
		c.wantRetries(t, res.Cost, 0)
	},
	"one ref applied to a new commit is unresolved beside a delete read absent": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, c.branch, "head")
		other := c.seed(t, c.other, "other")
		lock := c.seed(t, c.lock, "lock")
		next, otherNext := c.commit(t, "next"), c.commit(t, "other next")
		inject(githost.ApplyOnly(c.branch, c.lock))
		res := c.transact(t,
			githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: c.other, Old: githost.At(other), New: githost.At(otherNext)},
			githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Unresolved, githost.RefApplied, githost.RefUnchanged, githost.RefUnknown)
	},
	"delete applied alone is lost": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, c.branch, "head")
		lock := c.seed(t, c.lock, "lock")
		next := c.commit(t, "next")
		inject(githost.ApplyOnly(c.lock))
		res := c.transact(t,
			githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Lost, githost.RefUnchanged, githost.RefLost)
		c.wantRetries(t, res.Cost, 0)
	},
	"drop after apply is applied": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, c.branch, "head")
		lock := c.seed(t, c.lock, "lock")
		next := c.commit(t, "next")
		inject(githost.DropAfterApply())
		res := c.transact(t,
			githost.RefUpdate{Name: c.branch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: c.lock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Applied, githost.RefApplied, githost.RefApplied)
		c.wantRetries(t, res.Cost, 0)
		c.wantRefs(t, map[string]githost.RefValue{c.branch: githost.At(next), c.lock: githost.Absent()})
	},
	"Retry-After past the deadline is RATE_LIMITED at once": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, c.branch, "head")
		next := c.commit(t, "next")
		inject(githost.RateLimit(120 * time.Second))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		_, err := c.host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{
			{Name: c.branch, Old: githost.At(head), New: githost.At(next)},
		}})
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("returned after %s, want at once", elapsed)
		}
		wantCode(t, err, "RATE_LIMITED")
		if after, ok := errors.AsType[interface {
			error
			RetryAfter() string
		}](err); !ok || after.RetryAfter() != "2m" {
			t.Errorf("retry-after of %v: want 2m", err)
		}
	},
}

// contract is one subtest's view of a host: the refs it may use, named
// uniquely, and the host.
type contract struct {
	host *githost.Host
	// branch and other are content branches, lock is a lock; none exists
	// when the subtest starts.
	branch, lock, other string
	extra               []string
	// files is the driver's Files.
	files map[string]string
	// defaultBranch is the driver's DefaultBranch.
	defaultBranch string
	// The driver's SetPushRule, DefaultBranchPush, and AbsentBranchPush.
	setPushRule                         func(ref string, rule githost.PushRule)
	defaultBranchPush, absentBranchPush githost.PushVerdict
}

func newContract(t *testing.T, d ContractDriver, run string) *contract {
	t.Helper()
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(t.Name()))
	id := fmt.Sprintf("%s-%08x", run, sum.Sum32())
	c := &contract{
		host:          githost.New(d.Driver),
		files:         d.Files,
		defaultBranch: d.DefaultBranch,
		setPushRule:   d.SetPushRule,

		defaultBranchPush: d.DefaultBranchPush,
		absentBranchPush:  d.AbsentBranchPush,

		branch: "refs/heads/contract-" + id,
		other:  "refs/heads/contract-" + id + "-other",
		lock:   "refs/locks/contract-" + id,
	}
	t.Cleanup(func() { c.cleanup(t) })
	return c
}

// track registers a ref beyond the three, so the subtest's end removes it.
func (c *contract) track(name string) string {
	c.extra = append(c.extra, name)
	return name
}

// cleanup removes every ref the subtest may have made. It runs after the
// subtest's context ends, so it has one of its own.
func (c *contract) cleanup(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	names := append([]string{c.branch, c.other, c.lock}, c.extra...)
	got, err := c.host.ReadRefs(ctx, names...)
	if err != nil {
		t.Errorf("clean up: read refs: %v", err)
		return
	}
	for _, n := range names {
		if got[n].IsAbsent() {
			continue
		}
		res, err := c.host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: n, Old: got[n], New: githost.Absent()}}})
		if err != nil || res.Outcome != githost.Applied {
			t.Errorf("clean up: delete %s: %+v %v", n, res, err)
		}
	}
}

// head reads the default branch's commit, which holds ContractFiles.
func (c *contract) head(t *testing.T) string {
	t.Helper()
	info, err := c.host.RepoInfo(t.Context())
	if err != nil {
		t.Fatalf("repository info: %v", err)
	}
	ref := "refs/heads/" + info.DefaultBranch
	got, err := c.host.ReadRefs(t.Context(), ref)
	if err != nil || got[ref].ID() == "" {
		t.Fatalf("read %s: %v, %v", ref, got[ref], err)
	}
	return got[ref].ID()
}

// commit creates a parentless commit on the empty tree, made distinct by
// message.
func (c *contract) commit(t *testing.T, message string) string {
	t.Helper()
	sig := githost.Signature{Name: CommitName, Email: CommitEmail, When: time.Unix(1700000000, 0).UTC()}
	id, _, err := c.host.CreateCommit(t.Context(), githost.CommitSpec{Message: message + "\n", Author: sig, Committer: &sig})
	if err != nil {
		t.Fatalf("create commit %q: %v", message, err)
	}
	return id
}

// seed creates ref at a new commit and returns the commit.
func (c *contract) seed(t *testing.T, ref, message string) string {
	t.Helper()
	id := c.commit(t, message)
	c.wantOutcome(t, c.transact(t, githost.RefUpdate{Name: ref, Old: githost.Absent(), New: githost.At(id)}), githost.Applied, githost.RefApplied)
	return id
}

func (c *contract) transact(t *testing.T, updates ...githost.RefUpdate) githost.Result {
	t.Helper()
	res, err := c.host.Transact(t.Context(), githost.Transaction{Updates: updates})
	if err != nil {
		t.Fatalf("transaction %v: %v", updates, err)
	}
	return res
}

// wantOutcome checks the call outcome and each ref's, in update order; a
// single ref outcome applies to every ref.
func (c *contract) wantOutcome(t *testing.T, res githost.Result, want githost.Outcome, refs ...githost.RefOutcome) {
	t.Helper()
	if res.Outcome != want {
		t.Errorf("outcome = %s, want %s (cause %v)", res.Outcome, want, res.Cause)
	}
	if len(refs) == 1 && len(res.Refs) > 1 {
		for range len(res.Refs) - 1 {
			refs = append(refs, refs[0])
		}
	}
	if len(res.Refs) != len(refs) {
		t.Fatalf("%d ref results, want %d", len(res.Refs), len(refs))
	}
	for i, r := range res.Refs {
		if r.Outcome != refs[i] {
			t.Errorf("ref %s outcome = %s, want %s", r.Name, r.Outcome, refs[i])
		}
	}
}

func (c *contract) wantObserved(t *testing.T, res githost.Result, want ...githost.RefValue) {
	t.Helper()
	for i, r := range res.Refs {
		if r.Observed != want[i] {
			t.Errorf("ref %s observed %s, want %s", r.Name, r.Observed, want[i])
		}
	}
}

func (c *contract) wantRetries(t *testing.T, cost githost.Cost, want int) {
	t.Helper()
	if cost.TransportRetries != want {
		t.Errorf("transport retries = %d, want %d", cost.TransportRetries, want)
	}
}

// wantRefs reads the refs back from the host.
func (c *contract) wantRefs(t *testing.T, want map[string]githost.RefValue) {
	t.Helper()
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	got, err := c.host.ReadRefs(t.Context(), names...)
	if err != nil {
		t.Fatal(err)
	}
	for n, v := range want {
		if got[n] != v {
			t.Errorf("ref %s = %s, want %s", n, got[n], v)
		}
	}
}

func wantCode(t *testing.T, err error, want string) {
	t.Helper()
	coded, ok := errors.AsType[interface {
		error
		Code() string
	}](err)
	if !ok || coded.Code() != want {
		t.Errorf("error %v: want code %s", err, want)
	}
}
