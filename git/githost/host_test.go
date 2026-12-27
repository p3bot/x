package githost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

func TestRateLimitWaitIsReportedAsItStarts(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	const wait = 50 * time.Millisecond
	var got []RateLimitWait
	var at time.Time
	OnRateLimitWait(func(w RateLimitWait) { got, at = append(got, w), time.Now() })(f.host)

	f.mem.InjectFault(RateLimit(wait))
	if _, err := f.host.Transact(t.Context(), f.move()); err != nil {
		t.Fatal(err)
	}
	if want := []RateLimitWait{{Op: "transaction", Duration: wait}}; !slices.Equal(got, want) {
		t.Fatalf("reported %+v, want %+v", got, want)
	}
	if after := time.Since(at); after < wait {
		t.Errorf("reported %s before the end, want before the wait of %s", after, wait)
	}
}

// Only a wait for a rate limit that is slept through is reported.
func TestNoRateLimitWaitIsReported(t *testing.T) {
	for name, tc := range map[string]struct {
		fault   Fault
		timeout time.Duration
	}{
		"a backoff":             {DropBeforeApply(), time.Minute},
		"past the deadline":     {RateLimit(time.Hour), time.Minute},
		"past the longest wait": {RateLimit(61 * time.Second), 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, time.Millisecond)
			OnRateLimitWait(func(w RateLimitWait) { t.Errorf("reported %+v", w) })(f.host)
			f.mem.InjectFault(tc.fault)
			ctx := context.WithoutCancel(t.Context())
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			_, _ = f.host.Transact(ctx, f.move())
		})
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

// limitedClones is an in-memory driver whose clones leave a file behind and
// are rate limited while limited is above zero.
type limitedClones struct {
	*Memory
	limited int
	found   []int // the entries each attempt found in the directory
}

func (l *limitedClones) Clone(_ context.Context, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	l.found = append(l.found, len(entries))
	if err := os.MkdirAll(filepath.Join(dir, "objects", "pack"), 0o700); err != nil {
		return err
	}
	if l.limited > 0 {
		l.limited--
		return &RateLimitedError{RetryAfter: time.Millisecond, Err: errors.New("slow down")}
	}
	return nil
}

