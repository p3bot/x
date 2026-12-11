// Package githost treats a store's git repository as an atomic
// compare-and-swap ref store with object transport and read-back.
//
// A Driver is what each host implements: one attempt per call, reporting a
// raw failure as ambiguous, refused, or rate limited. Host wraps any driver
// and owns what every host shares: the per-ref read-back that resolves a
// failed or ambiguous write, the transient retry loop, and the cost record.
// Callers use Host, never a driver directly.
//
// Two drivers ship here: Memory, an in-memory host with injectable faults,
// and Local, a bare repository on this machine driven through gitcli.
package githost

import (
	"context"
	"time"
)

// RequestTimeout bounds each host request a driver makes, on the call's
// context. A caller holding a deadline-bound lock subtracts it from the
// deadline, so no request started before the deadline lands after it.
const RequestTimeout = 10 * time.Second

// Driver is one git host. Each method makes one attempt and never retries.
//
// A method that writes returns the Usage it spent, on success and on
// failure. Its failure is a *RefusedError (final, nothing written), a
// *RateLimitedError (nothing written), or any other error, which is
// ambiguous: the write may or may not have landed. Every request a driver
// makes is bounded by RequestTimeout, except PushFirstContent, and is
// reported to the driver's Trace.
//
// Inputs reach a driver through Host, which validates them first.
type Driver interface {
	// ReadRefs reads the named refs from the host, never from a clone. The
	// map holds every name, absent ones as Absent.
	ReadRefs(ctx context.Context, names []string) (map[string]RefValue, Usage, error)
	// ListRefs reads every ref under prefix, which ends in "/", sorted by
	// name.
	ListRefs(ctx context.Context, prefix string) ([]Ref, error)
	// ReadRefCommit reads the commit the named ref points at. It reports
	// false when the ref is absent.
	ReadRefCommit(ctx context.Context, name string) (Commit, bool, error)
	// ReadBlob reads the blob at a slash-separated path in a commit's tree.
	// It reports false when the commit or the path does not exist.
	ReadBlob(ctx context.Context, commit, path string) ([]byte, bool, error)
	// RepoInfo reads the default branch and the visibility.
	RepoInfo(ctx context.Context) (RepoInfo, error)
	// Clock returns the host's clock.
	Clock(ctx context.Context) (time.Time, error)
	// CreateCommit writes a commit on the host, without referencing it,
	// and returns its id.
	CreateCommit(ctx context.Context, spec CommitSpec) (string, Usage, error)
	// Transact sends tx.Send, if set, then applies every update or none.
	// On success it returns the id of the sent commit as the host holds it,
	// or "" when tx sends none.
	Transact(ctx context.Context, tx Transaction) (string, Usage, error)
	// PushFirstContent pushes a history with a lease on its branch.
	PushFirstContent(ctx context.Context, push FirstPush) (Usage, error)
	// ProbeWrite writes one unreferenced blob.
	ProbeWrite(ctx context.Context) (Usage, error)
	// Remote returns the coordinates and git environment a clone or fetch
	// of the repository uses.
	Remote() (Remote, error)
}

// Usage is the host requests and host writes one driver call made. A write
// counts when the host accepted it for processing, whether or not it
// applied; a refused or rate-limited request is not a write.
type Usage struct {
	Requests int
	Writes   int
}

// Cost is the cost record of a write. Host fills TransportRetries,
// HostRequests, and HostWrites; callers aggregate the rest with Add.
type Cost struct {
	BranchAttempts   int
	TransportRetries int
	HostRequests     int
	HostWrites       int
	LockWait         time.Duration
}

// Add adds o's counters to c.
func (c *Cost) Add(o Cost) {
	c.BranchAttempts += o.BranchAttempts
	c.TransportRetries += o.TransportRetries
	c.HostRequests += o.HostRequests
	c.HostWrites += o.HostWrites
	c.LockWait += o.LockWait
}

func (c *Cost) addUsage(u Usage) {
	c.HostRequests += u.Requests
	c.HostWrites += u.Writes
}

// Event is one host request, as a Trace receives it: a git invocation or a
// host call.
type Event struct {
	// Name says what was asked, such as "git update-ref" or "memory transact".
	Name     string
	Start    time.Time
	Duration time.Duration
	// Git is set for a git invocation, with its credentials redacted.
	Git *GitInvocation
}

// Trace receives an Event after each host request, from the goroutine that
// made it. A nil Trace is silent.
type Trace func(Event)

func (tr Trace) emit(e Event) {
	if tr != nil {
		tr(e)
	}
}
