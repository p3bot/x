package gitlock_test

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
	"github.com/p3bot/x/internal/gittest"
)

const branch = "refs/heads/main"

var epoch = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

// clock is the host's clock, and the sleep of a waiting acquire: sleeping
// advances it.
type clock struct {
	mu      sync.Mutex
	t       time.Time
	slept   []time.Duration
	onSleep func()
	err     error
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *clock) sleep(_ context.Context, d time.Duration) error {
	if c.err != nil {
		return c.err
	}
	c.advance(d)
	c.mu.Lock()
	c.slept = append(c.slept, d)
	hook := c.onSleep
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

// hookDriver wraps a driver to run a hook before or after its next
// transaction, to fail the reads of a read-back, and to count clock reads.
type hookDriver struct {
	githost.Driver
	mu             sync.Mutex
	beforeTransact func()
	afterTransact  func()
	failReads      atomic.Bool
	clockReads     atomic.Int32
}

func (d *hookDriver) Clock(ctx context.Context) (time.Time, error) {
	d.clockReads.Add(1)
	return d.Driver.Clock(ctx)
}

func (d *hookDriver) Transact(ctx context.Context, tx githost.Transaction) (string, githost.Usage, error) {
	d.mu.Lock()
	before, after := d.beforeTransact, d.afterTransact
	d.beforeTransact, d.afterTransact = nil, nil
	d.mu.Unlock()
	if before != nil {
		before()
	}
	written, usage, err := d.Driver.Transact(ctx, tx)
	if after != nil {
		after()
	}
	return written, usage, err
}

func (d *hookDriver) ReadRefs(ctx context.Context, names []string) (map[string]githost.RefValue, githost.Usage, error) {
	if d.failReads.Load() {
		return nil, githost.Usage{}, errors.New("read failed")
	}
	return d.Driver.ReadRefs(ctx, names)
}

func (d *hookDriver) before(f func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.beforeTransact = f
}

func (d *hookDriver) after(f func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.afterTransact = f
}

// hostKind is a kind of host the lock tests run on. The host's clock is the
// test's clock, so a test advances the time every lock is dated and aged by.
type hostKind struct {
	name string
	// firstWriteRequests is the host requests of a lock's first write: the
	// GitHub driver reads the repository's GraphQL id before its first ref
	// update, and keeps it.
	firstWriteRequests int
	new                func(t *testing.T, clock *clock, trace githost.Trace) (driver githost.Driver, inject func(githost.Fault))
	// send makes a commit on the host, or in a local repository to send, as
	// the host takes a Send.
	send func(t *testing.T, f *fixture, message string) (string, *githost.Send)
}

var (
	memoryHost = hostKind{name: "memory", firstWriteRequests: 2, send: func(_ *testing.T, f *fixture, message string) (string, *githost.Send) {
		c := f.commit(message)
		return c, &githost.Send{From: "/repo", Commit: c}
	}, new: func(_ *testing.T, c *clock, trace githost.Trace) (githost.Driver, func(githost.Fault)) {
		m := githost.NewMemory(trace)
		m.SetClock(c.Now)
		return m, m.InjectFault
	}}
	// githubHost is the GitHub driver over the fake GitHub. GitHub dates a
	// commit and a response to the second.
	githubHost = hostKind{name: "github", firstWriteRequests: 3, send: func(t *testing.T, _ *fixture, message string) (string, *githost.Send) {
		gittest.Hermetic(t)
		dir := gittest.EmptyBare(t)
		gittest.RunInput(t, dir, "commit refs/heads/local\ncommitter A <a@example.com> 1700000000 +0000\ndata "+fmt.Sprint(len(message))+"\n"+message+"\nM 100644 inline "+strings.ReplaceAll(message, " ", "-")+".md\ndata 2\nx\n\n", "fast-import", "--quiet")
		c := gittest.Run(t, dir, "rev-parse", "refs/heads/local")
		return c, &githost.Send{From: dir, Commit: c}
	}, new: func(t *testing.T, c *clock, trace githost.Trace) (githost.Driver, func(githost.Fault)) {
		fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: gittest.ContractFiles, Now: c.Now})
		return fake.Driver(trace), fake.Inject
	}}
	hostKinds = []hostKind{memoryHost, githubHost}
)

// eachHost runs test on every kind of host.
func eachHost(t *testing.T, test func(t *testing.T, hk hostKind)) {
	for _, hk := range hostKinds {
		t.Run(hk.name, func(t *testing.T) { test(t, hk) })
	}
}

type fixture struct {
	t    *testing.T
	kind hostKind
	// mem is the in-memory host, nil on any other.
	mem    *githost.Memory
	drv    *hookDriver
	host   *githost.Host
	clock  *clock
	locks  *gitlock.Locks
	inject func(githost.Fault)
}

func newFixture(t *testing.T, hk hostKind, vocab gitlock.Vocabulary, trace githost.Trace) *fixture {
	t.Helper()
	f := &fixture{t: t, kind: hk, clock: &clock{t: epoch}}
	var driver githost.Driver
	driver, f.inject = hk.new(t, f.clock, trace)
	f.mem, _ = driver.(*githost.Memory)
	f.drv = &hookDriver{Driver: driver}
	f.host = githost.New(f.drv)
	f.locks = f.locksFor(vocab)
	return f
}

