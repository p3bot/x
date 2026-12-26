package gitlock

import (
	"fmt"
	"time"

	"github.com/p3bot/x/clikit/duration"
	"github.com/p3bot/x/clikit/fault"
)

// Domain codes raised by gitlock.
var (
	// CodeLocked: another checkout, or a command lock that never expires,
	// holds the lock. Retrying never helps until its holder or the user acts.
	CodeLocked = fault.MustDomain("LOCKED", fault.ExitConflict)
	// CodeLockBusy: a command lock is still within its limit, or a command
	// hold lost its lock before its write landed. Nothing was written, and a
	// rerun is the remedy. A lost lock whose write may have landed is an
	// Unresolved result instead.
	CodeLockBusy = fault.MustDomain("LOCK_BUSY", fault.ExitTransient)
	// CodeFenced: a checkout hold's lock was released or replaced, so its
	// write was refused.
	CodeFenced = fault.MustDomain("FENCED", fault.ExitConflict)
)

func (l *Locks) locked(info Info, label string) *fault.Error {
	holder, host := info.Holder, info.Host
	var message string
	switch {
	case info.Problem != "":
		holder, host = "unknown", "unknown"
		message = fmt.Sprintf("%s is locked by a lock gitlock cannot read: %s", label, info.Problem)
	default:
		message = fmt.Sprintf("%s is locked by another %s", label, info.Kind)
	}
	return CodeLocked.New(message, l.vocab.lockedFix(label)).WithDetails(
		[2]string{"holder", holder},
		[2]string{"host", host},
		[2]string{"started", info.Start.Local().Format(time.RFC3339)},
		[2]string{"age", duration.Format(info.Age)},
	)
}

func waitBusy(label string, remaining time.Duration) *fault.Error {
	return CodeLockBusy.New(
		fmt.Sprintf("%s is locked by a command that has not finished", label),
		"Run the command again after the wait",
	).WithRetryAfter(duration.Format(remaining))
}

// lost is the error of a hold whose lock is no longer its own: FENCED for a
// checkout lock, LOCK_BUSY for a command lock, which wrote nothing.
func (h *Hold) lost(why string) *fault.Error {
	if h.kind == KindCheckout {
		return CodeFenced.New(
			fmt.Sprintf("the lock on %s is no longer held by this checkout: %s", h.label, why),
			h.locks.vocab.fencedFix(h.label))
	}
	return CodeLockBusy.New(
		fmt.Sprintf("the command lock on %s was lost before the write landed, so nothing was written: %s", h.label, why),
		"Run the command again",
	).WithRetryAfter(duration.Format(lostRetryAfter))
}
