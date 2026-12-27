package githost

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/duration"
	"github.com/p3bot/x/clikit/fault"
)

// Retry policy of Host.
const (
	maxAttempts = 4
	backoffBase = 250 * time.Millisecond
	// maxUndeadlinedWait is the longest wait a call with no context deadline
	// sleeps through; a longer one returns at once.
	maxUndeadlinedWait = 60 * time.Second
)

// Host is a git host behind a Driver. It validates every input, resolves a
// failed or ambiguous write by reading its refs back, retries transient
// failures, and keeps the cost record. It is safe for concurrent use when
// its driver is.
//
// A ref write that returns an error moved no ref: the error is the driver's
// typed refusal, RATE_LIMITED or UPSTREAM_ERROR with a retry-after, the
// context's error, a failure of the repository a commit is sent from, or an
// invalid input. A ref write that may have landed
// returns a Result instead.
//
// Every other call fails with one of those errors, or with a coded error of
// the driver's own. CreateCommit and ProbeWrite write only unreferenced
// objects, and may have left one behind when they fail.
type Host struct {
	driver  Driver
	backoff func(retry int) time.Duration
	onWait  func(RateLimitWait)
}

// RateLimitWait is a wait that the host's rate limit asked for.
type RateLimitWait struct {
	// Op is the operation that waits, such as "transaction".
	Op string
	// Duration is how long the wait is.
	Duration time.Duration
}

// Option changes how New builds a Host.
type Option func(*Host)

// OnRateLimitWait has report called as each wait for a rate limit starts, from
// the goroutine that then sleeps, so report must return promptly, and be safe
// for concurrent use when the Host is used so. A limit that ends the call at
// once is the error RATE_LIMITED, and is not reported. A nil report is silent.
func OnRateLimitWait(report func(RateLimitWait)) Option {
	return func(h *Host) { h.onWait = report }
}

