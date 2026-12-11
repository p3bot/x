package gittest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/p3bot/x/git/githost"
)

// ContractDriver is a driver under the driver contract suite, over a new
// empty repository.
type ContractDriver struct {
	Driver githost.Driver
	// Inject queues a fault for the driver's next transaction. Nil means the
	// driver has no fault injector, and the host-ambiguity group is skipped.
	Inject func(githost.Fault)
}

// DriverContract runs the driver contract suite through githost.Host.
// newDriver returns a driver over a new empty repository for each subtest.
//
// The compare-and-swap and object-read groups run against every driver. The
// host-ambiguity group needs a fault injector; without one it is skipped by name.
func DriverContract(t *testing.T, newDriver func(t *testing.T) ContractDriver) {
	t.Run("compare-and-swap", func(t *testing.T) {
		for name, test := range casContract {
			t.Run(name, func(t *testing.T) {
				d := newDriver(t)
				test(t, newContract(t, d.Driver))
			})
		}
	})
	t.Run("object-reads", func(t *testing.T) {
		for name, test := range readContract {
			t.Run(name, func(t *testing.T) {
				d := newDriver(t)
				test(t, newContract(t, d.Driver))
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
				test(t, newContract(t, d.Driver), d.Inject)
			})
		}
	})
}

// Refs of the contract suite: a content branch and a lock.
const (
	contractBranch = "refs/heads/" + Branch
	contractLock   = "refs/locks/contract"
	contractOther  = "refs/heads/other"
)

var casContract = map[string]func(t *testing.T, c *contract){
	"absent to value": func(t *testing.T, c *contract) {
		head := c.commit(t, "head")
		res := c.transact(t, githost.RefUpdate{Name: contractBranch, Old: githost.Absent(), New: githost.At(head)})
		c.wantOutcome(t, res, githost.Applied, githost.RefApplied)
		c.wantRefs(t, map[string]githost.RefValue{contractBranch: githost.At(head)})
	},
	"value to absent": func(t *testing.T, c *contract) {
		head := c.seed(t, contractBranch, "head")
		res := c.transact(t, githost.RefUpdate{Name: contractBranch, Old: githost.At(head), New: githost.Absent()})
		c.wantOutcome(t, res, githost.Applied, githost.RefApplied)
		c.wantRefs(t, map[string]githost.RefValue{contractBranch: githost.Absent()})
	},
	"lost race reports the observed refs": func(t *testing.T, c *contract) {
		base := c.seed(t, contractBranch, "base")
		theirs, ours := c.commit(t, "theirs"), c.commit(t, "ours")
		c.transact(t, githost.RefUpdate{Name: contractBranch, Old: githost.At(base), New: githost.At(theirs)})
		res := c.transact(t, githost.RefUpdate{Name: contractBranch, Old: githost.At(base), New: githost.At(ours)})
		c.wantOutcome(t, res, githost.Lost, githost.RefLost)
		c.wantObserved(t, res, githost.At(theirs))
		c.wantRetries(t, res.Cost, 0)
		c.wantRefs(t, map[string]githost.RefValue{contractBranch: githost.At(theirs)})
	},
	"multi-ref update with one wrong old value changes nothing": func(t *testing.T, c *contract) {
		head := c.seed(t, contractBranch, "head")
		lock := c.seed(t, contractLock, "lock")
		stale, next := c.commit(t, "stale"), c.commit(t, "next")
		res := c.transact(t,
			githost.RefUpdate{Name: contractBranch, Old: githost.At(stale), New: githost.At(next)},
			githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Lost, githost.RefLost, githost.RefUnchanged)
		c.wantObserved(t, res, githost.At(head), githost.At(lock))
		c.wantRefs(t, map[string]githost.RefValue{contractBranch: githost.At(head), contractLock: githost.At(lock)})
	},
	"force-released lock with an unmoved branch reports the delete lost": func(t *testing.T, c *contract) {
		head := c.seed(t, contractBranch, "head")
		lock := c.seed(t, contractLock, "lock")
		next := c.commit(t, "next")
		c.transact(t, githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.Absent()})
		res := c.transact(t,
			githost.RefUpdate{Name: contractBranch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Lost, githost.RefUnchanged, githost.RefLost)
		c.wantObserved(t, res, githost.At(head), githost.Absent())
		c.wantRefs(t, map[string]githost.RefValue{contractBranch: githost.At(head), contractLock: githost.Absent()})
	},
	"lock taken by another value is lost and not retried": func(t *testing.T, c *contract) {
		head := c.seed(t, contractBranch, "head")
		lock := c.seed(t, contractLock, "lock")
		taker, next := c.commit(t, "taker"), c.commit(t, "next")
		c.transact(t, githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.At(taker)})
		res := c.transact(t,
			githost.RefUpdate{Name: contractBranch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Lost, githost.RefUnchanged, githost.RefLost)
		c.wantObserved(t, res, githost.At(head), githost.At(taker))
		c.wantRetries(t, res.Cost, 0)
		c.wantRefs(t, map[string]githost.RefValue{contractBranch: githost.At(head), contractLock: githost.At(taker)})
	},
}

