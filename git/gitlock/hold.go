package gitlock

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/p3bot/x/git/githost"
)

// Hold is a lock this caller holds. Acquire and Resume return it, and it is
// the only way to build a fenced transaction. A Hold is read-only after it
// is returned and safe for concurrent use.
type Hold struct {
	locks    *Locks
	id       string
	ref      string
	kind     Kind
	label    string
	token    string
	deadline time.Time
}

// ID returns the lock id.
func (h *Hold) ID() string { return h.id }

// Kind returns the kind of the lock.
func (h *Hold) Kind() Kind { return h.kind }

// Token returns the fencing token: the id of the lock commit.
func (h *Hold) Token() string { return h.token }

// Label returns the target label the hold's errors name.
func (h *Hold) Label() string { return h.label }

// Deadline returns when a command hold's work must stop, and false for a
// checkout hold, which has none. It is the local clock read just before the
// lock commit was created, plus the limit, less githost.RequestTimeout and the
// one-second resolution of a commit date, so no request started before it
// lands after another machine can take the lock over.
func (h *Hold) Deadline() (time.Time, bool) { return h.deadline, !h.deadline.IsZero() }

// Context returns ctx bounded by the time left before the hold's deadline, when
// it has one. The caller runs every wait and request made under the hold on it.
// The returned cancel must be called.
func (h *Hold) Context(ctx context.Context) (context.Context, context.CancelFunc) {
	if h.deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	// The deadline is on the Locks clock, which need not be the context's.
	return context.WithTimeout(ctx, h.deadline.Sub(h.locks.now()))
}

func (h *Hold) expired() bool {
	return !h.deadline.IsZero() && !h.locks.now().Before(h.deadline)
}

// Resume returns the checkout hold of lock id recorded with its fencing
// token, so a checkout held across short processes keeps its lock. It makes
// no request: a lock that is no longer the hold's is found by the hold's
// next write, as FENCED. label is as in Request.
func (l *Locks) Resume(id, token, label string) (*Hold, error) {
	ref, err := l.refName(id)
	if err != nil {
		return nil, err
	}
	if err := githost.ValidateObjectID(token); err != nil {
		return nil, fmt.Errorf("gitlock: resume token: %w", err)
	}
	return &Hold{locks: l, id: id, ref: ref, kind: KindCheckout, label: labelOr(label, id), token: token}, nil
}

func labelOr(label, id string) string {
	if label != "" {
		return label
	}
	return id
}

// Write is what a fenced transaction writes beside its settle update.
type Write struct {
	// Branch is the caller's ref update. Nil writes nothing but the settle.
	Branch *githost.RefUpdate
	// Send is a commit to transfer with the transaction, as githost.Send
	// documents. It needs a Branch.
	Send *githost.Send
}

// Commit submits Write and the hold's settle update (the lock from this
// hold's token to absent) as one atomic host transaction.
//
// A write that applies ends the hold. A lost branch leaves it held: the
// caller rebuilds on Result.Branch and calls Commit again. An unresolved
// write returns the result and keeps the hold, which can still be released.
//
// A lost lock is the error FENCED for a checkout hold, whose fix covers an
// edit an interrupted write already saved. For a command hold it is LOCK_BUSY
// only when nothing was written. When the branch moved as well, the write may
// have landed before another writer built on it, so it is Unresolved: a rerun
// could write twice.
//
// A command hold's deadline bounds the call: past it, nothing is requested.
func (h *Hold) Commit(ctx context.Context, w Write) (Result, error) {
	switch {
	case w.Send != nil && w.Branch == nil:
		return Result{}, errors.New("gitlock: a commit to send needs a branch update")
	case w.Branch != nil && w.Branch.Name == h.ref:
		return Result{}, fmt.Errorf("gitlock: the branch update names the lock ref %s", h.ref)
	case h.expired():
		return Result{}, h.lost("its deadline passed before the write started")
	}
	ctx, cancel := h.Context(ctx)
	defer cancel()
	settle := githost.RefUpdate{Name: h.ref, Old: githost.At(h.token), New: githost.Absent()}
	updates := []githost.RefUpdate{settle}
	if w.Branch != nil {
		updates = []githost.RefUpdate{*w.Branch, settle}
	}
	res, err := h.locks.host.Transact(ctx, githost.Transaction{Send: w.Send, Updates: updates})
	if err != nil {
		if h.expired() && errors.Is(err, context.DeadlineExceeded) {
			err = h.lost("its deadline passed before the write started")
		}
		return Result{Cost: res.Cost}, err
	}
	out := Result{Outcome: Applied, Cost: res.Cost, Token: h.token}
	switch res.Outcome {
	case githost.Applied:
		// A release of a lock already absent ends here too: githost reports a
		// lone delete read back absent as applied.
		out.Written = res.Written
	case githost.Unresolved:
		out.Outcome, out.Cause = Unresolved, res.Cause
	case githost.Lost:
		lock := res.Refs[len(res.Refs)-1]
		// With the lock lost, only a branch still at its old value proves that
		// nothing landed.
		mayHaveLanded := w.Branch != nil && res.Refs[0].Outcome != githost.RefUnchanged
		switch {
		case lock.Outcome != githost.RefLost:
			out.Outcome, out.Branch = BranchLost, res.Refs[0].Observed
		case h.kind == KindCommand && mayHaveLanded:
			out.Outcome = Unresolved
			out.Cause = fmt.Errorf("gitlock: the command lock on %s is gone and %s moved, so whether the write landed cannot be told", h.label, w.Branch.Name)
		case lock.Observed.IsAbsent():
			return Result{Cost: res.Cost}, h.lost("it was released")
		default:
			return Result{Cost: res.Cost}, h.lost("it was replaced")
		}
	}
	return out, nil
}

// Release ends the hold with nothing to write: a fenced transaction with no
// branch update. It reports Applied when the lock is already absent, which
// is also what releasing the hold of an unresolved acquire finds when that
// write never landed.
func (h *Hold) Release(ctx context.Context) (Result, error) {
	return h.Commit(ctx, Write{})
}

// Verify reads the lock from the host and fails with FENCED for a checkout
// hold, or LOCK_BUSY for a command hold, when it is no longer the hold's. It
// proves nothing about a later write, which settles the lock itself.
func (h *Hold) Verify(ctx context.Context) error {
	cur, held, err := h.locks.Read(ctx, h.id)
	switch {
	case err != nil:
		return err
	case !held:
		return h.lost("it was released")
	case cur.Token != h.token:
		return h.lost("it was replaced")
	}
	return nil
}