func (f *fixture) locksFor(vocab gitlock.Vocabulary) *gitlock.Locks {
	f.t.Helper()
	l, err := gitlock.New(gitlock.Config{Namespace: "docs", Host: f.host, Vocabulary: vocab, Sleep: f.clock.sleep})
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func request(id string, kind gitlock.Kind) gitlock.Request {
	return gitlock.Request{
		ID:       id,
		Kind:     kind,
		Holder:   gitlock.Holder{Name: "grant", Host: "gdc", PID: 42},
		Identity: gitlock.Identity{Name: "Grant", Email: "grant@example.com"},
	}
}

func (f *fixture) acquire(id string, kind gitlock.Kind) *gitlock.Hold {
	f.t.Helper()
	h, res, err := f.locks.Acquire(context.Background(), request(id, kind))
	if err != nil {
		f.t.Fatalf("acquire %s: %v", id, err)
	}
	if res.Outcome != gitlock.Applied || res.Token != h.Token() {
		f.t.Fatalf("acquire %s: result %+v", id, res)
	}
	return h
}

// plant writes a lock whose message is exactly message, dated at when.
func (f *fixture) plant(id, message string, when time.Time) string {
	f.t.Helper()
	ctx := context.Background()
	author := githost.Signature{Name: "Other", Email: "other@example.com", When: when}
	commit, _, err := f.host.CreateCommit(ctx, githost.CommitSpec{Message: message, Author: author, Committer: &author})
	if err != nil {
		f.t.Fatal(err)
	}
	f.swap("refs/locks/docs/"+id, f.value("refs/locks/docs/"+id), githost.At(commit))
	return commit
}

func (f *fixture) value(ref string) githost.RefValue {
	f.t.Helper()
	got, err := f.host.ReadRefs(context.Background(), ref)
	if err != nil {
		f.t.Fatal(err)
	}
	return got[ref]
}

func (f *fixture) swap(ref string, old, next githost.RefValue) {
	f.t.Helper()
	res, err := f.host.Transact(context.Background(), githost.Transaction{
		Updates: []githost.RefUpdate{{Name: ref, Old: old, New: next}},
	})
	if err != nil || res.Outcome != githost.Applied {
		f.t.Fatalf("swap %s: %v %+v", ref, err, res)
	}
}

// commit creates a branch commit on the host.
func (f *fixture) commit(msg string) string {
	f.t.Helper()
	id, _, err := f.host.CreateCommit(context.Background(), githost.CommitSpec{
		Message: msg,
		Author:  githost.Signature{Name: "Grant", Email: "grant@example.com"},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) setBranch(id string) {
	f.t.Helper()
	f.swap(branch, f.value(branch), githost.At(id))
}

func payload(t *testing.T, err error) *fault.ErrorPayload {
	t.Helper()
	if err == nil {
		t.Fatal("want an error, got nil")
	}
	return fault.Payload(err)
}

func detail(p *fault.ErrorPayload, key string) string {
	for _, kv := range p.Details {
		if kv[0] == key {
			return kv[1]
		}
	}
	return ""
}

func wantCode(t *testing.T, err error, code fault.Code) *fault.ErrorPayload {
	t.Helper()
	p := payload(t, err)
	if p.Code != code.String() || p.Exit() != code.Exit() {
		t.Fatalf("got %s (exit %d): %v; want %s (exit %d)", p.Code, p.Exit(), err, code, code.Exit())
	}
	return p
}

var kinds = []struct {
	name string
	kind gitlock.Kind
	lost fault.Code
}{
	{"checkout", gitlock.KindCheckout, gitlock.CodeFenced},
	{"command", gitlock.KindCommand, gitlock.CodeLockBusy},
}

func TestCodes(t *testing.T) {
	for code, exit := range map[fault.Code]int{gitlock.CodeLocked: 5, gitlock.CodeLockBusy: 75, gitlock.CodeFenced: 5} {
		if code.Exit() != exit {
			t.Errorf("%s exit = %d, want %d", code, code.Exit(), exit)
		}
	}
}

func testAcquireRefusesHeldCheckout(t *testing.T, hk hostKind) {
	for _, second := range kinds {
		t.Run(second.name, func(t *testing.T) {
			gittest.LocalZone(t)
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			f.acquire("doc", gitlock.KindCheckout)
			f.clock.advance(90 * time.Second)
			_, res, err := f.locks.Acquire(context.Background(), request("doc", second.kind))
			p := wantCode(t, err, gitlock.CodeLocked)
			want := map[string]string{"holder": "grant", "host": "gdc", "started": "2026-12-12T05:45:00+05:45", "age": "1m30s"}
			for k, v := range want {
				if got := detail(p, k); got != v {
					t.Errorf("detail %s = %q, want %q", k, got, v)
				}
			}
			if res.Outcome != 0 {
				t.Errorf("outcome = %v on an error", res.Outcome)
			}
		})
	}
}

func TestAcquireRefusesHeldCheckout(t *testing.T) { eachHost(t, testAcquireRefusesHeldCheckout) }

func testAcquireInvalid(t *testing.T, hk hostKind) {
	tests := map[string]func(*gitlock.Request){
		"empty id":        func(r *gitlock.Request) { r.ID = "" },
		"nested id":       func(r *gitlock.Request) { r.ID = "a/b" },
		"bad ref id":      func(r *gitlock.Request) { r.ID = "a..b" },
		"unknown kind":    func(r *gitlock.Request) { r.Kind = "lease" },
		"no kind":         func(r *gitlock.Request) { r.Kind = "" },
		"empty name":      func(r *gitlock.Request) { r.Identity.Name = "" },
		"empty email":     func(r *gitlock.Request) { r.Identity.Email = "" },
		"angle in email":  func(r *gitlock.Request) { r.Identity.Email = "a<b@c" },
		"empty holder":    func(r *gitlock.Request) { r.Holder.Name = "" },
		"empty host":      func(r *gitlock.Request) { r.Holder.Host = "" },
		"negative pid":    func(r *gitlock.Request) { r.Holder.PID = -1 },
		"lock ref suffix": func(r *gitlock.Request) { r.ID = "x.lock" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			req := request("doc", gitlock.KindCheckout)
			mutate(&req)
			h, _, err := f.locks.Acquire(context.Background(), req)
			if err == nil || h != nil {
				t.Fatalf("got hold %v, error %v; want an error", h, err)
			}
			refs, err := f.host.ListRefs(context.Background(), "refs/locks/docs/")
			if err != nil || len(refs) != 0 {
				t.Fatalf("refs = %v, %v; want none", refs, err)
			}
		})
	}
}

func TestAcquireInvalid(t *testing.T) { eachHost(t, testAcquireInvalid) }

func TestNewNeedsHost(t *testing.T) {
	if _, err := gitlock.New(gitlock.Config{Namespace: "docs"}); err == nil {
		t.Fatal("want an error without a host")
	}
}

func testFencedAfterForceRelease(t *testing.T, hk hostKind) {
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			c1 := f.commit("one")
			f.setBranch(c1)
			h := f.acquire("doc", k.kind)
			info, ok, err := f.locks.Read(context.Background(), "doc")
			if err != nil || !ok {
				t.Fatalf("read: %v %v", ok, err)
			}
			res, err := f.locks.ForceRelease(context.Background(), "doc", info.Token, "")
			if err != nil || res.Outcome != gitlock.Applied || res.Released == nil || res.Released.Holder != "grant" {
				t.Fatalf("force-release: %+v %v", res, err)
			}
			c2 := f.commit("two")
			update := githost.RefUpdate{Name: branch, Old: githost.At(c1), New: githost.At(c2)}
			res, err = h.Commit(context.Background(), gitlock.Write{Branch: &update})
			wantCode(t, err, k.lost)
			if res.Cost.HostWrites == 0 {
				t.Error("cost not returned beside the error")
			}
			if got := f.value(branch); got != githost.At(c1) {
				t.Errorf("branch moved to %v", got)
			}
		})
	}
}

func TestFencedAfterForceRelease(t *testing.T) { eachHost(t, testFencedAfterForceRelease) }

func testReleaseAfterForceRelease(t *testing.T, hk hostKind) {
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			h := f.acquire("doc", k.kind)
			if _, err := f.locks.ForceRelease(context.Background(), "doc", h.Token(), ""); err != nil {
				t.Fatal(err)
			}
			res, err := h.Release(context.Background())
			if err != nil || res.Outcome != gitlock.Applied {
				t.Fatalf("release of an absent lock: %+v %v", res, err)
			}
			h2 := f.acquire("doc", gitlock.KindCheckout)
			_, err = h.Release(context.Background())
			wantCode(t, err, k.lost)
			if got := f.value("refs/locks/docs/doc"); got != githost.At(h2.Token()) {
				t.Errorf("the new lock is %v, want it in place at %s", got, h2.Token())
			}
		})
	}
}

func TestReleaseAfterForceRelease(t *testing.T) { eachHost(t, testReleaseAfterForceRelease) }

func testCommitApplies(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	c1 := f.commit("one")
	f.setBranch(c1)
	h := f.acquire("doc", gitlock.KindCheckout)
	c2, send := hk.send(t, f, "two")
	update := githost.RefUpdate{Name: branch, Old: githost.At(c1), New: githost.At(c2)}
	res, err := h.Commit(context.Background(), gitlock.Write{Branch: &update, Send: send})
	if err != nil || res.Outcome != gitlock.Applied || res.Written != c2 || res.Token != h.Token() {
		t.Fatalf("commit: %+v %v", res, err)
	}
	if got := f.value(branch); got != githost.At(c2) {
		t.Errorf("branch = %v, want %s", got, c2)
	}
	if got := f.value("refs/locks/docs/doc"); !got.IsAbsent() {
		t.Errorf("lock = %v, want it settled", got)
	}
}

func TestCommitApplies(t *testing.T) { eachHost(t, testCommitApplies) }

func testCommitBranchLost(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	c1 := f.commit("one")
	f.setBranch(c1)
	h := f.acquire("doc", gitlock.KindCheckout)
	c2, c3 := f.commit("two"), f.commit("three")
	f.setBranch(c3)
	update := githost.RefUpdate{Name: branch, Old: githost.At(c1), New: githost.At(c2)}
	res, err := h.Commit(context.Background(), gitlock.Write{Branch: &update})
	if err != nil || res.Outcome != gitlock.BranchLost || res.Branch != githost.At(c3) {
		t.Fatalf("commit: %+v %v", res, err)
	}
	if got := f.value("refs/locks/docs/doc"); got != githost.At(h.Token()) {
		t.Fatalf("lock = %v, want the hold kept", got)
	}
	update = githost.RefUpdate{Name: branch, Old: githost.At(c3), New: githost.At(c2)}
	if res, err = h.Commit(context.Background(), gitlock.Write{Branch: &update}); err != nil || res.Outcome != gitlock.Applied {
		t.Fatalf("retry: %+v %v", res, err)
	}
}

