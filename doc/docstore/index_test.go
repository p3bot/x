package docstore

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

func TestRecoversACorruptIndex(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, offset := range map[string]int64{"cannot be opened": 0, "damaged inside": 4096} {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				for _, store := range []string{"one", "two"} {
					b.commit(t, s, b.init(t, s, store, ""), map[string]string{idA + "-" + store + ".md": "body of " + store})
				}
				fill := func() {
					if _, err := s.Search(t.Context(), SearchRequest{Terms: "body"}); err != nil {
						t.Fatal(err)
					}
				}
				fill()
				corruptIndex(t, s, offset)
				if got := body(t, s, "one:one"); got != "body of one" {
					t.Errorf("body = %q", got)
				}
				fill()
				corruptIndex(t, s, offset)
				outcomes, err := s.Reindex(t.Context())
				if err != nil || len(outcomes) != b.total(2) || outcomes[0].Err != nil || outcomes[1].Err != nil {
					t.Errorf("Reindex = %+v, %v", outcomes, err)
				}
				page, err := s.Search(t.Context(), SearchRequest{Terms: "body"})
				if err != nil || page.Total != 2 {
					t.Errorf("search after a reindex = %+v, %v", page, err)
				}
			})
		}
	})
}

// An index of schema version 1 found rows by another rule for their path, and
// its head has not moved, so only the version tells that its rows are wrong.
func TestAnIndexOfAnOlderSchemaIsRebuiltByARead(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _ := b.metaStore(t, docformat.PolicyExclusive)
		want := metaGet(t, s, idA).Document.Row
		if len(want) == 0 {
			t.Fatal("the fixture has no row")
		}
		sqlExec(t, s, `DELETE FROM rows; PRAGMA user_version=1`)
		if got := metaGet(t, s, idA).Document.Row; !reflect.DeepEqual(got, want) {
			t.Errorf("row = %v, want %v", got, want)
		}
	})
}

// Recovery reads the version again, as a newer binary may have replaced the
// damaged file.
func TestRecoveryStopsAtANewerState(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		b.init(t, s, "one", "")
		err := s.withIndex(t.Context(), nil, coverage{pick: s.pick()}, func(*session) error {
			writeNewerState(t, s)
			return docindex.ErrCorrupt
		})
		wantCode(t, err, "UPGRADE_REQUIRED", 78)
		if !exists(t, s.layout.indexFile()) {
			t.Error("the index file was removed")
		}
	})
}

func TestSecondCorruptionIsReturned(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		b.init(t, s, "one", "")
		runs := 0
		err := s.withIndex(t.Context(), nil, coverage{pick: s.pick()}, func(*session) error {
			runs++
			return docindex.ErrCorrupt
		})
		if !errors.Is(err, docindex.ErrCorrupt) || runs != 2 {
			t.Errorf("error = %v after %d runs, want ErrCorrupt after 2", err, runs)
		}
	})
}

func TestReindexReportsEachStore(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		b.init(t, s, "good", "")
		bad := b.init(t, s, "bad", "")
		if err := os.RemoveAll(s.layout.repoDir(bad.repoKey)); err != nil {
			t.Fatal(err)
		}
		outcomes, err := s.Reindex(t.Context())
		if err != nil || len(outcomes) != b.total(2) {
			t.Fatalf("Reindex = %+v, %v", outcomes, err)
		}
		if outcomes[0].Store.Name != "bad" || outcomes[0].Err == nil || outcomes[1].Store.Name != "good" || outcomes[1].Err != nil {
			t.Errorf("outcomes = %+v", outcomes)
		}
		if !strings.Contains(outcomes[0].Err.Error(), "bad") {
			t.Errorf("failure %v does not name its store", outcomes[0].Err)
		}
		if outcomes, err = s.Reindex(t.Context(), "good"); err != nil || len(outcomes) != 1 {
			t.Errorf("Reindex(good) = %+v, %v", outcomes, err)
		}
		_, err = s.Reindex(t.Context(), "none")
		wantCode(t, err, "NOT_FOUND", 3)
	})
}

func TestListNamesAMissingRepository(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		dir := s.layout.repoDir(st.repoKey)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		_, err := s.List(t.Context(), ListRequest{})
		p := wantCode(t, err, "STORE_UNREADABLE", 78)
		wantHolds(t, "message", p.Message, "chdir "+dir+": ")
		if want := s.settings.Vocabulary.repairFix(st, dir); p.Fix != want {
			t.Errorf("fix = %q, want %q", p.Fix, want)
		}
	})
}

