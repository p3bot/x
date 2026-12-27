// Package githost treats a store's git repository as an atomic
// compare-and-swap ref store with object transport and read-back.
//
// A Driver is what each host implements: one attempt per call, reporting a
// raw failure as ambiguous, refused, rate limited, or not sent. Host wraps any driver
// and owns what every host shares: the per-ref read-back that resolves a
// failed or ambiguous write, the transient retry loop, and the cost record.
// Callers use Host, never a driver directly.
//
// Three drivers ship here: Memory, an in-memory host with injectable faults,
// Local, a bare repository on this machine driven through gitcli, and
// GitHub, the REST and GraphQL API of github.com.
package githost

import (
	"context"
	"errors"
	"time"

	"github.com/p3bot/x/git/gitcli"
)

// RequestTimeout bounds each host request a driver makes that can move a ref,
// and each read, on the call's context. A caller holding a deadline-bound
// lock subtracts it from the deadline, so no request started before the
// deadline lands after it.
//
// An object upload moves no ref, so a driver may allow it longer: one second
// more for each 256 KiB of its body, still within the call's context. The
// ref update starts only after the uploads finish.
const RequestTimeout = 10 * time.Second

// Driver is one git host. Each method makes one attempt and never retries.
//
// A method that writes returns the Usage it spent, on success and on
// failure. Its failure is a *RefusedError (final, nothing written), a
// *RateLimitedError (nothing written), a *NotSentError (no request that can
// move a ref was sent), or any other error, which is ambiguous: the write may
// or may not have landed. Every request a driver
// makes is bounded by RequestTimeout, or for an object upload by that plus
// one second for each 256 KiB of its body, and is reported to the driver's
// Trace. PushFirstContent, Clone, FetchCommits, and FetchObjects may move a
// whole history, so ctx alone bounds them.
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
	// ReadBlob reads the file at a slash-separated path in a commit's tree.
	// It reports false when the commit or the path does not exist. Only a
	// regular file's content is defined: for a symlink a host may answer the
	// link's own text or the content of the file it names.
	ReadBlob(ctx context.Context, commit, path string) ([]byte, bool, error)
	// RepoInfo reads the repository's id, its current address, its default
	// branch, and its visibility.
	RepoInfo(ctx context.Context) (RepoInfo, error)
	// PushRule reads whether the host's rules let this token push directly to
	// the branch ref, a full name under refs/heads/. It writes nothing.
	PushRule(ctx context.Context, ref string) (PushRule, error)
	// Clock returns the host's clock.
	Clock(ctx context.Context) (time.Time, error)
	// CreateCommit writes a commit on the host, without referencing it,
	// and returns its id.
	CreateCommit(ctx context.Context, spec CommitSpec) (string, Usage, error)
	// Transact sends tx.Send, if set, then applies every update or none.
	// It returns the id of the sent commit as the host holds it, or "" when
	// tx sends none. A host that stores the commit under another id applies
	// every update whose new value is the sent id at the returned id, and
	// returns that id on an ambiguous failure too. A failure before the host
	// answered with the commit returns "". A failure before the ref update
	// was sent is a *NotSentError, unless the host refused or rate limited
	// the request.
	Transact(ctx context.Context, tx Transaction) (string, Usage, error)
	// PushFirstContent pushes a history with a lease on its branch.
	PushFirstContent(ctx context.Context, push FirstPush) (Usage, error)
	// ProbeWrite writes one unreferenced blob.
	ProbeWrite(ctx context.Context) (Usage, error)
	// Clone makes a blobless bare clone of the default branch in the empty
	// directory dir, as Host.Clone says. It may leave files there on failure.
	Clone(ctx context.Context, dir string) error
	// FetchCommits fetches commits by id into the clone at dir in one git
	// run, with no blobs. It moves no ref.
	FetchCommits(ctx context.Context, dir string, ids []string) error
	// FetchObjects is FetchCommits for objects of any kind, blobs included.
	FetchObjects(ctx context.Context, dir string, ids []string) error
}

// Usage is the host requests and host writes one driver call made. A write
// counts when the host accepted it for processing, whether or not it
// applied; a refused or rate-limited request is not a write.
type Usage struct {
	Requests int
	Writes   int
}

// writes is the host writes a write request made: none when it was refused
// or rate limited, else one, whether or not it applied.
func writes(err error) int {
	if _, refused := errors.AsType[*RefusedError](err); refused {
		return 0
	}
	if _, limited := errors.AsType[*RateLimitedError](err); limited {
		return 0
	}
	return 1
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
	// Status is the HTTP status of the reply to an API request, or 0 when no
	// reply came and for anything else, such as a git invocation. GraphQL
	// answers most failures, a rate limit included, with 200.
	Status int
	// Git is set for a git invocation, with its credentials redacted.
	Git *GitInvocation
}

// Trace receives an Event after each host request, from the goroutine that
// made it. A driver may make requests concurrently, so a Trace must be safe
// for concurrent use. A nil Trace is silent.
type Trace func(Event)

// Git returns tr as a gitcli trace hook, which is nil for a nil Trace.
func (tr Trace) Git() func(gitcli.Event) {
	if tr == nil {
		return nil
	}
	return func(e gitcli.Event) {
		tr(Event{Name: "git " + e.Args[0], Start: e.Start, Duration: e.Duration, Git: &e})
	}
}

func (tr Trace) emit(e Event) {
	if tr != nil {
		tr(e)
	}
}
