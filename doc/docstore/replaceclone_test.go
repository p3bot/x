package docstore

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/internal/gittest"
)

// replaceClone replaces the clone of a store, and fails the test when it cannot.
func replaceClone(t *testing.T, s *Stores, store string) ReplacedClone {
	t.Helper()
	out, err := s.ReplaceClone(t.Context(), store)
	if err != nil {
		t.Fatalf("ReplaceClone(%s): %v", store, err)
	}
	return out
}

// wantNoLeftovers asserts that only the repositories in use are kept.
func wantNoLeftovers(t *testing.T, s *Stores, want int) {
	t.Helper()
	if entries, err := os.ReadDir(s.layout.reposDir()); err != nil || len(entries) != want {
		t.Errorf("the repositories directory holds %v, %v; want %d", entries, err, want)
	}
}

func TestReplaceCloneKeepsWhatTheStoresHave(t *testing.T) {
	t.Parallel()
	for name, damage := range map[string]func(t *testing.T, dir string){
		"gone": func(t *testing.T, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		},
		"lost head": func(t *testing.T, dir string) { loseObject(t, dir, "HEAD") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, s, team, crew, _ := twins(t)
			ctx := t.Context()
			if _, err := s.SetAlias(ctx, "crew", "c"); err != nil {
				t.Fatal(err)
			}
			saveSettings(t, s, "crew", func(set *StoreSettings) { set.ReadOnly = new(true) })
			co := checkOut(t, s, "team:notes/plan")
			write(t, s, team, WriteStaged, s.set(t, "team:notes/plan", "status", "accepted"))
			writeFile(t, co.Path, "mine\n")
			hostCommit(t, b, team, map[string]string{"notes/" + idB + "-other.md": "theirs\n"})
			registry := snapshot(t, s.layout)[s.layout.registryFile()]
			damage(t, s.layout.repoDir(team.repoKey))

			_, err := s.repo(crew).head(ctx)
			if fix := wantCode(t, err, "STORE_UNREADABLE", 78).Fix; fix != "replace the clone: run kb store reclone crew, which keeps the settings, aliases, and checkouts of its stores on this machine" {
				t.Errorf("fix = %q", fix)
			}
			if out := replaceClone(t, s, "crew"); out.Store.Key != crew.Key || out.Path != s.layout.repoDir(team.repoKey) || out.MovedFrom != (Repo{}) {
				t.Errorf("ReplaceClone = %+v", out)
			}
			wantNoLeftovers(t, s, 1)
			if got := snapshot(t, s.layout)[s.layout.registryFile()]; got != registry {
				t.Errorf("registry = %s, want it as it was: %s", got, registry)
			}

			// All that the checkout reads is in the clone, and so is what a read serves.
			b.down(true)
			if d, err := s.Diff(ctx, co.Path); err != nil {
				t.Errorf("Diff = %+v, %v", d, err)
			}
			if got := body(t, s, "team:notes/other"); got != "theirs\n" {
				t.Errorf("other = %q", got)
			}
			b.down(false)
			checkIn(t, s, co.Path)
			if got := committed(t, s, team, planFile); got != "mine" {
				t.Errorf("plan = %q", got)
			}
			wantHolds(t, "row", committed(t, s, team, rowPath(t, idA)), "accepted")
			if locks := locksOf(t, s, team); len(locks) != 0 {
				t.Errorf("locks = %v", locks)
			}
		})
	}
}

// A process that died between the two renames leaves no clone in place.
func TestReplaceCloneFinishesAnInterruptedOne(t *testing.T) {
	t.Parallel()
	_, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	dir := s.layout.repoDir(st.repoKey)
	if err := os.Rename(dir, filepath.Join(s.layout.reposDir(), cloneDirPrefix+"1-old")); err != nil {
		t.Fatal(err)
	}
	replaceClone(t, s, "team")
	if got := body(t, s, "plan"); got != planText {
		t.Errorf("plan = %q", got)
	}
	wantNoLeftovers(t, s, 2)
}

func TestSwapDirsPutsTheOldOneBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	to, old := filepath.Join(dir, "to"), filepath.Join(dir, "old")
	writeFile(t, filepath.Join(to, "f"), "kept")
	if err := swapDirs(filepath.Join(dir, "none"), to, old); err == nil {
		t.Error("no error for a clone that is not there")
	}
	if !exists(t, filepath.Join(to, "f")) || exists(t, old) {
		t.Error("the old directory is not back in its place")
	}
}

// Another process checks a document out, and syncs, while the clone is made.
func TestReplaceCloneHoldsACheckoutMadeMeanwhile(t *testing.T) {
	t.Parallel()
	b, s, st, clock := hostedTeam(t, docformat.PolicyExclusive, nil)
	other := b.open(t, s.layout, s.settings, nil)
	other.now = clock.now
	started := clock.now()
	var co Checkout
	fetches := 0
	s.hook(hooks{fetch: func(_ []string, call func() error) error {
		if fetches++; fetches == 1 {
			clock.add(time.Minute)
			co = checkOut(t, other, "plan")
			if out, err := other.Sync(t.Context()); err != nil || out[0].Err != nil {
				t.Errorf("Sync = %+v, %v", out, err)
			}
		}
		return call()
	}})
	replaceClone(t, s, "team")
	if co.Path == "" {
		t.Fatal("the hook did not run")
	}
	if got := lastSync(t, s, st).Synced; got.After(started) {
		t.Errorf("synced = %s, after the clone was begun at %s", got, started)
	}
	b.down(true)
	if _, err := s.Diff(t.Context(), co.Path); err != nil {
		t.Errorf("Diff: %v", err)
	}
	b.down(false)
	writeFile(t, co.Path, "mine\n")
	checkIn(t, s, co.Path)
}

