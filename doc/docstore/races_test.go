package docstore

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
)

// agingClock is a clock that jumps ahead once a lock is taken, as if that lock
// had already aged.
type agingClock struct {
	skew time.Duration
	aged atomic.Bool
}

// ageLocks gives s a clock that runs skew ahead of real time once a transaction
// takes a lock, which leaves a command hold that much less of its limit. Its
// after is called by the test's transaction hook.
func ageLocks(s *Stores, skew time.Duration) *agingClock {
	c := &agingClock{skew: skew}
	s.now = func() time.Time {
		if c.aged.Load() {
			return time.Now().Add(c.skew)
		}
		return time.Now()
	}
	return c
}

func (c *agingClock) after(tx githost.Transaction) {
	if slices.ContainsFunc(tx.Updates, func(u githost.RefUpdate) bool {
		return strings.HasPrefix(u.Name, "refs/locks/") && !u.New.IsAbsent()
	}) {
		c.aged.Store(true)
	}
}

// A wait that outlasts the hold's deadline starts no other write.
func TestOneShotPastItsDeadline(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		clock := ageLocks(s, 47*time.Second)
		writes := 0
		s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			defer clock.after(tx)
			if movesBranch(tx) {
				writes++
				commitDocs(t, s, st, map[string]string{"notes/elsewhere.txt": time.Now().String()})
			}
			return call()
		}})
		s.sleep = func(context.Context, time.Duration) error {
			time.Sleep(2500 * time.Millisecond)
			return nil
		}
		_, err := s.set(t, idA, "status", "accepted")()
		if p := wantCode(t, err, "CONTENDED", 75); !strings.Contains(p.Message, "time limit of its lock") || writes > 1 {
			t.Errorf("message = %q after %d writes", p.Message, writes)
		}
		wantNothingLeft(t, s, st)
	})
}

func TestMetadataOfADocumentDeletedMeanwhile(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		meanwhile(s, func() { commitDocs(t, s, st, map[string]string{planFile: gone}) })
		_, err := s.set(t, idA, "status", "accepted")()
		wantCode(t, err, "DELETED_AT_HEAD", 5)
		wantNothingLeft(t, s, st)
	})
}

// A checkout that ends before a change is staged in it is looked for again.
func TestStagingInACheckoutThatEnded(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _ := b.metaStore(t, docformat.PolicyOptimistic)
		co := checkOut(t, s, "plan")
		tgt, err := s.target(t.Context(), newReading(), Input{Text: idA})
		if err != nil || tgt.live == nil {
			t.Fatalf("target = %+v, %v", tgt, err)
		}
		if _, err := s.Discard(t.Context(), co.Path); err != nil {
			t.Fatal(err)
		}
		var out Written
		again, err := s.stageWrite(t.Context(), newReading(), tgt, rowWrite{}, &out)
		if !again || err != nil {
			t.Errorf("again = %v, %v", again, err)
		}
	})
}

func TestUnresolvedReleases(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _ := b.metaStore(t, docformat.PolicyExclusive)
		// Only the writes after the lock is taken go unanswered.
		taken := false
		s.hook(hooks{
			transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
				if !taken {
					taken = true
					return call()
				}
				return "", githost.Usage{}, context.DeadlineExceeded
			},
			readRefs: func() error {
				if taken {
					return context.DeadlineExceeded
				}
				return nil
			},
		})
		out, err := s.set(t, idA, "status", "accepted")()
		p := wantCode(t, err, "UPSTREAM_ERROR", 75)
		if !strings.Contains(p.Message, "the command lock on scratch:notes/plan may be held") || out.Commit != "" {
			t.Errorf("message = %q, out = %+v", p.Message, out)
		}
		released, err := s.ForceRelease(t.Context(), Input{Text: idA})
		wantCode(t, err, "UPSTREAM_ERROR", 75)
		if released.Lock != nil {
			t.Errorf("released = %+v", released)
		}
	})
}

// A commit that landed is reported even when the index could not follow it.
func TestWriteReportsAnUncleanEnd(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			id, usage, err := call()
			if movesBranch(tx) {
				writeFile(t, s.layout.versionFile(), "99\n")
			}
			return id, usage, err
		}})
		out, err := s.set(t, idA, "status", "accepted")()
		p := wantCode(t, err, "UPGRADE_REQUIRED", 78)
		v, _, ok := fault.Result(err)
		if out.Commit != headOf(t, s, st) || out.Outcome != WriteCommitted || !strings.Contains(p.Message, out.Commit) || !ok || v.(Written).Commit != out.Commit {
			t.Errorf("out = %+v, %v", out, err)
		}
	})
}

func TestMoveOntoADifferentAttachment(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.movable(t)
		commitDocs(t, s, st, map[string]string{"live/" + idA + "-att-x.png": "another"})
		_, err := s.Move(t.Context(), Input{Text: idA}, "scratch:live/plan", nil)
		wantCode(t, err, "CONFLICT", 5)
		wantNothingLeft(t, s, st)
	})
}

func TestStagedBuiltinsKeepTheirPlace(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		checkOut(t, s, "other")
		write(t, s, st, WriteStaged, func() (Written, error) { return s.AddAliases(t.Context(), Input{Text: idB}, "old-1") })
		var got []string
		for _, f := range metaGet(t, s, idB).Fields[:3] {
			got = append(got, f.Name)
		}
		if !slices.Equal(got, []string{"order", "aliases", "status"}) {
			t.Errorf("fields = %v", got)
		}
	})
}

func TestConflictDetails(t *testing.T) {
	t.Parallel()
	err := errRowConflict("scratch:plan", "fix it", []FieldConflict{
		{Field: "status", Staged: docformat.StringValue("a\nb")},
		{Field: "tags", Head: docformat.StringListValue("x")},
	})
	p := wantCode(t, amend(err, [2]string{"kept", "checkout"}), "ROW_CONFLICT", 5)
	want := [][2]string{
		{"fields", "status,tags"}, {"status", `head none, staged "a\nb"`}, {"tags", `head ["x"], staged none`}, {"kept", "checkout"},
	}
	if !slices.Equal(p.Details, want) {
		t.Errorf("details = %v", p.Details)
	}
}