var readContract = map[string]func(t *testing.T, c *contract){
	"missing blob path is not found": func(t *testing.T, c *contract) {
		head := c.commit(t, "head")
		for _, path := range []string{"absent.md", "no such.md", "no such file.md", "dir name/absent.md"} {
			b, ok, err := c.host.ReadBlob(t.Context(), head, path)
			if err != nil || ok {
				t.Errorf("read blob %q = %q, %t, %v; want not found", path, b, ok, err)
			}
		}
	},
}

var ambiguityContract = map[string]func(t *testing.T, c *contract, inject func(githost.Fault)){
	"ref left at its old value is retried": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, contractBranch, "head")
		next := c.commit(t, "next")
		inject(githost.DropBeforeApply())
		res := c.transact(t, githost.RefUpdate{Name: contractBranch, Old: githost.At(head), New: githost.At(next)})
		c.wantOutcome(t, res, githost.Applied, githost.RefApplied)
		c.wantRetries(t, res.Cost, 1)
	},
	"ref left at its old value on every attempt is UPSTREAM_ERROR": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, contractBranch, "head")
		next := c.commit(t, "next")
		for range 4 {
			inject(githost.DropBeforeApply())
		}
		res, err := c.host.Transact(t.Context(), githost.Transaction{Updates: []githost.RefUpdate{
			{Name: contractBranch, Old: githost.At(head), New: githost.At(next)},
		}})
		wantCode(t, err, "UPSTREAM_ERROR")
		c.wantRetries(t, res.Cost, 3)
		c.wantRefs(t, map[string]githost.RefValue{contractBranch: githost.At(head)})
	},
	"one ref applied to a new commit is unresolved": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, contractBranch, "head")
		lock := c.seed(t, contractLock, "lock")
		next := c.commit(t, "next")
		inject(githost.ApplyOnly(contractBranch))
		res := c.transact(t,
			githost.RefUpdate{Name: contractBranch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Unresolved, githost.RefApplied, githost.RefUnchanged)
		c.wantRetries(t, res.Cost, 0)
	},
	"one ref applied to a new commit is unresolved beside a delete read absent": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, contractBranch, "head")
		other := c.seed(t, contractOther, "other")
		lock := c.seed(t, contractLock, "lock")
		next, otherNext := c.commit(t, "next"), c.commit(t, "other next")
		inject(githost.ApplyOnly(contractBranch, contractLock))
		res := c.transact(t,
			githost.RefUpdate{Name: contractBranch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: contractOther, Old: githost.At(other), New: githost.At(otherNext)},
			githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Unresolved, githost.RefApplied, githost.RefUnchanged, githost.RefUnknown)
	},
	"delete applied alone is lost": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, contractBranch, "head")
		lock := c.seed(t, contractLock, "lock")
		next := c.commit(t, "next")
		inject(githost.ApplyOnly(contractLock))
		res := c.transact(t,
			githost.RefUpdate{Name: contractBranch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Lost, githost.RefUnchanged, githost.RefLost)
		c.wantRetries(t, res.Cost, 0)
	},
	"drop after apply is applied": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, contractBranch, "head")
		lock := c.seed(t, contractLock, "lock")
		next := c.commit(t, "next")
		inject(githost.DropAfterApply())
		res := c.transact(t,
			githost.RefUpdate{Name: contractBranch, Old: githost.At(head), New: githost.At(next)},
			githost.RefUpdate{Name: contractLock, Old: githost.At(lock), New: githost.Absent()},
		)
		c.wantOutcome(t, res, githost.Applied, githost.RefApplied, githost.RefApplied)
		c.wantRetries(t, res.Cost, 0)
		c.wantRefs(t, map[string]githost.RefValue{contractBranch: githost.At(next), contractLock: githost.Absent()})
	},
	"Retry-After past the deadline is RATE_LIMITED at once": func(t *testing.T, c *contract, inject func(githost.Fault)) {
		head := c.seed(t, contractBranch, "head")
		next := c.commit(t, "next")
		inject(githost.RateLimit(120 * time.Second))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		_, err := c.host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{
			{Name: contractBranch, Old: githost.At(head), New: githost.At(next)},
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

type contract struct {
	host *githost.Host
}

func newContract(t *testing.T, d githost.Driver) *contract {
	t.Helper()
	return &contract{host: githost.New(d)}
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
