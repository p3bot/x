package githost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
)

var testSig = Signature{Name: "test", Email: "test@example.com", When: time.Unix(1700000000, 0).UTC()}

// fixture is a Host over an in-memory driver with refs/heads/main at head,
// retrying with backoff.
type fixture struct {
	mem        *Memory
	host       *Host
	head, next string
}

func newFixture(t *testing.T, backoff time.Duration) *fixture {
	t.Helper()
	mem := NewMemory(nil)
	f := &fixture{mem: mem, host: New(mem)}
	f.host.backoff = func(int) time.Duration { return backoff }
	f.head, f.next = f.commit(t, "head"), f.commit(t, "next")
	if _, err := f.host.Transact(t.Context(), Transaction{Updates: []RefUpdate{{Name: "refs/heads/main", Old: Absent(), New: At(f.head)}}}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) commit(t *testing.T, message string) string {
	t.Helper()
	id, _, err := f.host.CreateCommit(t.Context(), CommitSpec{Message: message, Author: testSig, Committer: &testSig})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) move() Transaction {
	return Transaction{Updates: []RefUpdate{{Name: "refs/heads/main", Old: At(f.head), New: At(f.next)}}}
}

func wantCode(t *testing.T, err error, code string) *fault.ErrorPayload {
	t.Helper()
	p := fault.Payload(err)
	if p.Code != code {
		t.Errorf("code of %v = %s, want %s", err, p.Code, code)
	}
	return p
}

func TestTransactCost(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	f.mem.InjectFault(DropBeforeApply())
	res, err := f.host.Transact(t.Context(), f.move())
	if err != nil {
		t.Fatal(err)
	}
	// The dropped attempt, its read-back, and the retry.
	want := Cost{TransportRetries: 1, HostRequests: 3, HostWrites: 2}
	if res.Outcome != Applied || res.Cost != want {
		t.Errorf("outcome %s, cost %+v; want applied, %+v", res.Outcome, res.Cost, want)
	}
}

func TestRateLimitWaitsRetryAfter(t *testing.T) {
	f := newFixture(t, time.Hour)
	f.mem.InjectFault(RateLimit(30 * time.Millisecond))
	start := time.Now()
	res, err := f.host.Transact(t.Context(), f.move())
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Errorf("retried after %s, want the 30ms the host asked for", elapsed)
	}
	want := Cost{TransportRetries: 1, HostRequests: 2, HostWrites: 1}
	if res.Outcome != Applied || res.Cost != want {
		t.Errorf("outcome %s, cost %+v; want applied, %+v", res.Outcome, res.Cost, want)
	}
}

func TestRateLimitedOnEveryAttempt(t *testing.T) {
	f := newFixture(t, time.Hour)
	for range maxAttempts {
		f.mem.InjectFault(RateLimit(time.Millisecond))
	}
	res, err := f.host.Transact(t.Context(), f.move())
	p := wantCode(t, err, "RATE_LIMITED")
	if p.RetryAfter != "1s" {
		t.Errorf("retry-after = %q, want 1s", p.RetryAfter)
	}
	if res.Cost.TransportRetries != maxAttempts-1 || res.Cost.HostWrites != 0 {
		t.Errorf("cost %+v, want %d retries and no writes", res.Cost, maxAttempts-1)
	}
}

func TestLongRetryAfterWithoutDeadlineReturnsAtOnce(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	f.mem.InjectFault(RateLimit(61 * time.Second))
	start := time.Now()
	_, err := f.host.Transact(context.WithoutCancel(t.Context()), f.move())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("returned after %s, want at once", elapsed)
	}
	if p := wantCode(t, err, "RATE_LIMITED"); p.RetryAfter != "1m1s" {
		t.Errorf("retry-after = %q, want 1m1s", p.RetryAfter)
	}
}

func TestBackoffPastDeadlineReturnsUpstreamErrorAtOnce(t *testing.T) {
	f := newFixture(t, 10*time.Second)
	f.mem.InjectFault(DropBeforeApply())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	start := time.Now()
	_, err := f.host.Transact(ctx, f.move())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("returned after %s, want at once", elapsed)
	}
	if p := wantCode(t, err, "UPSTREAM_ERROR"); p.RetryAfter != "10s" {
		t.Errorf("retry-after = %q, want 10s", p.RetryAfter)
	}
}

func TestCancelDuringWait(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	f.mem.InjectFault(RateLimit(30 * time.Second))
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	_, err := f.host.Transact(ctx, f.move())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want context.Canceled", err)
	}
}

func TestCancelledBeforeWrite(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res, err := f.host.Transact(ctx, f.move())
	if !errors.Is(err, context.Canceled) || res.Cost != (Cost{}) {
		t.Errorf("error %v, cost %+v; want context.Canceled and no request", err, res.Cost)
	}
}

// cancelAfterApply is an in-memory driver whose transaction applies, then
// sees its context cancelled before it can report success.
type cancelAfterApply struct {
	*Memory
	cancel context.CancelFunc
}