// rewriteHost replaces the branch on the host by one commit with no history, and
// drops all else that the host held.
func rewriteHost(t *testing.T, b *backend, st Store) {
	t.Helper()
	dir := b.host.repo(st.Repo.Owner).Dir()
	commitTo(t, dir, map[string]string{docformat.StoreDir + "/" + planFile: "rewritten\n"})
	root := gittest.RunInput(t, dir, "", "commit-tree", "HEAD^{tree}", "-m", "rewritten")
	gittest.Run(t, dir, "update-ref", "HEAD", root)
	gittest.Run(t, dir, "-c", "gc.reflogExpire=now", "gc", "--quiet", "--prune=now")
}

func TestReplaceCloneRefusesWhatACheckoutWouldLose(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	co := checkOut(t, s, "plan")
	rewriteHost(t, b, st)
	before := snapshot(t, s.layout)
	_, err := s.ReplaceClone(t.Context(), "team")
	p := wantCode(t, err, "CHECKED_OUT", 5)
	wantHolds(t, "message", p.Message, "is not replaced", co.Base)
	wantInOrder(t, p.Fix, co.Path, "if this session holds it", "copy its files elsewhere", "run kb discard "+co.Path,
		"then run the command again", "otherwise report it to the user")
	if _, _, ok := fault.Result(err); ok {
		t.Error("the error carries a result, as if the clone was replaced")
	}
	wantSnapshot(t, s, before, snapshot(t, s.layout))

	// The fix works, also on a clone that is gone.
	if err := os.RemoveAll(s.layout.repoDir(st.repoKey)); err != nil {
		t.Fatal(err)
	}
	if out, err := s.Discard(t.Context(), co.Path); err != nil || out.Lock != LockReleased || len(locksOf(t, s, st)) != 0 {
		t.Fatalf("Discard = %+v, %v; want the lock released", out, err)
	}
	replaceClone(t, s, "team")
	if got := body(t, s, "plan"); got != "rewritten\n" {
		t.Errorf("plan = %q", got)
	}
}

func TestReplaceCloneRefusals(t *testing.T) {
	t.Parallel()
	t.Run("local", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		st := initStore(t, s, "scratch", "")
		_, err := s.ReplaceClone(t.Context(), "scratch")
		wantHolds(t, "message", wantCode(t, err, "INVALID_ARGUMENT", 2).Message, "only copy", s.layout.repoDir(st.repoKey))
		if !exists(t, s.layout.repoDir(st.repoKey)) {
			t.Error("the store's only copy is gone")
		}
	})
	for name, tc := range map[string]struct {
		change func(t *testing.T, b *backend, s *Stores, st Store)
		code   string
		exit   int
	}{
		"unreachable": {func(_ *testing.T, b *backend, _ *Stores, _ Store) { b.down(true) }, "UPSTREAM_ERROR", 69},
		"fetch fails": {func(_ *testing.T, _ *backend, s *Stores, _ Store) {
			s.hook(hooks{fetch: func([]string, func() error) error { return errors.New("cut off") }})
		}, "UPSTREAM_ERROR", 69},
		"another repository": {func(t *testing.T, b *backend, _ *Stores, st Store) {
			b.host.add(t, st.Repo.Owner, st.Repo.Name, map[string]string{configPath: teamConfig})
		}, "REPO_REPLACED", 78},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
			tc.change(t, b, s, st)
			before := snapshot(t, s.layout)
			_, err := s.ReplaceClone(t.Context(), "team")
			if err == nil {
				t.Fatal("no error")
			}
			if p := fault.Payload(err); p.Code != tc.code {
				t.Errorf("error = %v, code %s, want %s", err, p.Code, tc.code)
			}
			wantSnapshot(t, s, before, snapshot(t, s.layout))
		})
	}
}

func TestReplaceCloneFollowsAMovedRepository(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	b.host.move(st, movedRepo(st))
	out := replaceClone(t, s, "team")
	if out.MovedFrom != st.Repo || out.Store.Repo != movedRepo(st) {
		t.Errorf("ReplaceClone = %+v, want the move from %s", out, st.Repo)
	}
	if got := registered(t, s)[0].Repo; got != movedRepo(st) {
		t.Errorf("entry = %s", got)
	}
}

// The clone is good, though the store in it is not.
func TestReplaceCloneOfAnInvalidConfigIsDone(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	head := hostCommit(t, b, st, map[string]string{docformat.ConfigFile: "nonsense {"})
	out, err := s.ReplaceClone(t.Context(), "team")
	p := wantCode(t, err, "STORE_CONFIG_INVALID", 78)
	wantHolds(t, "message", p.Message, "the clone of store team is replaced")
	if got, _, ok := fault.Result(err); !ok || got != any(out) || out.Store != st {
		t.Errorf("result = %+v, %v; want %+v", got, ok, out)
	}
	if got := headOf(t, s, st); got != head {
		t.Errorf("head = %s, want %s", got, head)
	}
	wantNoLeftovers(t, s, 1)
}

func TestReplaceCloneFetchesOnlyWhatIsRead(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	checkOut(t, s, "plan")
	need := b.blobs(t, s, st, docformat.ConfigFile, planFile, rowPath(t, idA), "notes/"+idA+"-att-x.txt")
	fetches := recordFetches(s, nil)
	replaceClone(t, s, "team")
	if len(fetches.all) == 0 || !slices.Equal(fetches.all[0], need) {
		t.Errorf("fetched %v, want first %v", fetches.all, need)
	}
	seen := map[string]bool{}
	for _, id := range slices.Concat(fetches.all...) {
		if seen[id] {
			t.Errorf("%s is fetched twice: %v", id, slices.Collect(maps.Keys(seen)))
		}
		seen[id] = true
	}
}
