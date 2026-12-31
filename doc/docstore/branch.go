package docstore

import (
	"cmp"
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
// branch between the head it built on and its write. One writer lands in each
// round, so the attempts bound how many can write at once. retryMax is longer
// than an attempt on a hosted store, about 5 s, so that the losers of a round
// do not all meet again in the next.
const (
	branchAttempts = 16
	retryBase      = 50 * time.Millisecond
	retryMax       = 8 * time.Second
)

// branchWriter writes commits to a store's content branch.
type branchWriter struct {
	stores *Stores
	// rd notes what the write finds of the store's repository, or is nil.
	rd    *reading
	st    Store
	host  *githost.Host
	locks *gitlock.Locks
	// branch is the branch on the host as the last head read it, as
	// refs/heads/<name>.
	branch string
	reg    registry
	// author is the commit identity once signature has read it.
	author gitcli.Signature
	// hold is the lock that the write ends, or nil.
	hold *gitlock.Hold
	// cost is where every request is counted.
	cost *githost.Cost
	// unsettled is why the clone was not brought up to a write that landed. The
	// write stands whatever it holds.
	unsettled error
}

func (s *Stores) newBranchWriter(ctx context.Context, rd *reading, reg registry, st Store, cost *githost.Cost) (*branchWriter, error) {
	w := &branchWriter{stores: s, rd: rd, st: st, reg: reg, cost: cost}
	var err error
	if w.host, w.locks, err = s.hostOf(ctx, rd, st); err != nil {
		return nil, err
	}
	return w, nil
}

// signature returns the commit identity, read on first use, so that a write
// that is refused or has nothing to change needs none.
func (w *branchWriter) signature(ctx context.Context) (gitcli.Signature, error) {
	if w.author == (gitcli.Signature{}) {
		author, err := w.stores.identity(ctx, w.reg, w.st)
		if err != nil {
			return gitcli.Signature{}, err
		}
		w.author = author
	}
	return w.author, nil
}

// commit writes a commit of changes on head, with the store's commit prefix on
// message. No ref names it yet.
func (w *branchWriter) commit(ctx context.Context, head string, changes []change, message string) (string, error) {
	author, err := w.signature(ctx)
	if err != nil {
		return "", err
	}
	return w.stores.commit(ctx, w.st, head, changes, w.stores.settings.CommitPrefix+message, author)
}

// head brings the head of the branch on the host into the clone, and returns it.
// The next submit writes to that branch.
func (w *branchWriter) head(ctx context.Context) (string, error) {
	at, err := w.stores.bringHead(ctx, w.rd, w.st)
	if err != nil {
		return "", err
	}
	w.branch = at.ref
	return at.head, nil
}

// loop runs attempt until it reports that it is done, waiting a random time after
// each, up to a limit that grows. An attempt that took the lock is run again at once, as it lost nothing.
// Each attempt runs within the deadline of the hold, if it has one. again is the
// fix of a write that other writers kept from landing.
func (w *branchWriter) loop(ctx context.Context, again string, attempt func(context.Context) (done bool, err error)) error {
	for n := 1; ; {
		unlocked := w.hold == nil
		if done, err := w.try(ctx, n, again, attempt); done || err != nil {
			return err
		}
		if !unlocked || w.hold == nil {
			n++
		}
	}
}

func (w *branchWriter) try(caller context.Context, n int, again string, attempt func(context.Context) (bool, error)) (bool, error) {
	ctx, unlocked := caller, w.hold == nil
	if !unlocked {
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
	// Nothing landed, and the same write can once the host allows it.
	if hasCode(err, fault.CodeUpstreamRejected) && fault.Payload(err).Fix == "" {
		err = withFix(err, "ask the user to change what on the host refuses the write, such as a branch rule; then "+again)
	}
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
	if done || (unlocked && w.hold != nil) {
		return done, nil
	}
	wait := rand.N(min(retryBase<<(n-1), retryMax))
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
// the same write. It reports whether the write landed, and the id the host
// stored commit under, which is commit unless the host rewrote it. One that
// cannot be told is an UPSTREAM_ERROR about what, with the fix check.
//
// A hosted store's commit is sent from its clone, and the clone's branch then
// follows a write that landed, or records one that may have.
func (w *branchWriter) submit(ctx context.Context, head, commit, what, check string) (landed bool, stored string, err error) {
	w.cost.BranchAttempts++
	update := githost.RefUpdate{Name: w.branch, Old: githost.At(head), New: githost.At(commit)}
	var send *githost.Send
	if w.st.hosted() {
		send = &githost.Send{From: w.stores.layout.repoDir(w.st.repoKey), Commit: commit}
	}
	lost, written, cause, err := w.transact(ctx, update, send)
	switch {
	case err != nil:
		return false, "", err
	case cause != nil:
		err = errUnresolved(what, check, cause)
		return false, "", join(err, w.settle(ctx, hostedWrite{from: head, commit: commit, unresolved: true}))
	case lost:
		return false, "", nil
	}
	stored = cmp.Or(written, commit)
	w.unsettled = w.settle(ctx, hostedWrite{from: head, commit: commit, stored: stored})
	return true, stored, nil
}

// settle brings a hosted store's clone up to a write that landed or may have.
func (w *branchWriter) settle(ctx context.Context, write hostedWrite) error {
	if !w.st.hosted() {
		return nil
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	return w.stores.settleWrite(ctx, w.st, write)
}

// errUnresolved is the error of a write of what that may have landed, with the
// fix check.
func errUnresolved(what, check string, cause error) error {
	return fault.CodeUpstreamError.New(
		fmt.Sprintf("whether %s landed cannot be told, so it may have: %v", what, cause), check).WithCause(cause)
}

// transact reports a lost branch, or why the write is unresolved, and the id
// the host stored a sent commit under.
func (w *branchWriter) transact(ctx context.Context, update githost.RefUpdate, send *githost.Send) (lost bool, written string, unresolved, err error) {
	if w.hold != nil {
		res, err := w.hold.Commit(ctx, gitlock.Write{Branch: &update, Send: send})
		w.cost.Add(res.Cost)
		if err == nil && res.Outcome == gitlock.Unresolved {
			return false, "", causeOf(res.Cause), nil
		}
		return res.Outcome == gitlock.BranchLost, res.Written, nil, hostFailure(w.st, err)
	}
	res, err := w.host.Transact(ctx, githost.Transaction{Send: send, Updates: []githost.RefUpdate{update}})
	w.cost.Add(res.Cost)
	if err == nil && res.Outcome == githost.Unresolved {
		return false, "", causeOf(res.Cause), nil
	}
	return res.Outcome == githost.Lost, res.Written, nil, hostFailure(w.st, err)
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
		return nil, res.Cost, s.withHolderPath(ctx, locks, st, id, hostFailure(st, err))
	}
	if res.Outcome != gitlock.Applied {
		return hold, res.Cost, fault.CodeUpstreamError.New(fmt.Sprintf("whether the lock on %s was taken cannot be told: %v", label, res.Cause),
			"run the command again").WithCause(res.Cause)
	}
	return hold, res.Cost, nil
}