func TestCommitBranchLost(t *testing.T) { eachHost(t, testCommitBranchLost) }

func testCommitInvalidWrite(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	h := f.acquire("doc", gitlock.KindCheckout)
	c1 := f.commit("one")
	tests := map[string]gitlock.Write{
		"send without branch": {Send: &githost.Send{From: "/repo", Commit: c1}},
		"branch is the lock":  {Branch: &githost.RefUpdate{Name: "refs/locks/docs/doc", Old: githost.At(h.Token()), New: githost.Absent()}},
	}
	for name, w := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := h.Commit(context.Background(), w); err == nil {
				t.Fatal("want an error")
			}
		})
	}
	if got := f.value("refs/locks/docs/doc"); got != githost.At(h.Token()) {
		t.Errorf("lock = %v, want it kept", got)
	}
}

func TestCommitInvalidWrite(t *testing.T) { eachHost(t, testCommitInvalidWrite) }

func testTakeover(t *testing.T, hk hostKind) {
	tests := []struct {
		name   string
		first  gitlock.Kind
		age    time.Duration
		second gitlock.Kind
		taken  bool
	}{
		{"command past limit, checkout acquire", gitlock.KindCommand, 61 * time.Second, gitlock.KindCheckout, true},
		{"command past limit, command acquire", gitlock.KindCommand, 61 * time.Second, gitlock.KindCommand, true},
		{"command at limit", gitlock.KindCommand, 60 * time.Second, gitlock.KindCheckout, true},
		{"checkout of any age, checkout acquire", gitlock.KindCheckout, 24 * 365 * time.Hour, gitlock.KindCheckout, false},
		{"checkout of any age, command acquire", gitlock.KindCheckout, 24 * 365 * time.Hour, gitlock.KindCommand, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			old := f.acquire("doc", tc.first)
			f.clock.advance(tc.age)
			h, res, err := f.locks.Acquire(context.Background(), request("doc", tc.second))
			if !tc.taken {
				wantCode(t, err, gitlock.CodeLocked)
				if got := f.value("refs/locks/docs/doc"); got != githost.At(old.Token()) {
					t.Errorf("the lock moved to %v", got)
				}
				return
			}
			if err != nil || res.Outcome != gitlock.Applied || h.Token() == old.Token() {
				t.Fatalf("takeover: %+v %v", res, err)
			}
			if len(f.clock.slept) != 0 || res.Cost.LockWait != 0 {
				t.Errorf("waited %v for a lock already past its limit", f.clock.slept)
			}
			_, err = old.Release(context.Background())
			wantCode(t, err, gitlock.CodeLockBusy)
		})
	}
}

func TestTakeover(t *testing.T) { eachHost(t, testTakeover) }

func testTakeoverUsesTheRecordedLimit(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	f.locks.SetCommandLimit(10 * time.Minute)
	f.acquire("doc", gitlock.KindCommand)
	f.locks.SetCommandLimit(gitlock.CommandLimit)
	f.clock.advance(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, err := f.locks.Acquire(ctx, request("doc", gitlock.KindCheckout))
	p := wantCode(t, err, gitlock.CodeLockBusy)
	if p.RetryAfter != "5m" {
		t.Errorf("retry after = %q, want 5m from the recorded limit", p.RetryAfter)
	}
}

func TestTakeoverUsesTheRecordedLimit(t *testing.T) { eachHost(t, testTakeoverUsesTheRecordedLimit) }

func testAcquireWaitsForCommandLock(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	old := f.acquire("doc", gitlock.KindCommand)
	f.clock.advance(10 * time.Second)
	h, res, err := f.locks.Acquire(context.Background(), request("doc", gitlock.KindCheckout))
	if err != nil || res.Outcome != gitlock.Applied || h.Token() == old.Token() {
		t.Fatalf("acquire: %+v %v", res, err)
	}
	if res.Cost.LockWait != 50*time.Second || len(f.clock.slept) != 10 {
		t.Errorf("lock wait = %v over %d sleeps, want 50s over 10", res.Cost.LockWait, len(f.clock.slept))
	}
	if got := f.clock.Now().Sub(epoch); got != 60*time.Second {
		t.Errorf("host clock at %v, want the limit", got)
	}
}

func TestAcquireWaitsForCommandLock(t *testing.T) { eachHost(t, testAcquireWaitsForCommandLock) }

func testAcquireTakesAReleasedLockAtOnce(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	old := f.acquire("doc", gitlock.KindCommand)
	f.clock.onSleep = func() {
		f.clock.onSleep = nil
		if _, err := old.Release(context.Background()); err != nil {
			t.Error(err)
		}
	}
	_, res, err := f.locks.Acquire(context.Background(), request("doc", gitlock.KindCommand))
	if err != nil || res.Cost.LockWait != 5*time.Second {
		t.Fatalf("acquire: %+v %v", res, err)
	}
}

func TestAcquireTakesAReleasedLockAtOnce(t *testing.T) {
	eachHost(t, testAcquireTakesAReleasedLockAtOnce)
}

func testAcquireBusyBeforeDeadline(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	f.acquire("doc", gitlock.KindCommand)
	f.clock.advance(10 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, res, err := f.locks.Acquire(ctx, request("doc", gitlock.KindCommand))
	p := wantCode(t, err, gitlock.CodeLockBusy)
	if p.RetryAfter != "50s" {
		t.Errorf("retry after = %q, want the remaining 50s", p.RetryAfter)
	}
	if len(f.clock.slept) != 0 || res.Cost.LockWait != 0 {
		t.Errorf("slept %v though the wait could not succeed", f.clock.slept)
	}
}

func TestAcquireBusyBeforeDeadline(t *testing.T) { eachHost(t, testAcquireBusyBeforeDeadline) }

func testAcquireDoesNotWaitBeyondTheCommandLimit(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	f.plant("doc", `{"v":1,"kind":"command","holder":"old","host":"laptop","pid":1,"limit":"1000h"}`, epoch)
	_, res, err := f.locks.Acquire(context.Background(), request("doc", gitlock.KindCheckout))
	p := wantCode(t, err, gitlock.CodeLockBusy)
	if p.RetryAfter != "41d16h" {
		t.Errorf("retry after = %q, want the lock's remaining 41d16h", p.RetryAfter)
	}
	if len(f.clock.slept) != 0 || res.Cost.LockWait != 0 {
		t.Errorf("slept %v", f.clock.slept)
	}
}

func TestAcquireDoesNotWaitBeyondTheCommandLimit(t *testing.T) {
	eachHost(t, testAcquireDoesNotWaitBeyondTheCommandLimit)
}

func testAcquireDoesNotWaitForAFutureStart(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	f.plant("doc", `{"v":1,"kind":"command","holder":"old","host":"laptop","pid":1,"started":"2026-12-12T02:00:00Z","limit":"1m"}`, epoch)
	_, res, err := f.locks.Acquire(context.Background(), request("doc", gitlock.KindCheckout))
	p := wantCode(t, err, gitlock.CodeLockBusy)
	if p.RetryAfter != "2h1m" {
		t.Errorf("retry after = %q, want 2h1m, the time to the start and the limit", p.RetryAfter)
	}
	if len(f.clock.slept) != 0 || res.Cost.LockWait != 0 {
		t.Errorf("slept %v", f.clock.slept)
	}
}

func TestAcquireDoesNotWaitForAFutureStart(t *testing.T) {
	eachHost(t, testAcquireDoesNotWaitForAFutureStart)
}

func testAcquireWaitEndedByDeadline(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	f.acquire("doc", gitlock.KindCommand)
	f.clock.err = context.DeadlineExceeded
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	_, _, err := f.locks.Acquire(ctx, request("doc", gitlock.KindCheckout))
	p := wantCode(t, err, gitlock.CodeLockBusy)
	if p.RetryAfter != "1m" {
		t.Errorf("retry after = %q, want 1m", p.RetryAfter)
	}
}

func TestAcquireWaitEndedByDeadline(t *testing.T) { eachHost(t, testAcquireWaitEndedByDeadline) }

func testAcquireWaitCancelled(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	f.acquire("doc", gitlock.KindCommand)
	f.clock.err = context.Canceled
	_, _, err := f.locks.Acquire(context.Background(), request("doc", gitlock.KindCheckout))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the cancellation", err)
	}
}

func TestAcquireWaitCancelled(t *testing.T) { eachHost(t, testAcquireWaitCancelled) }

// Every other test injects a sleep; these two run the default one.
func testDefaultSleepEndsWithTheContext(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	f.acquire("doc", gitlock.KindCommand)
	locks, err := gitlock.New(gitlock.Config{Namespace: "docs", Host: f.host})
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	// The clock is the last read before the wait, so the cancel lands in it.
	f.mem.SetClock(func() time.Time {
		time.AfterFunc(50*time.Millisecond, func() { cancel(stop) })
		return epoch
	})
	begin := time.Now()
	_, _, err = locks.Acquire(ctx, request("doc", gitlock.KindCheckout))
	if !errors.Is(err, stop) {
		t.Fatalf("got %v, want the cause of the cancellation", err)
	}
	// An uninterrupted sleep is 5s.
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("took %v, want the wait to end with its context", took)
	}
}