func TestCloneRetriesFromAnEmptyDirectory(t *testing.T) {
	entries := func(dir string) int {
		t.Helper()
		got, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	d := &limitedClones{Memory: NewMemory(nil), limited: 2}
	dir := t.TempDir()
	if err := New(d).Clone(t.Context(), dir); err != nil || !slices.Equal(d.found, []int{0, 0, 0}) {
		t.Errorf("clone = %v, attempts found %v entries; want the third to succeed, each in an empty directory", err, d.found)
	}
	if entries(dir) != 1 {
		t.Error("the clone was removed after it succeeded")
	}

	d = &limitedClones{Memory: NewMemory(nil), limited: maxAttempts}
	dir = t.TempDir()
	wantCode(t, New(d).Clone(t.Context(), dir), "RATE_LIMITED")
	if entries(dir) != 0 {
		t.Error("a failed clone left files in its directory")
	}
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
		"read refs":            func() error { _, err := f.host.ReadRefs(ctx, "main"); return err }(),
		"list refs":            func() error { _, err := f.host.ListRefs(ctx, "refs/heads"); return err }(),
		"ref commit":           func() error { _, _, err := f.host.ReadRefCommit(ctx, "refs/heads/"); return err }(),
		"rule of a short name": func() error { _, err := f.host.PushRule(ctx, "main"); return err }(),
		"rule of a lock":       func() error { _, err := f.host.PushRule(ctx, "refs/locks/a"); return err }(),
		"blob commit":          func() error { _, _, err := f.host.ReadBlob(ctx, "main", "a"); return err }(),
		"blob path":            func() error { _, _, err := f.host.ReadBlob(ctx, f.head, "../a"); return err }(),
		"commit": func() error {
			_, _, err := f.host.CreateCommit(ctx, CommitSpec{Author: Signature{Name: "a"}})
			return err
		}(),
		"clone relative": f.host.Clone(ctx, "clone"),
		"clone missing":  f.host.Clone(ctx, filepath.Join(t.TempDir(), "none")),
		"fetch relative": f.host.FetchCommits(ctx, "clone", []string{f.head}),
		"fetch commit":   f.host.FetchCommits(ctx, t.TempDir(), []string{f.head, "main"}),
		"fetch object":   f.host.FetchObjects(ctx, t.TempDir(), []string{"--all"}),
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

// A driver that answers no verdict, or gives no reason for one that needs it,
// has not answered.
func TestPushRuleNeedsAnAnswer(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	for _, rule := range []PushRule{{}, PushUnknown(""), PushBlocked("")} {
		f.mem.SetPushRule("refs/heads/main", rule)
		got, err := f.host.PushRule(t.Context(), "refs/heads/main")
		wantCode(t, err, "UPSTREAM_ERROR")
		if got != (PushRule{}) {
			t.Errorf("an invalid answer returned %s", got)
		}
	}
}

func TestReconcileReplacesOnlyTheSentCommit(t *testing.T) {
	sent, written, other := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	updates := []RefUpdate{
		{Name: "refs/heads/main", Old: At(other), New: At(sent)},
		{Name: "refs/locks/doc", Old: At(sent), New: Absent()},
		{Name: "refs/heads/other", Old: Absent(), New: At(other)},
	}
	got := reconcile(updates, sent, written)
	want := []RefUpdate{
		{Name: "refs/heads/main", Old: At(other), New: At(written)},
		{Name: "refs/locks/doc", Old: At(sent), New: Absent()},
		{Name: "refs/heads/other", Old: Absent(), New: At(other)},
	}
	if !slices.Equal(got, want) {
		t.Errorf("reconcile = %v, want %v", got, want)
	}
	if updates[0].New != At(sent) {
		t.Error("reconcile changed its input")
	}
	for _, c := range []struct{ sent, written string }{{"", written}, {sent, sent}} {
		if got := reconcile(updates, c.sent, c.written); !slices.Equal(got, updates) {
			t.Errorf("reconcile(%q, %q) changed the updates", c.sent, c.written)
		}
	}
}

// differingDriver stores every sent commit under another id and fails the
// ref update ambiguously after applying it.
type differingDriver struct {
	*Memory
	written string
	applied bool
}

func (d *differingDriver) Transact(ctx context.Context, tx Transaction) (string, Usage, error) {
	updates := reconcile(tx.Updates, tx.Send.Commit, d.written)
	if _, usage, err := d.Memory.Transact(ctx, Transaction{Updates: updates}); err != nil {
		return "", usage, err
	}
	d.applied = true
	return d.written, Usage{Requests: 1, Writes: 1}, errDropped
}

func TestHostReadsBackAgainstTheWrittenCommit(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	written := f.commit(t, "stored under another id")
	d := &differingDriver{Memory: f.mem, written: written}
	host := New(d)
	res, err := host.Transact(t.Context(), Transaction{
		Send:    &Send{From: "/repo", Commit: f.next},
		Updates: []RefUpdate{{Name: "refs/heads/main", Old: At(f.head), New: At(f.next)}},
	})
	if err != nil || res.Outcome != Applied || res.Written != written {
		t.Fatalf("transact = %+v, %v; want applied, written %s", res, err, written)
	}
	if got := res.Refs[0]; got.Outcome != RefApplied || got.Observed != At(written) {
		t.Errorf("ref result = %+v, want applied at the written commit", got)
	}
}

// step is one attempt of a scriptedDriver: the commit id it returns and the
// error it fails with, after land runs.
type step struct {
	written string
	err     error
	land    func()
}

// scriptedDriver is an in-memory driver whose transactions follow a script,
// and which counts its ref reads.
type scriptedDriver struct {
	*Memory
	steps []step
	calls int
	reads int
}

func (d *scriptedDriver) Transact(context.Context, Transaction) (string, Usage, error) {
	s := d.steps[d.calls]
	d.calls++
	if s.land != nil {
		s.land()
	}
	return s.written, Usage{Requests: 1}, s.err
}

func (d *scriptedDriver) ReadRefs(ctx context.Context, names []string) (map[string]RefValue, Usage, error) {
	d.reads++
	return d.Memory.ReadRefs(ctx, names)
}

// scripted is a Host over a scriptedDriver on f's host, and a function that
// moves main from head to id, as a late ref update would.
func scripted(t *testing.T, f *fixture, steps ...step) (*scriptedDriver, *Host, func(id string) func()) {
	t.Helper()
	d := &scriptedDriver{Memory: f.mem, steps: steps}
	h := New(d)
	h.backoff = func(int) time.Duration { return time.Millisecond }
	return d, h, func(id string) func() {
		return func() {
			res, err := f.host.Transact(t.Context(), Transaction{Updates: []RefUpdate{{Name: "refs/heads/main", Old: At(f.head), New: At(id)}}})
			if err != nil || res.Outcome != Applied {
				t.Errorf("late update = %+v, %v", res, err)
			}
		}
	}
}

func (f *fixture) send() Transaction {
	tx := f.move()
	tx.Send = &Send{From: "/repo", Commit: f.next}
	return tx
}

func TestALateWriteIsFoundAfterAnyLaterFailure(t *testing.T) {
	long := &RateLimitedError{RetryAfter: time.Hour, Err: errors.New("slow down")}
	for name, later := range map[string]error{
		"not sent":       &NotSentError{Err: errors.New("upload failed")},
		"not sent local": &NotSentError{Local: true, Err: errors.New("no such commit")},
		"refused":        &RefusedError{Err: fault.CodePermissionDenied.New("no", "")},
		"rate limited":   long,
		"ambiguous":      errDropped,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, time.Millisecond)
			// The host holds the sent commit under another id, which only the
			// first attempt learned.
			stored := f.commit(t, "stored")
			d, h, land := scripted(t, f, step{written: stored, err: errDropped}, step{err: later})
			d.steps[1].land = land(stored)
			res, err := h.Transact(t.Context(), f.send())
			if err != nil || res.Outcome != Applied || res.Written != stored || d.calls != 2 {
				t.Errorf("transact = %+v, %v after %d attempts; want applied, written %s", res, err, d.calls, stored)
			}
		})
	}
}

