package githost_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/githost"
)

var sig = githost.Signature{Name: "test", Email: "test@example.com", When: time.Unix(1700000000, 0).UTC()}

// events records trace events.
type events struct {
	mu   sync.Mutex
	list []githost.Event
}

func (e *events) trace(ev githost.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, ev)
}

func (e *events) names() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var names []string
	for _, ev := range e.list {
		names = append(names, ev.Name)
	}
	return names
}

func mustCommit(t *testing.T, h *githost.Host, spec githost.CommitSpec) string {
	t.Helper()
	id, cost, err := h.CreateCommit(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if cost.HostWrites == 0 {
		t.Errorf("create commit cost %+v counts no write", cost)
	}
	return id
}

func mustApply(t *testing.T, h *githost.Host, tx githost.Transaction) githost.Result {
	t.Helper()
	res, err := h.Transact(t.Context(), tx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != githost.Applied {
		t.Fatalf("outcome %s, want applied", res.Outcome)
	}
	return res
}

func create(name, id string) githost.RefUpdate {
	return githost.RefUpdate{Name: name, Old: githost.Absent(), New: githost.At(id)}
}

func TestMemoryClockDatesCommits(t *testing.T) {
	m := githost.NewMemory(nil)
	h := githost.New(m)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m.SetClock(func() time.Time { return now })
	if got, err := h.Clock(t.Context()); err != nil || !got.Equal(now) {
		t.Errorf("clock = %s, %v; want %s", got, err, now)
	}
	now = now.Add(time.Hour)
	id := mustCommit(t, h, githost.CommitSpec{Message: "lock\n", Author: githost.Signature{Name: "a", Email: "a@example.com"}})
	mustApply(t, h, githost.Transaction{Updates: []githost.RefUpdate{create("refs/locks/a", id)}})
	c, ok, err := h.ReadRefCommit(t.Context(), "refs/locks/a")
	if err != nil || !ok {
		t.Fatalf("read ref commit: %t, %v", ok, err)
	}
	if !c.Committer.When.Equal(now) || !c.Author.When.Equal(now) || c.Committer.Name != "a" || c.Message != "lock\n" || c.ID != id {
		t.Errorf("commit %+v, want dated %s by the host clock, committed by the author", c, now)
	}
	if _, ok, err := h.ReadRefCommit(t.Context(), "refs/locks/b"); ok || err != nil {
		t.Errorf("absent ref commit: %t, %v; want not found", ok, err)
	}
}

func TestMemoryLatency(t *testing.T) {
	var rec events
	m := githost.NewMemory(rec.trace)
	h := githost.New(m)
	id := mustCommit(t, h, githost.CommitSpec{Author: sig})
	m.SetLatency(30 * time.Millisecond)
	before := time.Now()
	if _, err := h.ReadRefs(t.Context(), "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if len(rec.list) != 2 || rec.list[1].Start.Before(before) || rec.list[1].Duration < 30*time.Millisecond {
		t.Fatalf("events %v, want a commit then one read of at least 30ms", rec.names())
	}

	m.SetLatency(time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	// The transaction is cut short during its latency and never performed.
	// The read-back, detached from the expired context, finds the ref
	// unchanged, and the passed deadline ends the call as UPSTREAM_ERROR.
	// Dropping the latency once the context ends only speeds the read-back.
	go func() { <-ctx.Done(); m.SetLatency(0) }()
	_, err := h.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{create("refs/heads/main", id)}})
	if p := fault.Payload(err); p.Code != "UPSTREAM_ERROR" {
		t.Errorf("transaction outliving its context: %v; want UPSTREAM_ERROR", err)
	}
	if names := rec.names(); len(names) != 3 || names[2] != "memory read refs" {
		t.Errorf("events %v: want the cut-short transaction untraced and one read-back traced", names)
	}
	m.SetLatency(0)
	if got, err := h.ReadRefs(t.Context(), "refs/heads/main"); err != nil || !got["refs/heads/main"].IsAbsent() {
		t.Errorf("main = %v, %v; want absent: the cut-short transaction must not apply", got, err)
	}
}

func TestMemoryReadBlob(t *testing.T) {
	m := githost.NewMemory(nil)
	h := githost.New(m)
	tree := m.PutTree(map[string][]byte{"docs/a.md": []byte("hello")})
	id := mustCommit(t, h, githost.CommitSpec{Tree: tree, Author: sig})
	if b, ok, err := h.ReadBlob(t.Context(), id, "docs/a.md"); err != nil || !ok || string(b) != "hello" {
		t.Errorf("blob = %q, %t, %v; want hello", b, ok, err)
	}
	if _, ok, err := h.ReadBlob(t.Context(), id, "docs/b.md"); err != nil || ok {
		t.Errorf("missing path: %t, %v; want not found", ok, err)
	}
	if _, ok, err := h.ReadBlob(t.Context(), tree, "docs/a.md"); err != nil || ok {
		t.Errorf("missing commit: %t, %v; want not found", ok, err)
	}
}

func TestMemoryNeedsObjectsOnHost(t *testing.T) {
	m := githost.NewMemory(nil)
	h := githost.New(m)
	id := mustCommit(t, h, githost.CommitSpec{Author: sig})
	unknown := "1234567890123456789012345678901234567890"

	_, err := h.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: t.TempDir(), Commit: unknown},
		Updates: []githost.RefUpdate{create("refs/heads/main", unknown)},
	})
	if p := fault.Payload(err); p.Code != "BAD_REQUEST" {
		t.Errorf("send of an unknown commit: %v, want BAD_REQUEST", err)
	}
	res := mustApply(t, h, githost.Transaction{
		Send:    &githost.Send{From: t.TempDir(), Commit: id},
		Updates: []githost.RefUpdate{create("refs/heads/main", id)},
	})
	if res.Written != id {
		t.Errorf("written = %q, want %s", res.Written, id)
	}
}