// In memory alone: the test makes the host clock fire a callback at each
// reading, which only the in-memory host's does.
func TestDefaultSleepEndsWithTheContext(t *testing.T) {
	testDefaultSleepEndsWithTheContext(t, memoryHost)
}

func TestDefaultSleepWaits(t *testing.T) {
	const d = 20 * time.Millisecond
	begin := time.Now()
	if err := gitlock.SleepTimer(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took < d {
		t.Errorf("slept %v, want at least %v", took, d)
	}
}

func testMessageForms(t *testing.T, hk hostKind) {
	const base = `"v":1,"kind":"%s","holder":"alice","host":"laptop","pid":7`
	tests := []struct {
		name      string
		message   string
		committed time.Duration
		start     time.Duration
		age       time.Duration
		limit     time.Duration
		kind      gitlock.Kind
	}{
		{"no started reads the committer date", fmt.Sprintf(`{`+base+`}`, "checkout"), -2 * time.Hour, -2 * time.Hour, 2 * time.Hour, 0, gitlock.KindCheckout},
		{"started wins over the committer date", fmt.Sprintf(`{`+base+`,"started":"2026-11-30T23:00:00Z"}`, "checkout"), -2 * time.Hour, -time.Hour, time.Hour, 0, gitlock.KindCheckout},
		{"unknown fields are ignored", fmt.Sprintf(`{`+base+`,"extra":{"a":1},"limit":"30s"}`, "command"), -10 * time.Second, -10 * time.Second, 10 * time.Second, 30 * time.Second, gitlock.KindCommand},
		{"a checkout limit is ignored", fmt.Sprintf(`{`+base+`,"limit":"30s"}`, "checkout"), -time.Minute, -time.Minute, time.Minute, 0, gitlock.KindCheckout},
		{"a future start has no negative age", fmt.Sprintf(`{`+base+`}`, "checkout"), time.Hour, time.Hour, 0, 0, gitlock.KindCheckout},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			f.clock.t = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			token := f.plant("doc", tc.message, f.clock.Now().Add(tc.committed))
			info, ok, err := f.locks.Read(context.Background(), "doc")
			if err != nil || !ok {
				t.Fatalf("read: %v %v", ok, err)
			}
			want := gitlock.Info{ID: "doc", Kind: tc.kind, Holder: "alice", Host: "laptop", PID: 7, Start: f.clock.Now().Add(tc.start), Age: tc.age, Limit: tc.limit, Token: token}
			if info != want {
				t.Errorf("info = %+v, want %+v", info, want)
			}
		})
	}
}

func TestMessageForms(t *testing.T) { eachHost(t, testMessageForms) }

func testCommandLockWithoutLimitNeverExpires(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	f.plant("doc", `{"v":1,"kind":"command","holder":"old","host":"laptop","pid":1}`, epoch)
	f.clock.advance(24 * 365 * time.Hour)
	for _, k := range kinds {
		_, _, err := f.locks.Acquire(context.Background(), request("doc", k.kind))
		wantCode(t, err, gitlock.CodeLocked)
	}
}

func TestCommandLockWithoutLimitNeverExpires(t *testing.T) {
	eachHost(t, testCommandLockWithoutLimitNeverExpires)
}

func testUnreadableMessageIsHeld(t *testing.T, hk hostKind) {
	messages := map[string]string{
		"not json":         `not json`,
		"newer version":    `{"v":2,"kind":"checkout","holder":"a","host":"b","pid":1}`,
		"unknown kind":     `{"v":1,"kind":"lease","holder":"a","host":"b","pid":1}`,
		"bad started":      `{"v":1,"kind":"checkout","holder":"a","host":"b","pid":1,"started":"yesterday"}`,
		"bad limit":        `{"v":1,"kind":"command","holder":"a","host":"b","pid":1,"limit":"soon"}`,
		"empty":            ``,
		"no version field": `{"kind":"checkout"}`,
	}
	for name, message := range messages {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			token := f.plant("doc", message, epoch)
			f.clock.advance(24 * time.Hour)
			info, ok, err := f.locks.Read(context.Background(), "doc")
			if err != nil || !ok || info.Problem == "" || info.Token != token || info.Age != 24*time.Hour || info.Expired() {
				t.Fatalf("read: %+v %v %v", info, ok, err)
			}
			for _, k := range kinds {
				_, _, err = f.locks.Acquire(context.Background(), request("doc", k.kind))
				p := wantCode(t, err, gitlock.CodeLocked)
				if detail(p, "holder") != "unknown" || !strings.Contains(p.Message, info.Problem) {
					t.Errorf("payload = %+v", p)
				}
			}
			res, err := f.locks.ForceRelease(context.Background(), "doc", token, "")
			if err != nil || res.Outcome != gitlock.Applied || res.Released == nil {
				t.Fatalf("force-release: %+v %v", res, err)
			}
		})
	}
}

func TestUnreadableMessageIsHeld(t *testing.T) { eachHost(t, testUnreadableMessageIsHeld) }

func testFixWording(t *testing.T, hk hostKind) {
	vocab := gitlock.Vocabulary{
		Release: gitlock.Template{Words: []string{"kb", "lock", "release"}, Flags: []string{"--force"}},
		Get:     gitlock.Template{Words: []string{"kb", "get"}},
	}
	const label = "p3bot:designs/store"
	tests := []struct {
		name  string
		vocab gitlock.Vocabulary
		label string
		want  []string
		deny  string
	}{
		{"zero vocabulary names no command", gitlock.Vocabulary{}, label, []string{"do not wait or retry", "never copying the old file over it"}, "kb"},
		{"vocabulary with a label", vocab, label, []string{"kb lock release " + label + " --force", "kb get " + label + " first"}, ""},
		{"a label that a shell would read", vocab, "s:it's $(x)/e", []string{`kb lock release 's:it'\''s $(x)/e' --force`, `kb get 's:it'\''s $(x)/e' first`}, ""},
		{"vocabulary without a label names the id", vocab, "", []string{"kb lock release doc --force", "kb get doc first"}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, hk, tc.vocab, nil)
			req := request("doc", gitlock.KindCheckout)
			req.Label = tc.label
			h, _, err := f.locks.Acquire(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = f.locks.Acquire(context.Background(), req)
			locked := wantCode(t, err, gitlock.CodeLocked)
			if _, err := f.locks.ForceRelease(context.Background(), "doc", h.Token(), tc.label); err != nil {
				t.Fatal(err)
			}
			resumed, err := f.locks.Resume("doc", h.Token(), tc.label)
			if err != nil {
				t.Fatal(err)
			}
			c1 := f.commit("one")
			f.setBranch(c1)
			update := githost.RefUpdate{Name: branch, Old: githost.At(c1), New: githost.At(f.commit("two"))}
			var fixes []string
			for _, hold := range []*gitlock.Hold{h, resumed} {
				_, err := hold.Commit(context.Background(), gitlock.Write{Branch: &update})
				fixes = append(fixes, wantCode(t, err, gitlock.CodeFenced).Fix)
			}
			all := append([]string{locked.Fix}, fixes...)
			for _, fix := range all {
				if tc.deny != "" && strings.Contains(fix, tc.deny) {
					t.Errorf("fix %q names %q", fix, tc.deny)
				}
			}
			for _, w := range tc.want {
				if !strings.Contains(strings.Join(all, "\n"), w) {
					t.Errorf("no fix holds %q in %q", w, all)
				}
			}
		})
	}
}