func TestEveryAmbiguousAttemptIsRemembered(t *testing.T) {
	for i, name := range []string{"first", "second", "third"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, time.Millisecond)
			ids := []string{f.commit(t, "a"), f.commit(t, "b"), f.commit(t, "c")}
			d, h, land := scripted(t, f, step{written: ids[0], err: errDropped}, step{written: ids[1], err: errDropped}, step{written: ids[2], err: errDropped})
			d.steps[2].land = land(ids[i])
			res, err := h.Transact(t.Context(), f.send())
			if err != nil || res.Outcome != Applied || res.Written != ids[i] || res.Refs[0].Observed != At(ids[i]) {
				t.Errorf("transact = %+v, %v; want applied, written %s", res, err, ids[i])
			}
		})
	}
}

func TestAnUnchangedReadBackLeavesTheLaterFailure(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	d, h, _ := scripted(t, f, step{err: errDropped}, step{err: &RefusedError{Err: fault.CodePermissionDenied.New("no", "")}})
	_, err := h.Transact(t.Context(), f.move())
	wantCode(t, err, "PERMISSION_DENIED")
	if d.reads != 2 {
		t.Errorf("%d read-backs, want one after each failure", d.reads)
	}
}

func TestAnUnresolvedWriteNamesBothFailures(t *testing.T) {
	f := newFixture(t, time.Millisecond)
	uploadFailed := errors.New("upload failed")
	d, h, _ := scripted(t, f, step{err: errDropped}, step{err: &NotSentError{Err: uploadFailed}})
	d.steps[1].land = func() { h.driver = brokenReads{Memory: f.mem, err: errors.New("read failed")} }
	res, err := h.Transact(t.Context(), f.move())
	if err != nil || res.Outcome != Unresolved || !errors.Is(res.Cause, errDropped) || !errors.Is(res.Cause, uploadFailed) {
		t.Errorf("transact = %+v, %v; want unresolved, caused by the dropped write and the upload", res, err)
	}
}

func TestAFailureThatSentNothingIsNotReadBack(t *testing.T) {
	cause := errors.New("cause")
	unsent := step{err: &NotSentError{Err: cause}}
	t.Run("host", func(t *testing.T) {
		f := newFixture(t, time.Millisecond)
		d, h, _ := scripted(t, f, unsent, unsent, unsent, unsent)
		_, err := h.Transact(t.Context(), f.move())
		p := wantCode(t, err, "UPSTREAM_ERROR")
		if d.calls != maxAttempts || d.reads != 0 || !strings.Contains(p.Message, "cause") || strings.Contains(p.Message, "read back") {
			t.Errorf("%d attempts, %d read-backs, message %q; want %d, none, and the cause alone", d.calls, d.reads, p.Message, maxAttempts)
		}
	})
	t.Run("local", func(t *testing.T) {
		f := newFixture(t, time.Millisecond)
		d, h, _ := scripted(t, f, step{err: &NotSentError{Local: true, Err: cause}})
		_, err := h.Transact(t.Context(), f.move())
		if _, ok := errors.AsType[coded](err); ok || !errors.Is(err, cause) || d.calls != 1 || d.reads != 0 {
			t.Errorf("error %v after %d attempts and %d read-backs; want the cause, uncoded, at once", err, d.calls, d.reads)
		}
	})
	t.Run("ended context", func(t *testing.T) {
		f := newFixture(t, time.Millisecond)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d, h, _ := scripted(t, f, step{err: &NotSentError{Err: cause}, land: cancel})
		_, err := h.Transact(ctx, f.move())
		if _, ok := errors.AsType[coded](err); ok || !errors.Is(err, context.Canceled) || d.calls != 1 || d.reads != 0 {
			t.Errorf("error %v after %d attempts and %d read-backs; want the context's at once", err, d.calls, d.reads)
		}
	})
}