// Cancellation is the operation's failure, not that of the stores left.
func TestReindexStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		one := b.init(t, s, "one", "")
		b.init(t, s, "two", "")
		for _, tc := range []struct {
			name string
			// at is the store whose first git run is the last.
			at   int
			want []ReindexOutcome
		}{
			{"during the first store", 1, nil},
			{"during the second store", 2, []ReindexOutcome{{Store: one}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				heads := 0
				s := b.open(t, s.layout, s.settings, func(e githost.Event) {
					if e.Name != "git rev-parse" {
						return
					}
					if heads++; heads == tc.at {
						cancel()
					}
				})
				got, err := s.Reindex(ctx)
				if !errors.Is(err, context.Canceled) || !slices.Equal(got, tc.want) {
					t.Fatalf("Reindex = %+v, %v; want %+v and the cancellation", got, err, tc.want)
				}
				carried, _, ok := fault.Result(err)
				if ok != (tc.want != nil) || ok && !slices.Equal(carried.([]ReindexOutcome), tc.want) {
					t.Errorf("result = %+v, %v; want %+v", carried, ok, tc.want)
				}
			})
		}
	})
}

// The index can move on between a resolution and the read of the body, which
// must then come from the commit the path was found at.
func TestGetFollowsAMovedIndex(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{idA + "-plan.md": "old"})
		other := b.open(t, s.layout, s.settings, nil)

		q, err := s.parseInput(Input{Text: idA}, AcceptFind)
		if err != nil {
			t.Fatal(err)
		}
		err = s.withIndex(t.Context(), nil, coverage{pick: s.pick()}, func(ses *session) error {
			was := ses.heads[st.Key]
			now := b.commit(t, s, st, map[string]string{idA + "-plan.md": gone, idA + "-renamed.md": "new"})
			if got := body(t, other, idA); got != "new" {
				t.Errorf("the other process read %q", got)
			}
			res, lock, err := ses.settle(t.Context(), func() (Resolution, error) { return ses.resolve(t.Context(), q) })
			if err != nil {
				return err
			}
			defer func() { _ = lock.Release() }()
			if res.Document.Name != "renamed" || ses.heads[st.Key].commit != now || now == was.commit {
				t.Errorf("found %s at %s, want renamed at %s", res.Document.Name, ses.heads[st.Key], now)
			}
			return nil
		})
		if err != nil {
			t.Error(err)
		}
	})
}