func TestFixWording(t *testing.T) { eachHost(t, testFixWording) }

func TestTemplateExpand(t *testing.T) {
	order := gitlock.Template{Words: []string{"kb", "order"}, Flags: []string{"<position>"}}
	for want, args := range map[string][]gitlock.Arg{
		"kb order <position>":                nil,
		"kb order s:d/e <position>":          {gitlock.Literal("s:d/e")},
		"kb order <a> '<a>' <position>":      {gitlock.Placeholder("<a>"), gitlock.Literal("<a>")},
		"kb order s:café/e@v1 '' <position>": {gitlock.Literal("s:café/e@v1"), gitlock.Literal("")},
		"kb order 'a b'=<alias> <position>":  {gitlock.Pair(gitlock.Literal("a b"), gitlock.Placeholder("<alias>"))},
	} {
		if got := order.Expand(args...); got != want {
			t.Errorf("Expand = %q, want %q", got, want)
		}
	}
}

func TestLiteralIsOneShellWord(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no POSIX shell")
	}
	words := []string{"", "'", "''", "a'b", "~", "~/x", "s:Bad Dir/e", "s:Bad $(touch pwned);x/e", "`id`", "$HOME", `a\b`, "a\nb", "a\u00a0b", "s:café/e"}
	for r := rune(1); r < 128; r++ {
		words = append(words, string(r)+"x", "x"+string(r)+"y")
	}
	args := make([]gitlock.Arg, len(words))
	for i, w := range words {
		args[i] = gitlock.Literal(w)
	}
	cmd := exec.CommandContext(t.Context(), sh, "-c", gitlock.Template{Words: []string{"printf", `'%s\0'`}}.Expand(args...))
	cmd.Dir = t.TempDir()
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); !slices.Equal(got, words) {
		t.Errorf("the shell read %q, want %q", got, words)
	}
}

func testListAndRead(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	ctx := context.Background()
	if infos, err := f.locks.List(ctx); err != nil || len(infos) != 0 {
		t.Fatalf("empty list: %v %v", infos, err)
	}
	if n := f.drv.clockReads.Load(); n != 0 {
		t.Errorf("an empty list read the clock %d time(s)", n)
	}
	if _, ok, err := f.locks.Read(ctx, "doc"); ok || err != nil {
		t.Fatalf("read of an absent lock: %v %v", ok, err)
	}
	tokens := map[string]string{}
	for _, id := range []string{"c", "a", "b"} {
		tokens[id] = f.acquire(id, gitlock.KindCheckout).Token()
		f.clock.advance(time.Minute)
	}
	f.setBranch(f.commit("one"))
	f.plant("x/y", `{"v":1,"kind":"checkout","holder":"a","host":"b","pid":1}`, epoch)
	before := f.drv.clockReads.Load()
	infos, err := f.locks.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.drv.clockReads.Load() - before; n != 1 {
		t.Errorf("listing 3 locks read the clock %d time(s), want 1", n)
	}
	var ids []string
	for _, i := range infos {
		ids = append(ids, i.ID)
		if i.Token != tokens[i.ID] || i.Kind != gitlock.KindCheckout || i.Holder != "grant" || i.Host != "gdc" || i.PID != 42 {
			t.Errorf("info = %+v", i)
		}
	}
	if strings.Join(ids, ",") != "a,b,c" {
		t.Errorf("ids = %v, want a,b,c in order", ids)
	}
	if infos[0].Age != 2*time.Minute || infos[2].Age != 3*time.Minute {
		t.Errorf("ages = %v, %v", infos[0].Age, infos[2].Age)
	}
}

func TestListAndRead(t *testing.T) { eachHost(t, testListAndRead) }