// New returns a Host over d.
func New(d Driver, opts ...Option) *Host {
	h := &Host{driver: d, backoff: jitteredBackoff}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// reporter returns the start hook of a rate-limit wait of op, for pause.
func (h *Host) reporter(op string) func(time.Duration) {
	return func(wait time.Duration) {
		if h.onWait != nil {
			h.onWait(RateLimitWait{Op: op, Duration: wait})
		}
	}
}

// jitteredBackoff is the wait before retry n, counted from 1: exponential
// from backoffBase, plus up to half again at random.
func jitteredBackoff(retry int) time.Duration {
	base := backoffBase << (retry - 1)
	return base + rand.N(base/2)
}

// ReadRefs reads the named refs from the host. The map holds every name,
// absent ones as Absent.
func (h *Host) ReadRefs(ctx context.Context, names ...string) (map[string]RefValue, error) {
	if len(names) == 0 {
		return map[string]RefValue{}, nil
	}
	for _, n := range names {
		if err := validateRefName(n); err != nil {
			return nil, err
		}
	}
	return retryRead(ctx, h, "read refs", func() (map[string]RefValue, Usage, error) {
		got, usage, err := h.driver.ReadRefs(ctx, names)
		if err != nil {
			return nil, usage, err
		}
		for _, n := range names {
			if err := got[n].validate(); err != nil {
				return nil, usage, fmt.Errorf("driver answered ref %s: %w", n, err)
			}
		}
		return got, usage, nil
	})
}

// ListRefs reads every ref under prefix, which ends in "/", sorted by name.
func (h *Host) ListRefs(ctx context.Context, prefix string) ([]Ref, error) {
	if err := validateRefPrefix(prefix); err != nil {
		return nil, err
	}
	return retryRead(ctx, h, "list refs", func() ([]Ref, Usage, error) {
		refs, err := h.driver.ListRefs(ctx, prefix)
		return refs, Usage{}, err
	})
}

// ReadRefCommit reads the commit the named ref points at, with its message
// and dates. It reports false when the ref is absent.
func (h *Host) ReadRefCommit(ctx context.Context, name string) (Commit, bool, error) {
	if err := validateRefName(name); err != nil {
		return Commit{}, false, err
	}
	type found struct {
		c  Commit
		ok bool
	}
	f, err := retryRead(ctx, h, "read ref commit", func() (found, Usage, error) {
		c, ok, err := h.driver.ReadRefCommit(ctx, name)
		return found{c, ok}, Usage{}, err
	})
	return f.c, f.ok, err
}

// ReadBlob reads the file at a slash-separated path in a commit's tree. It
// reports false when the commit or the path does not exist. What it reads at a
// symlink depends on the host, as Driver says.
func (h *Host) ReadBlob(ctx context.Context, commit, blobPath string) ([]byte, bool, error) {
	if err := validateID(commit); err != nil {
		return nil, false, fmt.Errorf("githost: read blob: %w", err)
	}
	if blobPath == "" || path.Clean(blobPath) != blobPath || strings.HasPrefix(blobPath, "/") || blobPath == "." ||
		strings.HasPrefix(blobPath, "../") || blobPath == ".." || strings.ContainsAny(blobPath, "\n\x00") {
		return nil, false, fmt.Errorf("githost: read blob: path %q is not a clean relative path", blobPath)
	}
	type found struct {
		b  []byte
		ok bool
	}
	f, err := retryRead(ctx, h, "read blob", func() (found, Usage, error) {
		b, ok, err := h.driver.ReadBlob(ctx, commit, blobPath)
		return found{b, ok}, Usage{}, err
	})
	return f.b, f.ok, err
}

// RepoInfo reads the repository's id, its current address, its default branch,
// and its visibility.
func (h *Host) RepoInfo(ctx context.Context) (RepoInfo, error) {
	return retryRead(ctx, h, "read repository", func() (RepoInfo, Usage, error) {
		info, err := h.driver.RepoInfo(ctx)
		return info, Usage{}, err
	})
}

// PushRule reads whether the host's rules let this token push directly to the
// branch ref, a full name under refs/heads/. It writes nothing, and says
// nothing of whether the token can write at all, which ProbeWrite shows.
func (h *Host) PushRule(ctx context.Context, ref string) (PushRule, error) {
	if err := validateRefName(ref); err != nil {
		return PushRule{}, err
	}
	if !strings.HasPrefix(ref, "refs/heads/") {
		return PushRule{}, fmt.Errorf("githost: push rule ref %q is not a branch", ref)
	}
	return retryRead(ctx, h, "read push rule", func() (PushRule, Usage, error) {
		rule, err := h.driver.PushRule(ctx, ref)
		if err != nil {
			return PushRule{}, Usage{}, err
		}
		if err := rule.validate(); err != nil {
			return PushRule{}, Usage{}, fmt.Errorf("driver answered for %s: %w", ref, err)
		}
		return rule, Usage{}, nil
	})
}

// Clock returns the host's clock.
func (h *Host) Clock(ctx context.Context) (time.Time, error) {
	return retryRead(ctx, h, "read clock", func() (time.Time, Usage, error) {
		t, err := h.driver.Clock(ctx)
		return t, Usage{}, err
	})
}

// CreateCommit writes a commit on the host, without referencing it, and
// returns its id.
func (h *Host) CreateCommit(ctx context.Context, spec CommitSpec) (string, Cost, error) {
	if err := spec.validate(); err != nil {
		return "", Cost{}, err
	}
	return retryRateLimited(ctx, h, "create commit", func() (string, Usage, error) {
		return h.driver.CreateCommit(ctx, spec)
	})
}

// ProbeWrite writes one unreferenced blob, to learn whether the host accepts
// writes.
func (h *Host) ProbeWrite(ctx context.Context) (Cost, error) {
	_, cost, err := retryRateLimited(ctx, h, "probe write", func() (struct{}, Usage, error) {
		usage, err := h.driver.ProbeWrite(ctx)
		return struct{}{}, usage, err
	})
	return cost, err
}

// Transact sends tx.Send, if set, and applies every update or none.
func (h *Host) Transact(ctx context.Context, tx Transaction) (Result, error) {
	if err := tx.validate(); err != nil {
		return Result{}, err
	}
	var sent string
	if tx.Send != nil {
		sent = tx.Send.Commit
	}
	return h.write(ctx, "transaction", tx.Updates, sent, func() (string, Usage, error) {
		return h.driver.Transact(ctx, tx)
	})
}

// PushFirstContent pushes push.Commit and its history to push.Ref, leased
// on push.Expected, and resolves a failure like a one-ref transaction.
func (h *Host) PushFirstContent(ctx context.Context, push FirstPush) (Result, error) {
	if err := push.validate(); err != nil {
		return Result{}, err
	}
	return h.write(ctx, "first push", []RefUpdate{push.update()}, push.Commit, func() (string, Usage, error) {
		usage, err := h.driver.PushFirstContent(ctx, push)
		return push.Commit, usage, err
	})
}

// write runs attempt until it succeeds, a read-back resolves it, or the
// retry policy ends it. sent is the commit the write sends, if any.
//
// An attempt that failed ambiguously may still land after a read-back found
// the refs unchanged. So once one has, every later failure is read back too,
// whatever its kind, against each such attempt, and write returns an error
// only when the refs are unchanged after the latest failure.
func (h *Host) write(ctx context.Context, op string, updates []RefUpdate, sent string, attempt func() (string, Usage, error)) (Result, error) {
	var cost Cost
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("githost: %s: %w", op, err)
	}
	var mayLand []sentWrite
	var ambiguous error // the latest ambiguous failure
	for n := 1; ; n++ {
		written, usage, err := attempt()
		cost.addUsage(usage)
		// A driver reports the id the host holds the sent commit under, on
		// failure too: a read-back against the sent id would find the
		// branch at neither value.
		if written == "" {
			written = sent
		}
		held := reconcile(updates, sent, written)
		if err == nil {
			return applied(held, written, cost), nil
		}
		refused, isRefused := errors.AsType[*RefusedError](err)
		limited, isLimited := errors.AsType[*RateLimitedError](err)
		unsent, isUnsent := errors.AsType[*NotSentError](err)
		cause := err
		if !isRefused && !isLimited && !isUnsent {
			mayLand = append(mayLand, sentWrite{updates: held, written: written})
			ambiguous = err
		} else if ambiguous != nil {
			cause = errors.Join(ambiguous, err)
		}
		if len(mayLand) > 0 {
			rb, landed, cause := h.readBack(ctx, mayLand, &cost, cause)
			if !rb.unchanged {
				res := Result{Outcome: rb.outcome, Refs: rb.refs, Cost: cost}
				switch rb.outcome {
				case Applied:
					res.Written = landed
				case Unresolved:
					res.Cause = cause
				case Lost:
				}
				return res, nil
			}
		}
		var wait time.Duration
		var starts func(time.Duration)
		var final func(retryAfter time.Duration) error
		switch {
		case isRefused:
			return Result{Cost: cost}, refusal(refused)
		case isLimited:
			wait, starts = h.rateLimitWait(limited, n), h.reporter(op)
			final = func(after time.Duration) error { return rateLimited(op, n, after, err) }
		case isUnsent && ctx.Err() != nil:
			return Result{Cost: cost}, fmt.Errorf("githost: %s: %w", op, context.Cause(ctx))
		case isUnsent && unsent.Local:
			return Result{Cost: cost}, fmt.Errorf("githost: %s: %w", op, err)
		default:
			why := "every attempt read back unchanged"
			if len(mayLand) == 0 {
				why = "no attempt got as far as the ref update"
			}
			wait = h.backoff(n)
			final = func(after time.Duration) error { return upstreamError(op, why, n, after, err) }
		}
		if err := pause(ctx, n, wait, starts, final); err != nil {
			return Result{Cost: cost}, err
		}
		cost.TransportRetries++
	}
}

