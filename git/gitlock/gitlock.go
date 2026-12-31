// Package gitlock is the lock record protocol over a githost host: a lock is
// the ref refs/locks/<namespace>/<id>, absent when unlocked, pointing at a commit
// whose message holds the holder's metadata. Each acquisition creates a new
// commit, and its id is the fencing token.
//
// A namespace is one user of a repository's locks, such as a document store, and
// Locks reads and writes those of its own alone. Only Count looks past it. A ref
// below refs/locks/ of any other form is not a lock, and is ignored.
//
// A Hold, returned by Acquire or Resume, is the only way to build a fenced
// transaction: the caller's optional branch update and the hold's settle
// update (mine to absent) go to the host as one atomic write, so a holder
// whose lock was force-released or taken over cannot write.
//
// There are two kinds. A checkout lock never expires and is never taken
// over. A command lock carries a limit; any acquire that meets one waits for
// the limit, by the host's clock, then takes the lock over by compare-and-swap.
// There is no renewal.
//
// gitlock reaches git only through githost, reads no git configuration, and
// has no default commit identity.
package gitlock

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/p3bot/x/git/githost"
)

// CommandLimit is the limit written into every command lock: short enough
// that a dead process unblocks its document quickly. A lock keeps the limit
// it was written with, so a change here applies to new locks only.
const CommandLimit = 60 * time.Second

const (
	lockPrefix = "refs/locks/"
	// pollInterval is the longest a waiter sleeps before it reads the lock
	// again, so a command lock released early is taken at once.
	pollInterval = 5 * time.Second
	// lostRetryAfter is the retry-after of a command lock lost before its
	// write landed. Nothing is known of what replaced it, so it is a short
	// fixed wait: the rerun finds a free lock or handles the wait itself.
	lostRetryAfter = time.Second
	// dateResolution is the resolution of a git commit date. A lock's start
	// reads up to this much earlier than its commit was created, so other
	// machines see it expire that much sooner.
	dateResolution = time.Second
)

// Kind is what holds a lock.
type Kind string

// Kinds of lock.
const (
	// KindCheckout is held across many short processes and never expires.
	KindCheckout Kind = "checkout"
	// KindCommand is held by one command, and expires after its limit.
	KindCommand Kind = "command"
)

func (k Kind) valid() bool { return k == KindCheckout || k == KindCommand }

// Config configures Locks.
type Config struct {
	// Host is the git host that holds the locks. Required.
	Host *githost.Host
	// Namespace holds the locks apart from the others of the repository. It is one
	// valid ref name component. Required.
	Namespace string
	// Vocabulary words the fix of each error. The zero value names no command.
	Vocabulary Vocabulary
	// Now is the local clock, read for a command hold's deadline; nil is
	// time.Now. Lock times and expiry use the host's clock, never this one.
	Now func() time.Time
	// Nonce returns a value unique to each lock commit, so two acquisitions
	// by one holder in one second never share a token; nil is crypto/rand.
	Nonce func() string
	// Sleep waits d, or returns the context's error when it ends first; nil
	// waits on a timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Locks is the locks of one namespace of a repository. It is safe for concurrent use
// when its host is.
type Locks struct {
	host *githost.Host
	// prefix is the namespace's part of a ref name, up to the id.
	prefix string
	vocab  Vocabulary
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
	nonce  func() string
	limit  time.Duration
}

// New returns the Locks of cfg.Namespace on cfg.Host.
func New(cfg Config) (*Locks, error) {
	if cfg.Host == nil {
		return nil, errors.New("gitlock: a host is required")
	}
	namespace, err := refName(lockPrefix, "namespace", cfg.Namespace)
	if err != nil {
		return nil, err
	}
	l := &Locks{host: cfg.Host, prefix: namespace + "/", vocab: cfg.Vocabulary, now: cfg.Now, sleep: cfg.Sleep, nonce: cfg.Nonce, limit: CommandLimit}
	if l.now == nil {
		l.now = time.Now
	}
	if l.nonce == nil {
		l.nonce = rand.Text
	}
	if l.sleep == nil {
		l.sleep = sleepTimer
	}
	return l, nil
}

func sleepTimer(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// refName is the ref of lock id. It fails unless id is one valid ref name
// component.
func (l *Locks) refName(id string) (string, error) { return refName(l.prefix, "id", id) }

// refName returns prefix with component, which what names in an error, once
// component is one valid component of a ref name.
func refName(prefix, what, component string) (string, error) {
	if component == "" || strings.Contains(component, "/") {
		return "", fmt.Errorf("gitlock: lock %s %q is not one ref name component", what, component)
	}
	name := prefix + component
	if err := githost.ValidateRefName(name); err != nil {
		return "", fmt.Errorf("gitlock: lock %s %q: %w", what, component, err)
	}
	return name, nil
}

// Outcome is how a write ended, when it ended in a state the caller acts on
// without an error.
type Outcome int

// Outcomes. The zero Outcome is not one.
const (
	// Applied: every update landed, or the hold was already over.
	Applied Outcome = iota + 1
	// BranchLost: another writer moved the branch, so nothing landed and the
	// hold is still held. The caller rebuilds on Branch and retries.
	BranchLost
	// Unresolved: whether the write landed cannot be told. Nothing may be
	// assumed; the hold is kept so it can be released.
	Unresolved
)

func (o Outcome) String() string {
	switch o {
	case Applied:
		return "applied"
	case BranchLost:
		return "branch lost"
	case Unresolved:
		return "unresolved"
	}
	return fmt.Sprintf("Outcome(%d)", int(o))
}

// Result is a write of gitlock. When the write fails with an error, only
// Cost is set: the cost of the host writes made, returned beside the error.
type Result struct {
	Outcome Outcome
	// Cost is summed over the host writes of the call, with the lock wait.
	Cost githost.Cost
	// Token is the fencing token the write concerned: the new lock's for an
	// acquire or takeover, the hold's for a fenced transaction, the deleted
	// lock's for a force-release.
	Token string
	// Written is the id of the commit a fenced transaction sent, when it
	// applied and sent one.
	Written string
	// Branch is the branch as the host holds it after a BranchLost.
	Branch githost.RefValue
	// Released is the lock a force-release ended; nil when the lock was
	// already absent, and for every other write.
	Released *Info
	// Cause is why an Unresolved write is unknown.
	Cause error
}
