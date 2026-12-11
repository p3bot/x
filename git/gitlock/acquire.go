package gitlock

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/p3bot/x/clikit/duration"
	"github.com/p3bot/x/git/githost"
)

// Holder is the metadata a lock records about its holder, supplied by the
// caller. PID is diagnostic only: the process that took a checkout lock has
// usually exited.
type Holder struct {
	Name string
	Host string
	PID  int
}

// Identity is the name and email of the lock commit's author, and, since the
// host dates the commit, its committer. gitlock has no default.
type Identity struct {
	Name  string
	Email string
}

// Request is the lock to acquire.
type Request struct {
	// ID is the lock id: one valid ref name component.
	ID       string
	Kind     Kind
	Holder   Holder
	Identity Identity
	// Label names the target in errors and fixes, such as a document
	// address. Empty is the ID.
	Label string
}

func (r Request) validate() (string, error) {
	ref, err := refName(r.ID)
	switch {
	case err != nil:
		return "", err
	case !r.Kind.valid():
		return "", fmt.Errorf("gitlock: lock kind %q is not %s or %s", r.Kind, KindCheckout, KindCommand)
	case r.Holder.Name == "" || r.Holder.Host == "" || r.Holder.PID < 0:
		return "", errors.New("gitlock: a lock needs a holder name, a host, and a non-negative pid")
	}
	if err := (githost.Signature{Name: r.Identity.Name, Email: r.Identity.Email}).Validate(); err != nil {
		return "", fmt.Errorf("gitlock: commit identity %w", err)
	}
	return ref, nil
}

// Acquire takes lock r.ID, taking over an expired command lock when it meets
// one, and returns the hold.
//
// A checkout lock, or a command lock with no limit, that is held fails with
// LOCKED. A command lock with a limit is waited for within that limit, by the
// host's clock, then taken over by compare-and-swap; a wait that cannot end
// before ctx's deadline fails at once with LOCK_BUSY and the remaining time
// as retry-after. A compare-and-swap that loses to another writer reads the
// lock again and applies these rules to it.
//
// An Unresolved result comes with the hold, whose Release works whether or
// not the write landed.
func (l *Locks) Acquire(ctx context.Context, req Request) (*Hold, Result, error) {
	ref, err := req.validate()
	if err != nil {
		return nil, Result{}, err
	}
	label := labelOr(req.Label, req.ID)
	var cost githost.Cost
	fail := func(err error) (*Hold, Result, error) { return nil, Result{Cost: cost}, err }
	for {
		cur, hostNow, held, err := l.readRef(ctx, req.ID, ref)
		if err != nil {
			return fail(err)
		}
		old := githost.Absent()
		if held {
			if cur.Kind != KindCommand || cur.Limit == 0 {
				return fail(l.locked(cur, label))
			}
			if !cur.Expired() {
				slept, err := l.wait(ctx, cur, hostNow, label)
				if err != nil {
					return fail(err)
				}
				cost.LockWait += slept
				continue
			}
			old = githost.At(cur.Token)
		}
		h, res, err := l.write(ctx, req, ref, label, old)
		cost.Add(res.Cost)
		switch {
		case err != nil:
			return fail(err)
		case res.Outcome == githost.Lost:
			continue
		}
		out := Result{Outcome: Applied, Cost: cost, Token: h.token}
		if res.Outcome == githost.Unresolved {
			out.Outcome, out.Cause = Unresolved, res.Cause
		}
		return h, out, nil
	}
}

// write creates a lock commit and moves the lock ref from old to it.
func (l *Locks) write(ctx context.Context, req Request, ref, label string, old githost.RefValue) (*Hold, githost.Result, error) {
	m := message{V: messageVersion, Kind: req.Kind, Holder: req.Holder.Name, Host: req.Holder.Host, PID: req.Holder.PID, Nonce: l.nonce()}
	if req.Kind == KindCommand {
		m.Limit = duration.Format(l.limit)
	}
	text, err := encode(m)
	if err != nil {
		return nil, githost.Result{}, err
	}
	started := l.now()
	commit, cost, err := l.host.CreateCommit(ctx, githost.CommitSpec{
		Message: text,
		Author:  githost.Signature{Name: req.Identity.Name, Email: req.Identity.Email},
	})
	if err != nil {
		return nil, githost.Result{Cost: cost}, err
	}
	res, err := l.host.Transact(ctx, githost.Transaction{
		Updates: []githost.RefUpdate{{Name: ref, Old: old, New: githost.At(commit)}},
	})
	res.Cost.Add(cost)
	if err != nil {
		return nil, res, err
	}
	h := &Hold{locks: l, id: req.ID, kind: req.Kind, label: label, token: commit}
	if req.Kind == KindCommand {
		h.deadline = started.Add(l.limit - githost.RequestTimeout - dateResolution)
	}
	return h, res, nil
}

// wait sleeps while a live command lock runs toward its limit, and returns
// how long it slept. It never starts a sleep that would outlive ctx's
// deadline, and never waits for a lock with more than the command limit left,
// whatever limit or start that lock recorded. The time left is counted from
// the lock's start rather than its Age, which hides a start still to come.
func (l *Locks) wait(ctx context.Context, cur Info, hostNow time.Time, label string) (time.Duration, error) {
	remaining := cur.Start.Add(cur.Limit).Sub(hostNow)
	if remaining > l.limit {
		return 0, waitBusy(label, remaining)
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < remaining {
		return 0, waitBusy(label, remaining)
	}
	d := min(remaining, pollInterval)
	if err := l.sleep(ctx, d); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, waitBusy(label, remaining)
		}
		return 0, fmt.Errorf("gitlock: waiting for lock %s: %w", cur.ID, err)
	}
	return d, nil
}