// A document found in one store is no answer once another store moved, since the
// input can be the id of a document that is new there.
func TestALookupFollowsAnotherStoreThatMoved(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st, far := b.init(t, s, "scratch", ""), b.init(t, s, "far", "")
		b.commit(t, s, st, map[string]string{"benchmarks.md": "by name"})
		other := b.open(t, s.layout, s.settings, nil)
		q, err := s.parseInput(Input{Text: "benchmarks"}, AcceptFind)
		if err != nil {
			t.Fatal(err)
		}
		err = s.withIndex(t.Context(), nil, coverage{pick: s.pick()}, func(ses *session) error {
			runs := 0
			res, lock, err := ses.settle(t.Context(), func() (Resolution, error) {
				res, err := ses.resolve(t.Context(), q)
				if runs++; runs == 1 {
					if err != nil || !res.ByFragment {
						t.Errorf("first answer = %+v, %v; want the name", res, err)
					}
					b.commit(t, s, far, map[string]string{"benchmarks-real.md": "by id"})
					body(t, other, "far:real")
				}
				return res, err
			})
			if err != nil {
				return err
			}
			if res.Address.String() != "far:real" || res.ByFragment || runs != 2 {
				t.Errorf("found %s after %d runs, want far:real after 2", res.Address, runs)
			}
			return lock.Release()
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// A lookup that fails over an index that moved meanwhile is run again, and one
// that fails over an index that held still is not.
func TestAFailedLookupFollowsAMovedIndex(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		b.init(t, s, "another", "")
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		other := b.open(t, s.layout, s.settings, nil)
		q, err := s.parseInput(Input{Text: "plan"}, AcceptFind)
		if err != nil {
			t.Fatal(err)
		}
		stale := fault.CodeNotFound.New("stale", "none")
		err = s.withIndex(t.Context(), nil, coverage{pick: s.pick()}, func(ses *session) error {
			runs := 0
			res, lock, err := ses.settle(t.Context(), func() (Resolution, error) {
				if runs++; runs > 1 {
					return ses.resolve(t.Context(), q)
				}
				b.commit(t, s, st, map[string]string{idA + "-plan.md": gone, idA + "-plan-v2.md": "plan"})
				body(t, other, idA)
				return Resolution{}, stale
			})
			if err != nil {
				return err
			}
			if res.Document.Name != "plan-v2" || runs != 2 {
				t.Errorf("found %s after %d runs, want plan-v2 after 2", res.Document.Name, runs)
			}
			if err := lock.Release(); err != nil {
				return err
			}

			runs = 0
			_, _, err = ses.settle(t.Context(), func() (Resolution, error) { runs++; return Resolution{}, stale })
			if !errors.Is(err, stale) || runs != 1 {
				t.Errorf("error = %v after %d runs, want the failure after 1", err, runs)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// While a document is read, no other process can move its store's index or
// forget the store, so what the index names is in git at the commit read.
func TestAStoreHoldsStillWhileADocumentIsRead(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{idA + "-plan.md": "plan", idA + "-att-x.png": "x"})
		other := b.open(t, s.layout, s.settings, nil)
		// A hosted store's clone then holds the attachment.
		if _, err := s.GetAttachment(t.Context(), Input{Text: "scratch:plan"}, "x.png"); err != nil {
			t.Fatal(err)
		}
		err := s.withDocument(t.Context(), nil, Input{Text: "scratch:plan"}, AcceptFind, func(ses *session, res Resolution) error {
			b.commit(t, s, st, map[string]string{idA + "-att-x.png": gone, "d/" + idA + "-att-x.png": "moved"})
			for name, op := range map[string]func(context.Context) error{
				"get":    func(ctx context.Context) error { _, err := other.Get(ctx, Input{Text: "scratch:plan"}); return err },
				"forget": func(ctx context.Context) error { _, err := other.Forget(ctx, "scratch"); return err },
			} {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				if err := op(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("%s by another process = %v, want it to wait", name, err)
				}
				cancel()
			}
			att, err := ses.attachment(t.Context(), res, "x.png")
			if err != nil {
				return err
			}
			data, err := s.repo(st).blob(t.Context(), ses.heads[st.Key], att.Path)
			if err == nil && string(data) != "x" {
				t.Errorf("attachment = %q, want the one at the commit read", data)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Forget(t.Context(), "scratch"); err != nil {
			t.Errorf("the repository's lock is still held: %v", err)
		}
	})
}

func TestForgottenStoreUnderAnOpenOperation(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		err := s.withIndex(t.Context(), nil, coverage{pick: s.pick()}, func(ses *session) error {
			if _, err := s.Forget(t.Context(), "scratch"); err != nil {
				t.Fatal(err)
			}
			if err := ses.update(t.Context(), st); err == nil {
				t.Error("a forgotten store was indexed again")
			} else {
				wantCode(t, err, "NOT_FOUND", 3)
			}
			_, err := ses.moved(t.Context(), st.Key)
			return err
		})
		wantCode(t, err, "NOT_FOUND", 3)
	})
}

func TestConcurrentUse(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{idA + "-plan.md": "plan", idA + "-att-a.txt": "a"})
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Go(func() {
				var err error
				switch i % 4 {
				case 0:
					_, err = s.Get(t.Context(), Input{Text: "plan"})
				case 1:
					_, err = s.GetAttachment(t.Context(), Input{Text: "plan"}, "a.txt")
				case 2:
					_, err = s.Reindex(t.Context())
				case 3:
					_, err = s.InitLocal(t.Context(), NewLocalStore{Name: "other-" + string(rune('a'+i))})
				}
				if err != nil {
					t.Errorf("operation %d: %v", i, err)
				}
			})
		}
		wg.Wait()
	})
}

func TestTraceReachesEveryGitRun(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	var mu sync.Mutex
	names := map[string]bool{}
	s, err := New(Options{Kind: testKind, Layout: s.layout, Settings: s.settings, Git: gitcli.ProcessEnv(), Trace: func(e githost.Event) {
		mu.Lock()
		defer mu.Unlock()
		names[e.Name] = true
	}})
	if err != nil {
		t.Fatal(err)
	}
	initStore(t, s, "scratch", "")
	for _, want := range []string{"git init", "git mktree", "git commit-tree", "git update-ref"} {
		if !names[want] {
			t.Errorf("no %s in the trace: %v", want, names)
		}
	}
}