// reconcile returns updates with each new value that is the sent commit
// replaced by written, the id the host holds it under. Every other update,
// a delete included, is unchanged.
func reconcile(updates []RefUpdate, sent, written string) []RefUpdate {
	if sent == "" || written == sent {
		return updates
	}
	held := slices.Clone(updates)
	for i, u := range held {
		if u.New.ID() == sent {
			held[i].New = At(written)
		}
	}
	return held
}

func applied(updates []RefUpdate, written string, cost Cost) Result {
	refs := make([]RefResult, len(updates))
	for i, u := range updates {
		refs[i] = RefResult{Name: u.Name, Outcome: RefApplied, Observed: u.New}
	}
	return Result{Outcome: Applied, Refs: refs, Written: written, Cost: cost}
}

// readBack reads every ref of a failed write and resolves it against each
// attempt that may have landed, adding the reads to cost. It returns the
// written id of the attempt it resolved to, and the cause an Unresolved result
// carries.
//
// The read runs detached from ctx's cancellation and deadline, bounded by
// RequestTimeout alone: a cancelled or expired ctx is the commonest cause of
// an ambiguous write, and a read-back on it could never resolve one. It
// writes nothing, so it cannot land a write after a lock deadline.
//
// A rate-limited read is retried, with pause's rules on ctx itself, so the
// waits still honour its cancellation and deadline. A read that cannot be
// completed leaves the write Unresolved rather than failing it, as the write
// may have landed.
func (h *Host) readBack(ctx context.Context, sent []sentWrite, cost *Cost, writeErr error) (readBack, string, error) {
	// Every attempt has the same refs.
	updates := sent[0].updates
	names := make([]string, len(updates))
	for i, u := range updates {
		names[i] = u.Name
	}
	read := func() (map[string]RefValue, Usage, error) {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), RequestTimeout)
		defer cancel()
		return h.driver.ReadRefs(readCtx, names)
	}
	for n := 1; ; n++ {
		observed, usage, err := read()
		cost.addUsage(usage)
		if err == nil {
			err = checkReadBack(updates, observed)
		}
		if err == nil {
			rb, written := resolveAny(sent, observed)
			return rb, written, writeErr
		}
		if limited, ok := errors.AsType[*RateLimitedError](err); ok {
			giveUp := func(time.Duration) error { return err }
			if pause(ctx, n, h.rateLimitWait(limited, n), h.reporter("read-back"), giveUp) == nil {
				cost.TransportRetries++
				continue
			}
		}
		return resolve(updates, nil), "", errors.Join(writeErr, fmt.Errorf("githost: read-back: %w", err))
	}
}