func (c cancelAfterApply) Transact(ctx context.Context, tx Transaction) (string, Usage, error) {
	_, usage, err := c.Memory.Transact(ctx, tx)
	if err != nil {
		return "", usage, err
	}
	c.cancel()
	return "", usage, fmt.Errorf("memory transact: %w", context.Cause(ctx))
}

func TestCancelAfterApplyIsResolved(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := New(cancelAfterApply{Memory: f.mem, cancel: cancel}).Transact(ctx, f.move())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Applied || res.Refs[0].Outcome != RefApplied || res.Refs[0].Observed != At(f.next) {
		t.Errorf("result %+v; want applied, read back on a detached context", res)
	}
}

func TestCancelDuringLatency(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	f.mem.SetLatency(time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, func() {
		cancel()
		f.mem.SetLatency(0)
	})
	_, err := f.host.Transact(ctx, f.move())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want context.Canceled", err)
	}
	got, err := f.host.ReadRefs(t.Context(), "refs/heads/main")
	if err != nil || got["refs/heads/main"] != At(f.head) {
		t.Errorf("main = %v, %v; want unchanged at head", got, err)
	}
}

func TestRefusalIsFinal(t *testing.T) {
	tests := map[string]struct {
		err  error
		code string
	}{
		"coded":   {fault.CodePermissionDenied.New("cannot write", ""), "PERMISSION_DENIED"},
		"uncoded": {errors.New("no"), "UPSTREAM_REJECTED"},
		"nil":     {nil, "UPSTREAM_REJECTED"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, time.Millisecond)
			f.mem.InjectFault(Refuse(tt.err))
			res, err := f.host.Transact(t.Context(), f.move())
			wantCode(t, err, tt.code)
			// One request: a refusal is not read back.
			if want := (Cost{HostRequests: 1}); res.Cost != want {
				t.Errorf("cost %+v, want %+v", res.Cost, want)
			}
		})
	}
}

// brokenReads is an in-memory driver whose ref reads fail or answer short.
type brokenReads struct {
	*Memory
	err   error
	short bool
}

func (b brokenReads) ReadRefs(context.Context, []string) (map[string]RefValue, Usage, error) {
	if b.short {
		return map[string]RefValue{}, Usage{Requests: 1}, nil
	}
	return nil, Usage{Requests: 1}, b.err
}

func TestReadBackFailureIsUnresolved(t *testing.T) {
	for name, driver := range map[string]func(*Memory) Driver{
		"failed": func(m *Memory) Driver { return brokenReads{Memory: m, err: errors.New("read failed")} },
		"short":  func(m *Memory) Driver { return brokenReads{Memory: m, short: true} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, time.Millisecond)
			f.mem.InjectFault(DropAfterApply())
			res, err := New(driver(f.mem)).Transact(t.Context(), f.move())
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != Unresolved || res.Cause == nil || !errors.Is(res.Cause, errDropped) {
				t.Errorf("outcome %s, cause %v; want unresolved, caused by the dropped write", res.Outcome, res.Cause)
			}
			if r := res.Refs[0]; r.Outcome != RefUnknown || r.Observed.Known() {
				t.Errorf("ref %+v, want unknown and not observed", r)
			}
		})
	}
}

func TestUpstreamErrorNamesCause(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	for range maxAttempts {
		f.mem.InjectFault(DropBeforeApply())
	}
	_, err := f.host.Transact(t.Context(), f.move())
	p := wantCode(t, err, "UPSTREAM_ERROR")
	if !strings.Contains(p.Message, errDropped.Error()) {
		t.Errorf("message %q does not name the cause %v", p.Message, errDropped)
	}
}

// limitedReadBack is an in-memory driver that rate limits its first ref
// reads, asking for retryAfter.
type limitedReadBack struct {
	*Memory
	limited    int
	retryAfter time.Duration
}

func (l *limitedReadBack) ReadRefs(ctx context.Context, names []string) (map[string]RefValue, Usage, error) {
	if l.limited > 0 {
		l.limited--
		return nil, Usage{Requests: 1}, &RateLimitedError{RetryAfter: l.retryAfter, Err: errors.New("slow down")}
	}
	return l.Memory.ReadRefs(ctx, names)
}

func TestRateLimitedReadBackIsRetried(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	f.mem.InjectFault(DropAfterApply())
	driver := &limitedReadBack{Memory: f.mem, limited: 1, retryAfter: time.Millisecond}
	res, err := New(driver).Transact(t.Context(), f.move())
	if err != nil {
		t.Fatal(err)
	}
	// The dropped attempt, the limited read-back, and its retry.
	want := Cost{TransportRetries: 1, HostRequests: 3, HostWrites: 1}
	if res.Outcome != Applied || res.Cost != want {
		t.Errorf("outcome %s, cost %+v; want applied, %+v", res.Outcome, res.Cost, want)
	}
}