func testResume(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	h := f.acquire("doc", gitlock.KindCheckout)
	r, err := f.locks.Resume("doc", h.Token(), "label")
	if err != nil || r.Kind() != gitlock.KindCheckout || r.Label() != "label" || r.ID() != "doc" || r.Token() != h.Token() {
		t.Fatalf("resume: %+v %v", r, err)
	}
	if _, ok := r.Deadline(); ok {
		t.Error("a resumed checkout hold has a deadline")
	}
	for name, args := range map[string][2]string{
		"bad token": {"doc", "nope"},
		"bad id":    {"a/b", h.Token()},
	} {
		if _, err := f.locks.Resume(args[0], args[1], ""); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if res, err := r.Release(context.Background()); err != nil || res.Outcome != gitlock.Applied {
		t.Fatalf("release: %+v %v", res, err)
	}
	if got := f.value("refs/locks/docs/doc"); !got.IsAbsent() {
		t.Errorf("lock = %v, want released", got)
	}
}

func testNamespaces(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	ctx := t.Context()
	other, err := gitlock.New(gitlock.Config{Namespace: "docs2", Host: f.host})
	if err != nil {
		t.Fatal(err)
	}
	if counts, err := other.Count(ctx); err != nil || len(counts) != 0 {
		t.Errorf("Count with no lock = %v, %v", counts, err)
	}
	mine := f.acquire("doc", gitlock.KindCheckout)
	theirs, _, err := other.Acquire(ctx, request("doc", gitlock.KindCheckout))
	if err != nil {
		t.Fatalf("a lock of one id in another namespace: %v", err)
	}
	if _, _, err := other.Acquire(ctx, request("doc3", gitlock.KindCheckout)); err != nil {
		t.Fatal(err)
	}
	// Neither form is a lock: one with no namespace, and one with a further part.
	for _, ref := range []string{"refs/locks/old", "refs/locks/docs/a/b"} {
		f.swap(ref, githost.Absent(), githost.At(mine.Token()))
	}

	for name, tc := range map[string]struct {
		locks *gitlock.Locks
		want  []string
	}{"docs": {f.locks, []string{"doc"}}, "docs2": {other, []string{"doc", "doc3"}}} {
		infos, err := tc.locks.List(ctx)
		var ids []string
		for _, info := range infos {
			ids = append(ids, info.ID)
		}
		if err != nil || !slices.Equal(ids, tc.want) {
			t.Errorf("List of %s = %v, %v, want %v", name, ids, err, tc.want)
		}
		counts, err := tc.locks.Count(ctx)
		if err != nil || len(counts) != 2 || counts["docs"] != 1 || counts["docs2"] != 2 {
			t.Errorf("Count from %s = %v, %v", name, counts, err)
		}
	}
	if _, held, err := f.locks.Read(ctx, "old"); err != nil || held {
		t.Errorf("a ref with no namespace reads as held: %v, %v", held, err)
	}
	if _, err := mine.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := theirs.Verify(ctx); err != nil {
		t.Errorf("a release in one namespace ended a lock of another: %v", err)
	}
}

func TestNamespaces(t *testing.T) { eachHost(t, testNamespaces) }

func TestNewNeedsNamespace(t *testing.T) {
	for _, namespace := range []string{"", "a/b", "a..b", "a.lock", "a b"} {
		if _, err := gitlock.New(gitlock.Config{Host: githost.New(githost.NewMemory(nil)), Namespace: namespace}); err == nil {
			t.Errorf("New accepted the namespace %q", namespace)
		}
	}
}

func TestResume(t *testing.T) { eachHost(t, testResume) }

func testNonceSeparatesSameSecondAcquisitions(t *testing.T, hk hostKind) {
	ctx := context.Background()
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	fixed, err := gitlock.New(gitlock.Config{Namespace: "docs", Host: f.host, Sleep: f.clock.sleep, Nonce: func() string { return "n" }})
	if err != nil {
		t.Fatal(err)
	}
	tokens := make([]string, 2)
	for i := range tokens {
		h, _, err := fixed.Acquire(ctx, request("doc", gitlock.KindCheckout))
		if err != nil {
			t.Fatal(err)
		}
		tokens[i] = h.Token()
		if _, err := h.Release(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if tokens[0] != tokens[1] {
		t.Fatalf("a fixed nonce gave %v; want the same commit, so the nonce is what separates tokens", tokens)
	}
	if a, b := f.acquire("doc", gitlock.KindCheckout), f.acquire("other", gitlock.KindCheckout); a.Token() == tokens[0] || a.Token() == b.Token() {
		t.Error("the default nonce did not separate tokens")
	}
}

func TestNonceSeparatesSameSecondAcquisitions(t *testing.T) {
	eachHost(t, testNonceSeparatesSameSecondAcquisitions)
}

func testEachAcquisitionIsANewToken(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	seen := map[string]bool{}
	for range 5 {
		h := f.acquire("doc", gitlock.KindCheckout)
		if seen[h.Token()] {
			t.Fatalf("token %s repeated within one second", h.Token())
		}
		seen[h.Token()] = true
		if _, err := h.Release(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEachAcquisitionIsANewToken(t *testing.T) { eachHost(t, testEachAcquisitionIsANewToken) }

// other acquires through a second Locks over the same host, as another
// machine would.
func (f *fixture) other(kind gitlock.Kind) func() {
	return func() {
		req := request("doc", kind)
		req.Holder.Name = "other"
		if _, _, err := f.locksFor(gitlock.Vocabulary{}).Acquire(context.Background(), req); err != nil {
			f.t.Errorf("other acquire: %v", err)
		}
	}
}

func testAcquireThatLosesTheSwapRereads(t *testing.T, hk hostKind) {
	t.Run("acquire", func(t *testing.T) {
		f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
		f.drv.before(f.other(gitlock.KindCheckout))
		_, res, err := f.locks.Acquire(context.Background(), request("doc", gitlock.KindCheckout))
		p := wantCode(t, err, gitlock.CodeLocked)
		if detail(p, "holder") != "other" {
			t.Errorf("holder = %q, want the winner", detail(p, "holder"))
		}
		if res.Cost.HostWrites < 2 {
			t.Errorf("cost %+v lost the failed attempt", res.Cost)
		}
	})
	t.Run("takeover", func(t *testing.T) {
		f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
		f.acquire("doc", gitlock.KindCommand)
		f.clock.advance(time.Hour)
		f.drv.before(f.other(gitlock.KindCheckout))
		_, _, err := f.locks.Acquire(context.Background(), request("doc", gitlock.KindCommand))
		p := wantCode(t, err, gitlock.CodeLocked)
		if detail(p, "holder") != "other" {
			t.Errorf("holder = %q, want the winner", detail(p, "holder"))
		}
	})
	t.Run("the winner is a command lock still within its limit", func(t *testing.T) {
		f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
		f.acquire("doc", gitlock.KindCommand)
		f.clock.advance(time.Hour)
		f.drv.before(f.other(gitlock.KindCommand))
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _, err := f.locks.Acquire(ctx, request("doc", gitlock.KindCommand))
		p := wantCode(t, err, gitlock.CodeLockBusy)
		if p.RetryAfter != "1m" {
			t.Errorf("retry after = %q, want 1m", p.RetryAfter)
		}
	})
}

func TestAcquireThatLosesTheSwapRereads(t *testing.T) {
	eachHost(t, testAcquireThatLosesTheSwapRereads)
}

func testForceRelease(t *testing.T, hk hostKind) {
	ctx := context.Background()
	t.Run("an absent lock is released", func(t *testing.T) {
		f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
		token := f.commit("x")
		res, err := f.locks.ForceRelease(ctx, "doc", token, "")
		if err != nil || res.Outcome != gitlock.Applied || res.Released != nil {
			t.Fatalf("got %+v %v", res, err)
		}
	})
	t.Run("a lock that changed hands stays", func(t *testing.T) {
		f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
		h := f.acquire("doc", gitlock.KindCheckout)
		if _, err := h.Release(ctx); err != nil {
			t.Fatal(err)
		}
		f.other(gitlock.KindCheckout)()
		_, err := f.locks.ForceRelease(ctx, "doc", h.Token(), "")
		p := wantCode(t, err, gitlock.CodeLocked)
		if detail(p, "holder") != "other" || f.value("refs/locks/docs/doc").IsAbsent() {
			t.Errorf("payload %+v, lock %v", p, f.value("refs/locks/docs/doc"))
		}
	})
	t.Run("a swap lost mid-call leaves the new lock", func(t *testing.T) {
		f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
		h := f.acquire("doc", gitlock.KindCheckout)
		f.drv.before(func() {
			if _, err := h.Release(ctx); err != nil {
				t.Error(err)
			}
			f.other(gitlock.KindCheckout)()
		})
		res, err := f.locks.ForceRelease(ctx, "doc", h.Token(), "")
		p := wantCode(t, err, gitlock.CodeLocked)
		if detail(p, "holder") != "other" || f.value("refs/locks/docs/doc").IsAbsent() {
			t.Errorf("payload %+v, lock %v", p, f.value("refs/locks/docs/doc"))
		}
		if res.Cost.HostWrites == 0 {
			t.Error("cost not returned beside the error")
		}
	})
	t.Run("a lock released mid-call counts as released", func(t *testing.T) {
		f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
		h := f.acquire("doc", gitlock.KindCheckout)
		f.drv.before(func() {
			if _, err := h.Release(ctx); err != nil {
				t.Error(err)
			}
		})
		res, err := f.locks.ForceRelease(ctx, "doc", h.Token(), "")
		if err != nil || res.Outcome != gitlock.Applied {
			t.Fatalf("got %+v %v", res, err)
		}
	})
	t.Run("bad arguments", func(t *testing.T) {
		f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
		if _, err := f.locks.ForceRelease(ctx, "doc", "nope", ""); err == nil {
			t.Error("want an error for a bad token")
		}
		if _, err := f.locks.ForceRelease(ctx, "a/b", f.commit("x"), ""); err == nil {
			t.Error("want an error for a bad id")
		}
	})
}

func TestForceRelease(t *testing.T) { eachHost(t, testForceRelease) }

func testUnresolvedWrites(t *testing.T, hk hostKind) {
	faults := []struct {
		name   string
		fault  githost.Fault
		landed bool
	}{
		{"write landed", githost.DropAfterApply(), true},
		{"write not landed", githost.DropBeforeApply(), false},
	}
	for _, fl := range faults {
		for _, name := range []string{"acquire", "takeover"} {
			t.Run(name+"/"+fl.name, func(t *testing.T) {
				f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
				req := request("doc", gitlock.KindCheckout)
				if name == "takeover" {
					f.acquire("doc", gitlock.KindCommand)
					f.clock.advance(time.Hour)
					req.Kind = gitlock.KindCommand
				}
				f.inject(fl.fault)
				f.drv.failReads.Store(true)
				h, res, err := f.locks.Acquire(context.Background(), req)
				if err != nil || res.Outcome != gitlock.Unresolved || h == nil || res.Token != h.Token() || res.Cause == nil {
					t.Fatalf("got hold %v, result %+v, error %v", h, res, err)
				}
				if _, ok := h.Deadline(); h.Label() != "doc" || h.Kind() != req.Kind || ok != (req.Kind == gitlock.KindCommand) {
					t.Errorf("hold %s %s, deadline %v", h.Kind(), h.Label(), ok)
				}
				f.drv.failReads.Store(false)
				rel, err := h.Release(context.Background())
				switch {
				case name == "takeover" && !fl.landed:
					// The expired lock is still in place and was never this hold's.
					wantCode(t, err, gitlock.CodeLockBusy)
					if f.value("refs/locks/docs/doc").IsAbsent() {
						t.Error("the expired lock was removed")
					}
				case err != nil || rel.Outcome != gitlock.Applied:
					t.Fatalf("release: %+v %v", rel, err)
				default:
					if got := f.value("refs/locks/docs/doc"); !got.IsAbsent() {
						t.Errorf("lock = %v after release", got)
					}
				}
			})
		}
		t.Run("force-release/"+fl.name, func(t *testing.T) {
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			h := f.acquire("doc", gitlock.KindCheckout)
			f.inject(fl.fault)
			f.drv.failReads.Store(true)
			res, err := f.locks.ForceRelease(context.Background(), "doc", h.Token(), "")
			if err != nil || res.Outcome != gitlock.Unresolved || res.Token != h.Token() || res.Cause == nil {
				t.Fatalf("got %+v %v", res, err)
			}
		})
	}
}

func TestUnresolvedWrites(t *testing.T) { eachHost(t, testUnresolvedWrites) }

func testUnresolvedFencedWrite(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	c1 := f.commit("one")
	f.setBranch(c1)
	h := f.acquire("doc", gitlock.KindCheckout)
	update := githost.RefUpdate{Name: branch, Old: githost.At(c1), New: githost.At(f.commit("two"))}
	f.inject(githost.DropAfterApply())
	f.drv.failReads.Store(true)
	res, err := h.Commit(context.Background(), gitlock.Write{Branch: &update})
	if err != nil || res.Outcome != gitlock.Unresolved || res.Token != h.Token() {
		t.Fatalf("got %+v %v", res, err)
	}
}

func TestUnresolvedFencedWrite(t *testing.T) { eachHost(t, testUnresolvedFencedWrite) }

// A write whose reply is dropped, read back after its lock is gone, landed or
// not: only a branch still at its old value proves it did not.
func testLostLockAfterADroppedReply(t *testing.T, hk hostKind) {
	tests := []struct {
		name     string
		landed   bool
		moved    bool
		replaced bool
	}{
		{"landed, branch moved on", true, true, false},
		{"landed, branch moved on, lock retaken", true, true, true},
		{"not landed, branch moved", false, true, false},
		{"not landed, branch unchanged", false, false, false},
		{"not landed, branch unchanged, lock retaken", false, false, true},
	}
	for _, tc := range tests {
		for _, k := range kinds {
			t.Run(tc.name+"/"+k.name, func(t *testing.T) {
				f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
				c1, c2, c3 := f.commit("one"), f.commit("two"), f.commit("three")
				f.setBranch(c1)
				h := f.acquire("doc", k.kind)
				drop := githost.DropBeforeApply()
				if tc.landed {
					drop = githost.DropAfterApply()
				}
				f.inject(drop)
				f.drv.after(func() {
					if tc.landed != (f.value(branch) == githost.At(c2)) {
						t.Errorf("branch = %v, want landed = %v", f.value(branch), tc.landed)
					}
					if !tc.landed {
						f.swap("refs/locks/docs/doc", githost.At(h.Token()), githost.Absent())
					}
					if tc.moved {
						f.setBranch(c3)
					}
					if tc.replaced {
						f.other(gitlock.KindCheckout)()
					}
				})
				update := githost.RefUpdate{Name: branch, Old: githost.At(c1), New: githost.At(c2)}
				res, err := h.Commit(context.Background(), gitlock.Write{Branch: &update})
				if res.Cost.HostRequests == 0 {
					t.Error("cost not returned")
				}
				if k.kind == gitlock.KindCheckout || !tc.moved {
					wantCode(t, err, k.lost)
					return
				}
				if err != nil || res.Outcome != gitlock.Unresolved || res.Token != h.Token() || res.Cause == nil {
					t.Fatalf("got %+v %v, want an unresolved result", res, err)
				}
			})
		}
	}
}

func TestLostLockAfterADroppedReply(t *testing.T) { eachHost(t, testLostLockAfterADroppedReply) }

func testCostOnFailure(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	h, res, err := f.locks.Acquire(context.Background(), request("doc", gitlock.KindCheckout))
	if err != nil || res.Cost.HostWrites != 2 || res.Cost.HostRequests != f.kind.firstWriteRequests {
		t.Fatalf("success: %+v %v", res, err)
	}
	if _, err := h.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	refusal := fault.CodePermissionDenied.New("no", "")
	f.inject(githost.Refuse(refusal))
	_, res, err = f.locks.Acquire(context.Background(), request("doc", gitlock.KindCheckout))
	wantCode(t, err, fault.CodePermissionDenied)
	if res.Cost.HostWrites != 1 || res.Cost.HostRequests != 2 {
		t.Errorf("failure cost = %+v, want the commit written and the refused transaction", res.Cost)
	}
}

func TestCostOnFailure(t *testing.T) { eachHost(t, testCostOnFailure) }

func testCommandDeadline(t *testing.T, hk hostKind) {
	var mu sync.Mutex
	var starts []time.Time
	trace := func(e githost.Event) {
		mu.Lock()
		defer mu.Unlock()
		starts = append(starts, e.Start)
	}
	f := newFixture(t, hk, gitlock.Vocabulary{}, trace)
	f.locks.SetCommandLimit(githost.RequestTimeout + gitlock.DateResolution + time.Second)
	f.mem.SetLatency(20 * time.Millisecond)
	before := time.Now()
	h := f.acquire("doc", gitlock.KindCommand)
	pending := f.commit("pending")
	deadline, ok := h.Deadline()
	if !ok || deadline.Before(before.Add(time.Second)) || deadline.After(time.Now().Add(time.Second)) {
		t.Fatalf("deadline %v (%v), want about 1s after the lock commit", deadline, ok)
	}
	ctx, cancel := h.Context(context.Background())
	if got, _ := ctx.Deadline(); got.Sub(deadline).Abs() > 100*time.Millisecond {
		t.Errorf("context deadline = %v, want the hold's %v", got, deadline)
	}
	cancel()

	t.Run("a wait that would cross the deadline ends at once", func(t *testing.T) {
		f.inject(githost.RateLimit(time.Minute))
		begin := time.Now()
		_, err := h.Release(context.Background())
		wantCode(t, err, fault.CodeRateLimited)
		if time.Since(begin) > 200*time.Millisecond {
			t.Errorf("took %v, want an immediate return", time.Since(begin))
		}
	})
	t.Run("nothing starts at or after the deadline", func(t *testing.T) {
		time.Sleep(time.Until(deadline) + 20*time.Millisecond)
		mu.Lock()
		n := len(starts)
		mu.Unlock()
		_, err := h.Release(context.Background())
		wantCode(t, err, gitlock.CodeLockBusy)
		update := githost.RefUpdate{Name: branch, Old: githost.Absent(), New: githost.At(pending)}
		_, err = h.Commit(context.Background(), gitlock.Write{Branch: &update})
		wantCode(t, err, gitlock.CodeLockBusy)
		mu.Lock()
		defer mu.Unlock()
		if len(starts) != n {
			t.Errorf("%d request(s) started after the deadline", len(starts)-n)
		}
		for _, s := range starts {
			if !s.Before(deadline) {
				t.Errorf("request started at %v, not before the deadline %v", s, deadline)
			}
		}
	})
}

// In memory alone: the in-memory host's latency makes every request take real
// time, which the deadline arithmetic is measured against.
func TestCommandDeadline(t *testing.T) { testCommandDeadline(t, memoryHost) }

// A commit date drops the fraction of its second, so a lock expires up to a
// second early by its age. The deadline leaves room for that.
func TestDeadlineAllowsForCommitDateResolution(t *testing.T) {
	now := epoch.Add(900 * time.Millisecond)
	clock := func() time.Time { return now }
	locks, err := gitlock.New(gitlock.Config{Namespace: "docs", Host: githost.New(gittest.LocalDriver(t, clock)), Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	h, _, err := locks.Acquire(context.Background(), request("doc", gitlock.KindCommand))
	if err != nil {
		t.Fatal(err)
	}
	info, ok, err := locks.Read(context.Background(), "doc")
	if err != nil || !ok || !info.Start.Equal(epoch) {
		t.Fatalf("read: %+v %v %v, want a start without the fraction", info, ok, err)
	}
	deadline, _ := h.Deadline()
	if last, expiry := deadline.Add(githost.RequestTimeout), info.Start.Add(info.Limit); last.After(expiry) {
		t.Errorf("a request started at the deadline may land at %v, after the expiry %v", last, expiry)
	}
}

// A hold's context gets the time left on the Locks clock, whatever real time
// that clock is at.
func TestCommandContextOnAnotherClock(t *testing.T) {
	clock := func() time.Time { return epoch }
	locks, err := gitlock.New(gitlock.Config{Namespace: "docs", Host: githost.New(gittest.LocalDriver(t, clock)), Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	h, _, err := locks.Acquire(context.Background(), request("doc", gitlock.KindCommand))
	if err != nil {
		t.Fatal(err)
	}
	deadline, _ := h.Deadline()
	before := time.Now()
	ctx, cancel := h.Context(context.Background())
	defer cancel()
	got, ok := ctx.Deadline()
	if left := deadline.Sub(epoch); !ok || got.Before(before.Add(left)) || got.After(time.Now().Add(left)) {
		t.Errorf("context deadline = %v (%v), want %v from now", got, ok, left)
	}
}

func testCheckoutHoldHasNoDeadline(t *testing.T, hk hostKind) {
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	h := f.acquire("doc", gitlock.KindCheckout)
	if _, ok := h.Deadline(); ok {
		t.Error("a checkout hold has a deadline")
	}
	ctx, cancel := h.Context(context.Background())
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Error("its context has a deadline")
	}
}

func TestCheckoutHoldHasNoDeadline(t *testing.T) { eachHost(t, testCheckoutHoldHasNoDeadline) }

// lifecycle runs on every driver, with the host's own clock.
func TestLifecycle(t *testing.T) {
	drivers := map[string]func(t *testing.T) githost.Driver{
		"memory": func(*testing.T) githost.Driver { return githost.NewMemory(nil) },
		"local":  func(t *testing.T) githost.Driver { return gittest.LocalDriver(t, nil) },
		"github": func(t *testing.T) githost.Driver {
			return gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: gittest.ContractFiles, SeedBranch: "seed"}).Driver(nil)
		},
	}
	for name, newDriver := range drivers {
		for _, k := range kinds {
			t.Run(name+"/"+k.name, func(t *testing.T) {
				ctx := context.Background()
				host := githost.New(newDriver(t))
				locks, err := gitlock.New(gitlock.Config{Namespace: "docs", Host: host})
				if err != nil {
					t.Fatal(err)
				}
				author := githost.Signature{Name: "Grant", Email: "grant@example.com"}
				commit := func(msg string) string {
					id, _, err := host.CreateCommit(ctx, githost.CommitSpec{Message: msg, Author: author})
					if err != nil {
						t.Fatal(err)
					}
					return id
				}
				c1 := commit("one")
				if res, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: branch, Old: githost.Absent(), New: githost.At(c1)}}}); err != nil || res.Outcome != githost.Applied {
					t.Fatalf("branch: %+v %v", res, err)
				}

				h, _, err := locks.Acquire(ctx, request("doc", k.kind))
				if err != nil {
					t.Fatal(err)
				}
				if k.kind == gitlock.KindCheckout {
					_, _, err = locks.Acquire(ctx, request("doc", gitlock.KindCheckout))
					wantCode(t, err, gitlock.CodeLocked)
				} else {
					// A live command lock is waited for, and the deadline ends the wait.
					short, cancel := context.WithTimeout(ctx, time.Second)
					_, _, err = locks.Acquire(short, request("doc", gitlock.KindCheckout))
					cancel()
					wantCode(t, err, gitlock.CodeLockBusy)
				}

				info, ok, err := locks.Read(ctx, "doc")
				if err != nil || !ok || info.Token != h.Token() || info.Kind != k.kind || info.Holder != "grant" {
					t.Fatalf("read: %+v %v %v", info, ok, err)
				}
				if since := time.Since(info.Start); since < -2*time.Second || since > time.Minute {
					t.Errorf("start %v is not about now", info.Start)
				}
				if k.kind == gitlock.KindCommand && info.Limit != gitlock.CommandLimit {
					t.Errorf("limit = %v, want %v", info.Limit, gitlock.CommandLimit)
				}
				if res, err := locks.ForceRelease(ctx, "doc", info.Token, ""); err != nil || res.Released == nil {
					t.Fatalf("force-release: %+v %v", res, err)
				}

				update := githost.RefUpdate{Name: branch, Old: githost.At(c1), New: githost.At(commit("two"))}
				_, err = h.Commit(ctx, gitlock.Write{Branch: &update})
				wantCode(t, err, k.lost)
				if got, err := host.ReadRefs(ctx, branch); err != nil || got[branch] != githost.At(c1) {
					t.Fatalf("branch = %v %v, want it unmoved", got, err)
				}

				h2, _, err := locks.Acquire(ctx, request("doc", k.kind))
				if err != nil {
					t.Fatal(err)
				}
				res, err := h2.Commit(ctx, gitlock.Write{Branch: &update})
				if err != nil || res.Outcome != gitlock.Applied {
					t.Fatalf("commit: %+v %v", res, err)
				}
				if infos, err := locks.List(ctx); err != nil || len(infos) != 0 {
					t.Fatalf("list after settle: %v %v", infos, err)
				}
			})
		}
	}
}

func testVerify(t *testing.T, hk hostKind) {
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
			h := f.acquire("doc", k.kind)
			if err := h.Verify(ctx); err != nil {
				t.Errorf("verify a held lock: %v", err)
			}
			if _, err := f.locks.ForceRelease(ctx, "doc", h.Token(), ""); err != nil {
				t.Fatal(err)
			}
			wantCode(t, h.Verify(ctx), k.lost)
			other := f.acquire("doc", gitlock.KindCheckout)
			wantCode(t, h.Verify(ctx), k.lost)
			if err := other.Verify(ctx); err != nil {
				t.Errorf("verify the new holder: %v", err)
			}
		})
	}
}

func TestVerify(t *testing.T) { eachHost(t, testVerify) }

func testCheckFree(t *testing.T, hk hostKind) {
	ctx := context.Background()
	f := newFixture(t, hk, gitlock.Vocabulary{}, nil)
	if err := f.locks.CheckFree(ctx, "doc", ""); err != nil {
		t.Errorf("an absent lock: %v", err)
	}
	f.acquire("command", gitlock.KindCommand)
	if err := f.locks.CheckFree(ctx, "command", ""); err != nil {
		t.Errorf("a command lock: %v", err)
	}
	f.acquire("doc", gitlock.KindCheckout)
	err := f.locks.CheckFree(ctx, "doc", "store:doc")
	wantCode(t, err, gitlock.CodeLocked)
	if !strings.Contains(err.Error(), "store:doc") {
		t.Errorf("error = %v, want the label in it", err)
	}
}

func TestCheckFree(t *testing.T) { eachHost(t, testCheckFree) }