func TestMemoryFirstPush(t *testing.T) {
	m := githost.NewMemory(nil)
	h := githost.New(m)
	first := mustCommit(t, h, githost.CommitSpec{Message: "first", Author: sig})
	second := mustCommit(t, h, githost.CommitSpec{Message: "second", Author: sig})
	push := githost.FirstPush{From: t.TempDir(), Ref: "refs/heads/main", Commit: first, Expected: githost.Absent()}
	if res, err := h.PushFirstContent(t.Context(), push); err != nil || res.Outcome != githost.Applied || res.Written != first {
		t.Fatalf("first push: %+v, %v; want applied", res, err)
	}
	push.Commit = second
	res, err := h.PushFirstContent(t.Context(), push)
	if err != nil || res.Outcome != githost.Lost || res.Refs[0].Observed != githost.At(first) {
		t.Errorf("stale push: %+v, %v; want lost, observing the first", res, err)
	}
}

func TestMemoryRepository(t *testing.T) {
	m := githost.NewMemory(nil)
	h := githost.New(m)
	if info, err := h.RepoInfo(t.Context()); err != nil || info != (githost.RepoInfo{DefaultBranch: "main", Visibility: githost.VisibilityPrivate}) {
		t.Errorf("repo info %+v, %v", info, err)
	}
	for name, err := range map[string]error{
		"clone":         h.Clone(t.Context(), t.TempDir()),
		"fetch commits": h.FetchCommits(t.Context(), t.TempDir(), []string{strings.Repeat("1", 40)}),
		"fetch objects": h.FetchObjects(t.Context(), t.TempDir(), []string{strings.Repeat("1", 40)}),
	} {
		if err == nil || !strings.Contains(err.Error(), "the in-memory host has no git repository") {
			t.Errorf("%s = %v, want an error saying there is no git repository", name, err)
		}
	}
	if cost, err := h.ProbeWrite(t.Context()); err != nil || cost != (githost.Cost{HostRequests: 1, HostWrites: 1}) {
		t.Errorf("probe write: %+v, %v", cost, err)
	}
	id := mustCommit(t, h, githost.CommitSpec{Author: sig})
	mustApply(t, h, githost.Transaction{Updates: []githost.RefUpdate{
		create("refs/locks/b", id), create("refs/locks/a", id), create("refs/heads/main", id),
	}})
	refs, err := h.ListRefs(t.Context(), "refs/locks/")
	if err != nil || len(refs) != 2 || refs[0].Name != "refs/locks/a" || refs[1].Name != "refs/locks/b" {
		t.Errorf("locks %v, %v; want a and b in order", refs, err)
	}
}

func TestMemoryEndedContextIsNotPerformed(t *testing.T) {
	var rec events
	m := githost.NewMemory(rec.trace)
	id, _, err := m.CreateCommit(t.Context(), githost.CommitSpec{Author: sig})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx := githost.Transaction{Updates: []githost.RefUpdate{create("refs/heads/main", id)}}
	for range 50 {
		if _, _, err := m.Transact(ctx, tx); err == nil {
			t.Fatal("a transaction on an ended context succeeded")
		}
	}
	if names := rec.names(); len(names) != 1 {
		t.Errorf("events %v, want only the commit traced", names)
	}
	if got, _, err := m.ReadRefs(t.Context(), []string{"refs/heads/main"}); err != nil || !got["refs/heads/main"].IsAbsent() {
		t.Errorf("main = %v, %v; want absent", got, err)
	}
}

func TestMemoryRequestTimeout(t *testing.T) {
	var rec events
	m := githost.NewMemory(rec.trace)
	id, _, err := m.CreateCommit(t.Context(), githost.CommitSpec{Author: sig})
	if err != nil {
		t.Fatal(err)
	}
	m.SetRequestTimeout(10 * time.Millisecond)
	m.SetLatency(time.Second)
	start := time.Now()
	_, _, err = m.Transact(t.Context(), githost.Transaction{Updates: []githost.RefUpdate{create("refs/heads/main", id)}})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 500*time.Millisecond {
		t.Errorf("slow transaction: %v after %s, want cut short at the request timeout", err, time.Since(start))
	}
	m.SetLatency(0)
	if got, _, err := m.ReadRefs(t.Context(), []string{"refs/heads/main"}); err != nil || !got["refs/heads/main"].IsAbsent() || len(rec.names()) != 2 {
		t.Errorf("main = %v, %v, events %v; want absent and the timed-out request untraced", got, err, rec.names())
	}
}

func TestReadNoRefsMakesNoRequest(t *testing.T) {
	var rec events
	h := githost.New(githost.NewMemory(rec.trace))
	got, err := h.ReadRefs(t.Context())
	if err != nil || got == nil || len(got) != 0 || len(rec.names()) != 0 {
		t.Errorf("refs %v, %v, events %v; want an empty map and no request", got, err, rec.names())
	}
}

// A read that failed has no answer: an allowed one would pass for the host's.
func TestMemoryFailedPushRuleReadHasNoAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rule, err := githost.NewMemory(nil).PushRule(ctx, "refs/heads/main")
	if !errors.Is(err, context.Canceled) || rule != (githost.PushRule{}) {
		t.Errorf("push rule = %s, %v; want no answer and the context's error", rule, err)
	}
}