func TestRateLimitedReadBackPastDeadlineIsUnresolved(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	f.mem.InjectFault(DropAfterApply())
	driver := &limitedReadBack{Memory: f.mem, limited: 1, retryAfter: 30 * time.Second}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	res, err := New(driver).Transact(ctx, f.move())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("returned after %s, want at once", elapsed)
	}
	if err != nil || res.Outcome != Unresolved {
		t.Fatalf("outcome %s, error %v; want unresolved and no error", res.Outcome, err)
	}
	if _, ok := errors.AsType[*RateLimitedError](res.Cause); !ok || !errors.Is(res.Cause, errDropped) {
		t.Errorf("cause %v, want the dropped write and the rate limit", res.Cause)
	}
}

// failingCalls is an in-memory driver whose commit creation and ref listing
// fail with err, after running before.
type failingCalls struct {
	*Memory
	err    error
	before func()
}

func (f failingCalls) CreateCommit(context.Context, CommitSpec) (string, Usage, error) {
	f.before()
	return "", Usage{Requests: 1}, f.err
}

func (f failingCalls) ListRefs(context.Context, string) ([]Ref, error) {
	f.before()
	return nil, f.err
}

func TestFailedCallErrors(t *testing.T) {
	dropped := errors.New("connection dropped")
	calls := map[string]func(context.Context, *Host) error{
		"create commit": func(ctx context.Context, h *Host) error {
			_, _, err := h.CreateCommit(ctx, CommitSpec{Author: testSig})
			return err
		},
		"list refs": func(ctx context.Context, h *Host) error {
			_, err := h.ListRefs(ctx, "refs/heads/")
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			// A request timeout of the driver's own is a host failure too.
			for _, cause := range []error{dropped, context.DeadlineExceeded} {
				h := New(failingCalls{Memory: NewMemory(nil), err: cause, before: func() {}})
				err := call(t.Context(), h)
				p := wantCode(t, err, "UPSTREAM_ERROR")
				if p.RetryAfter == "" {
					t.Errorf("error %v has no retry-after", err)
				}
				if !strings.Contains(p.Message, cause.Error()) {
					t.Errorf("message %q does not name the cause %v", p.Message, cause)
				}
				if !errors.Is(err, cause) {
					t.Errorf("error %v does not carry %v", err, cause)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := New(failingCalls{Memory: NewMemory(nil), err: dropped, before: cancel})
			err := call(ctx, h)
			if _, ok := errors.AsType[coded](err); ok || !errors.Is(err, context.Canceled) {
				t.Errorf("error %v, want the context's, uncoded", err)
			}
		})
	}
}

// limitedLists is an in-memory driver that rate limits its first ref
// listings.
type limitedLists struct {
	*Memory
	limited *int
}

func (l limitedLists) ListRefs(ctx context.Context, prefix string) ([]Ref, error) {
	if *l.limited > 0 {
		*l.limited--
		return nil, &RateLimitedError{RetryAfter: time.Millisecond, Err: errors.New("slow down")}
	}
	return l.Memory.ListRefs(ctx, prefix)
}

func TestReadRetriesRateLimit(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	limited := 1
	refs, err := New(limitedLists{Memory: f.mem, limited: &limited}).ListRefs(t.Context(), "refs/heads/")
	if err != nil || len(refs) != 1 || refs[0].ID != f.head {
		t.Errorf("refs %v, error %v; want main at head", refs, err)
	}
	limited = maxAttempts
	_, err = New(limitedLists{Memory: f.mem, limited: &limited}).ListRefs(t.Context(), "refs/heads/")
	wantCode(t, err, "RATE_LIMITED")
}

func TestJitteredBackoff(t *testing.T) {
	for retry, base := range map[int]time.Duration{1: 250 * time.Millisecond, 2: 500 * time.Millisecond, 3: time.Second} {
		for range 50 {
			if d := jitteredBackoff(retry); d < base || d >= base+base/2 {
				t.Fatalf("backoff before retry %d = %s, want in [%s, %s)", retry, d, base, base+base/2)
			}
		}
	}
}

func TestHostValidatesInput(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	ctx := t.Context()
	checks := map[string]error{
		"read refs":   func() error { _, err := f.host.ReadRefs(ctx, "main"); return err }(),
		"list refs":   func() error { _, err := f.host.ListRefs(ctx, "refs/heads"); return err }(),
		"ref commit":  func() error { _, _, err := f.host.ReadRefCommit(ctx, "refs/heads/"); return err }(),
		"blob commit": func() error { _, _, err := f.host.ReadBlob(ctx, "main", "a"); return err }(),
		"blob path":   func() error { _, _, err := f.host.ReadBlob(ctx, f.head, "../a"); return err }(),
		"commit": func() error {
			_, _, err := f.host.CreateCommit(ctx, CommitSpec{Author: Signature{Name: "a"}})
			return err
		}(),
		"first push": func() error {
			_, err := f.host.PushFirstContent(ctx, FirstPush{From: "/r", Ref: "refs/tags/v1", Commit: f.next, Expected: Absent()})
			return err
		}(),
	}
	for name, err := range checks {
		if err == nil {
			t.Errorf("%s: invalid input accepted", name)
		}
	}
}
