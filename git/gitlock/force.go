package gitlock

import (
	"context"
	"fmt"

	"github.com/p3bot/x/git/githost"
)

// ForceRelease ends lock id by compare-and-swap from token, the token the
// caller last read, and reports the lock it released in Result.Released. The
// old holder's next write is fenced.
//
// A lock that is already absent counts as released, with Released nil. A
// lock that changed hands since token was read stays in place, and the call
// fails with LOCKED naming its holder so the user can decide again. label is
// as in Request.
//
// An Unresolved result carries the token the call tried to delete.
func (l *Locks) ForceRelease(ctx context.Context, id, token, label string) (Result, error) {
	ref, err := l.refName(id)
	if err != nil {
		return Result{}, err
	}
	if err := githost.ValidateObjectID(token); err != nil {
		return Result{}, fmt.Errorf("gitlock: force-release token: %w", err)
	}
	label = labelOr(label, id)
	cur, _, held, err := l.readRef(ctx, id, ref)
	switch {
	case err != nil:
		return Result{}, err
	case !held:
		return Result{Outcome: Applied, Token: token}, nil
	case cur.Token != token:
		return Result{}, l.locked(cur, label)
	}
	res, err := l.host.Transact(ctx, githost.Transaction{
		Updates: []githost.RefUpdate{{Name: ref, Old: githost.At(token), New: githost.Absent()}},
	})
	if err != nil {
		return Result{Cost: res.Cost}, err
	}
	out := Result{Outcome: Applied, Cost: res.Cost, Token: token}
	switch res.Outcome {
	case githost.Applied:
		out.Released = &cur
	case githost.Unresolved:
		out.Outcome, out.Cause = Unresolved, res.Cause
	case githost.Lost:
		now, _, held, err := l.readRef(ctx, id, ref)
		switch {
		case err != nil:
			return Result{Cost: res.Cost}, err
		case held:
			return Result{Cost: res.Cost}, l.locked(now, label)
		}
	}
	return out, nil
}