func (h *Host) rateLimitWait(e *RateLimitedError, attempt int) time.Duration {
	if e.RetryAfter > 0 {
		return e.RetryAfter
	}
	return h.backoff(attempt)
}

// pause waits before the retry that follows attempt, or returns the error
// that ends the call: final when the attempts are spent or the wait would
// cross the context deadline, or, with no deadline, exceed
// maxUndeadlinedWait; the context's error when it ends during the wait. starts,
// when not nil, is called just before the wait, and only when there is one.
func pause(ctx context.Context, attempt int, wait time.Duration, starts func(time.Duration), final func(retryAfter time.Duration) error) error {
	if attempt >= maxAttempts {
		return final(wait)
	}
	if deadline, ok := ctx.Deadline(); ok {
		if time.Until(deadline) < wait {
			return final(wait)
		}
	} else if wait > maxUndeadlinedWait {
		return final(wait)
	}
	if starts != nil && ctx.Err() == nil {
		starts(wait)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("githost: waiting to retry: %w", context.Cause(ctx))
	}
}

// retryRead runs a read, retrying it while the host rate limits it.
func retryRead[T any](ctx context.Context, h *Host, op string, read func() (T, Usage, error)) (T, error) {
	v, _, err := retryRateLimited(ctx, h, op, read)
	return v, err
}

// retryRateLimited runs a call that writes no ref, retrying it
// while the host rate limits it. Any other failure returns at once, as
// callError reports it.
func retryRateLimited[T any](ctx context.Context, h *Host, op string, call func() (T, Usage, error)) (T, Cost, error) {
	var cost Cost
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, cost, fmt.Errorf("githost: %s: %w", op, err)
	}
	for n := 1; ; n++ {
		v, usage, err := call()
		cost.addUsage(usage)
		if err == nil {
			return v, cost, nil
		}
		if refused, ok := errors.AsType[*RefusedError](err); ok {
			return zero, cost, refusal(refused)
		}
		limited, ok := errors.AsType[*RateLimitedError](err)
		if !ok {
			return zero, cost, h.callError(ctx, op, err)
		}
		final := func(after time.Duration) error { return rateLimited(op, n, after, err) }
		if err := pause(ctx, n, h.rateLimitWait(limited, n), h.reporter(op), final); err != nil {
			return zero, cost, err
		}
		cost.TransportRetries++
	}
}

// callError is the error of a call that writes no ref, when the driver's
// failure is neither a refusal nor a rate limit: a coded error as it is, the
// end of ctx as the context's error, and anything else, including a request
// that outlived its own timeout, as UPSTREAM_ERROR.
func (h *Host) callError(ctx context.Context, op string, err error) error {
	if _, ok := errors.AsType[coded](err); ok {
		return err
	}
	if ctx.Err() != nil {
		return fmt.Errorf("githost: %s: %w", op, context.Cause(ctx))
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("githost: %s: %w", op, err)
	}
	return unavailable(fmt.Sprintf("the git host did not complete the operation (%s)", op), h.backoff(1), err)
}

// refusal returns a refusal's coded error. A driver that refused without a
// code is reported as UPSTREAM_REJECTED, so the refusal is never UNKNOWN.
func refusal(e *RefusedError) error {
	if e.Err == nil {
		return fault.CodeUpstreamRejected.New("the git host refused the request", "")
	}
	if _, ok := errors.AsType[coded](e.Err); ok {
		return e.Err
	}
	return fault.CodeUpstreamRejected.New("the git host refused the request: "+e.Err.Error(), "").WithCause(e.Err)
}

func rateLimited(op string, attempts int, after time.Duration, cause error) error {
	return fault.CodeRateLimited.New(
		fmt.Sprintf("the git host rate limited the %s", op),
		"Retry after the wait the host asked for",
	).WithRetryAfter(duration.Format(after)).
		WithDetails([2]string{"attempts", strconv.Itoa(attempts)}).
		WithCause(cause)
}

// upstreamError reports a write whose attempts all failed; why says how they
// are known to have moved no ref.
func upstreamError(op, why string, attempts int, after time.Duration, cause error) error {
	message := fmt.Sprintf("the git host did not apply the %s: %s", op, why)
	return unavailable(message, after, cause).
		WithDetails([2]string{"attempts", strconv.Itoa(attempts)})
}

// unavailable returns an UPSTREAM_ERROR whose message ends with cause's text.
// A payload carries the message and the fix, never the wrapped cause, and a
// failure that never clears can only be acted on from its reason.
func unavailable(message string, after time.Duration, cause error) *fault.Error {
	return fault.CodeUpstreamError.New(
		message+": "+cause.Error(),
		"Retry later; if it persists, act on the cause in the message",
	).WithRetryAfter(duration.Format(after)).
		WithCause(cause)
}
