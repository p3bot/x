package docstore

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
)

// Bounds of the branch loop, which runs again when another writer moved the
// branch between the head it built on and its write.
const (
	branchAttempts = 8
	retryBase      = 50 * time.Millisecond
	retryMax       = 2 * time.Second
)

// branchWriter writes commits to a store's content branch.
type branchWriter struct {
	stores *Stores
	st     Store
	host   *githost.Host
	locks  *gitlock.Locks
	branch string
	author gitcli.Signature
	// hold is the lock that the write ends, or nil.
	hold *gitlock.Hold
	// cost is where every request is counted.
	cost *githost.Cost
}

func (s *Stores) newBranchWriter(ctx context.Context, reg registry, st Store, cost *githost.Cost) (*branchWriter, error) {
	w := &branchWriter{stores: s, st: st, cost: cost}
	var err error
	if w.author, err = s.identity(ctx, reg, st); err != nil {
		return nil, err
	}
	if w.host, w.locks, err = s.hostOf(st); err != nil {
		return nil, err
	}
	info, err := w.host.RepoInfo(ctx)
	if err != nil {
		return nil, err
	}
	w.branch = "refs/heads/" + info.DefaultBranch
	return w, nil
}

// loop runs attempt until it reports that it is done, waiting longer after each
// time. Each attempt runs within the deadline of the hold, if it has one. again
// is the fix of a write that other writers kept from landing.
func (w *branchWriter) loop(ctx context.Context, again string, attempt func(context.Context) (done bool, err error)) error {
	for n := 1; ; n++ {
		if done, err := w.try(ctx, n, again, attempt); done || err != nil {
			return err
		}
	}
}

func (w *branchWriter) try(caller context.Context, n int, again string, attempt func(context.Context) (bool, error)) (bool, error) {
	ctx := caller
	if w.hold != nil {
		var cancel context.CancelFunc
		ctx, cancel = w.hold.Context(caller)
		defer cancel()
	}
	contended := func(cause error) error {
		message := fmt.Sprintf("other writers moved the branch of store %s on each of %d attempts", w.st.AddressName, n)
		if past(ctx) && !past(caller) {
			message = fmt.Sprintf("the write to store %s did not land within the time limit of its lock", w.st.AddressName)
		}
		return CodeContended.New(message, again).WithCause(cause)
	}
	done, err := attempt(ctx)
	if err != nil {
		// Only time ran out: the hold's, or the caller's once another writer had
		// moved the branch.
		_, coded := errors.AsType[codedError](err)
		expired := past(ctx) && !past(caller)
		if (!coded && errors.Is(err, context.DeadlineExceeded) && (n > 1 || expired)) || (expired && hasCode(err, gitlock.CodeLockBusy)) {
			err = contended(err)
		}
		return false, err
	}
	if done {
		return true, nil
	}
	wait := min(retryBase<<(n-1), retryMax)
	wait += rand.N(wait / 2)
	if deadline, ok := ctx.Deadline(); n == branchAttempts || (ok && time.Until(deadline) < wait) {
		return false, contended(nil)
	}
	if err := w.stores.sleep(ctx, wait); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return false, contended(err)
		}
		return false, fmt.Errorf("docstore: waiting to write again: %w", err)
	}
	return false, nil
}

// past reports whether ctx's deadline has passed.
func past(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// submit moves the branch from head to commit, and with a hold ends the lock in
// the same write. It reports whether the write landed. One that cannot be told
// is an UPSTREAM_ERROR about what, with the fix check.
func (w *branchWriter) submit(ctx context.Context, head, commit, what, check string) (bool, error) {
	w.cost.BranchAttempts++
	update := githost.RefUpdate{Name: w.branch, Old: githost.At(head), New: githost.At(commit)}
	lost, cause, err := w.transact(ctx, update)
	switch {
	case err != nil:
		return false, err
	case cause != nil:
		return false, errUnresolved(what, check, cause)
	}
	return !lost, nil
}

// errUnresolved is the error of a write of what that may have landed, with the
// fix check.
func errUnresolved(what, check string, cause error) error {
	return fault.CodeUpstreamError.New(
		fmt.Sprintf("whether %s landed cannot be told, so it may have: %v", what, cause), check).WithCause(cause)
}

// transact reports a lost branch, or why the write is unresolved.
func (w *branchWriter) transact(ctx context.Context, update githost.RefUpdate) (lost bool, unresolved, err error) {
	if w.hold != nil {
		res, err := w.hold.Commit(ctx, gitlock.Write{Branch: &update})
		w.cost.Add(res.Cost)
		if err == nil && res.Outcome == gitlock.Unresolved {
			return false, causeOf(res.Cause), nil
		}
		return res.Outcome == gitlock.BranchLost, nil, err
	}
	res, err := w.host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{update}})
	w.cost.Add(res.Cost)
	if err == nil && res.Outcome == githost.Unresolved {
		return false, causeOf(res.Cause), nil
	}
	return res.Outcome == githost.Lost, nil, err
}

// errNoCause stands in for the cause an unresolved write did not give.
var errNoCause = errors.New("the host did not say")

func causeOf(err error) error {
	if err == nil {
		return errNoCause
	}
	return err
}

// checkHost reports a missing host name, so that a write that cannot take a lock
// is refused before it leaves anything.
func (s *Stores) checkHost() error {
	if s.host == "" {
		return errors.New("docstore: a lock needs the host name in Options")
	}
	return nil
}

// acquire takes the lock of document id. Its LOCKED error names a checkout on
// this machine that holds the lock. A hold returned beside an error is one that
// may have been taken, and is to be released.
func (s *Stores) acquire(ctx context.Context, locks *gitlock.Locks, kind gitlock.Kind, st Store, id, label string, author gitcli.Signature) (*gitlock.Hold, githost.Cost, error) {
	hold, res, err := locks.Acquire(ctx, gitlock.Request{
		ID: id, Kind: kind, Label: label,
		Holder:   gitlock.Holder{Name: author.Name, Host: s.host, PID: s.pid},
		Identity: gitlock.Identity{Name: author.Name, Email: author.Email},
	})
	if err != nil {
		return nil, res.Cost, s.withHolderPath(ctx, locks, st, id, err)
	}
	if res.Outcome != gitlock.Applied {
		return hold, res.Cost, fault.CodeUpstreamError.New(fmt.Sprintf("whether the lock on %s was taken cannot be told: %v", label, res.Cause),
			"run the command again").WithCause(res.Cause)
	}
	return hold, res.Cost, nil
}
