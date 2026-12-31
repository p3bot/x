package docstore

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

func checkOut(t *testing.T, s *Stores, input string) Checkout {
	t.Helper()
	co, err := s.Checkout(t.Context(), Input{Text: input})
	if err != nil {
		t.Fatalf("Checkout(%s): %v", input, err)
	}
	return co
}

func checkIn(t *testing.T, s *Stores, path string) CheckedIn {
	t.Helper()
	out, err := s.Checkin(t.Context(), path)
	if err != nil {
		t.Fatalf("Checkin(%s): %v", path, err)
	}
	return out
}

func configWith(name string, policy docformat.Policy, extra string) string {
	return declared + "name: \"" + name + "\"\npolicy: default: \"" + string(policy) + "\"\nfields: {" + extra + "}\n"
}

// headOf returns the store's content branch in its repository on this machine,
// which is the clone of a hosted store.
func headOf(t *testing.T, s *Stores, st Store) string {
	t.Helper()
	return gittest.Run(t, s.layout.repoDir(st.repoKey), "rev-parse", "HEAD")
}

// tipOf returns the store's content branch on its host.
func tipOf(t *testing.T, s *Stores, st Store) string {
	t.Helper()
	return gittest.Run(t, hostDir(t, s, st), "rev-parse", "HEAD")
}

// committed is the file at path, relative to the store's directory, at the head of the
// store's host.
func committed(t *testing.T, s *Stores, st Store, path string) string {
	t.Helper()
	out, err := gittest.RunErr(t, hostDir(t, s, st), "cat-file", "blob", "HEAD:"+st.at("").path(path))
	if err != nil {
		return gone
	}
	return out
}

// lockRef is the ref of a store's lock.
func lockRef(st Store, id string) string { return "refs/locks/" + st.Name + "/" + id }

// locksOf lists the ids of a store's locks, and fails for a lock of no store of its
// repository, which no command would see.
func locksOf(t *testing.T, s *Stores, st Store) []string {
	t.Helper()
	reg, err := s.readRegistry()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, ref := range strings.Fields(gittest.Run(t, hostDir(t, s, st), "for-each-ref", "--format=%(refname)", "refs/locks")) {
		if id, ok := strings.CutPrefix(ref, lockRef(st, "")); ok {
			ids = append(ids, id)
		} else if !slices.ContainsFunc(reg.inRepo(st.repoKey), func(o Store) bool { return strings.HasPrefix(ref, lockRef(o, "")) }) {
			t.Errorf("%s is no lock of store %s, nor of another of its repository", ref, st.Name)
		}
	}
	return ids
}

func forceRelease(t *testing.T, s *Stores, st Store, id string) {
	t.Helper()
	gittest.Run(t, hostDir(t, s, st), "update-ref", "-d", lockRef(st, id))
}

// stateOf lists what a store's checkouts keep: records, claims, and copies.
func stateOf(t *testing.T, s *Stores, st Store) []string {
	t.Helper()
	var out []string
	for _, root := range []string{s.layout.checkoutsDir(st.Key), s.layout.claimsDir(st.Key), filepath.Join(s.layout.copiesRoot(), st.Key), filepath.Join(s.layout.recordsDir(st.Key), "staged")} {
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err == nil && !d.IsDir() {
				out = append(out, p)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func wantNothingLeft(t *testing.T, s *Stores, st Store) {
	t.Helper()
	if left := append(stateOf(t, s, st), locksOf(t, s, st)...); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func filesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(b)
	}
	return out
}

// hooks changes how a store's repository answers its transactions.
type hooks struct {
	githost.Driver
	// transact replaces a transaction; call runs the real one.
	transact func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error)
	readRefs func() error
	// push replaces a first push; call runs the real one.
	push func(call func() (githost.Usage, error)) (githost.Usage, error)
	// readLock fails the read of a lock.
	readLock func() error
	// fetch replaces a fetch of objects; call runs the real one.
	fetch func(ids []string, call func() error) error
	// repoInfo and fetchCommits run before the read of the repository and a
	// fetch of commits, and fail them with an error.
	repoInfo, fetchCommits func() error
	// probeWrite fails the write probe with an error.
	probeWrite func() error
	// pushRule replaces the read of a branch's push rule; call runs the real one.
	pushRule func(ref string, call func() (githost.PushRule, error)) (githost.PushRule, error)
}

func (h hooks) ProbeWrite(ctx context.Context) (githost.Usage, error) {
	if h.probeWrite != nil {
		if err := h.probeWrite(); err != nil {
			return githost.Usage{}, err
		}
	}
	return h.Driver.ProbeWrite(ctx)
}

func (h hooks) PushRule(ctx context.Context, ref string) (githost.PushRule, error) {
	call := func() (githost.PushRule, error) { return h.Driver.PushRule(ctx, ref) }
	if h.pushRule == nil {
		return call()
	}
	return h.pushRule(ref, call)
}

func (h hooks) RepoInfo(ctx context.Context) (githost.RepoInfo, error) {
	if h.repoInfo != nil {
		if err := h.repoInfo(); err != nil {
			return githost.RepoInfo{}, err
		}
	}
	return h.Driver.RepoInfo(ctx)
}

func (h hooks) FetchCommits(ctx context.Context, dir string, ids []string) error {
	if h.fetchCommits != nil {
		if err := h.fetchCommits(); err != nil {
			return err
		}
	}
	return h.Driver.FetchCommits(ctx, dir, ids)
}

func (h hooks) FetchObjects(ctx context.Context, dir string, ids []string) error {
	call := func() error { return h.Driver.FetchObjects(ctx, dir, ids) }
	if h.fetch == nil {
		return call()
	}
	return h.fetch(ids, call)
}

func (h hooks) Transact(ctx context.Context, tx githost.Transaction) (string, githost.Usage, error) {
	call := func() (string, githost.Usage, error) { return h.Driver.Transact(ctx, tx) }
	if h.transact == nil {
		return call()
	}
	return h.transact(tx, call)
}

func (h hooks) ReadRefs(ctx context.Context, names []string) (map[string]githost.RefValue, githost.Usage, error) {
	if h.readRefs != nil {
		if err := h.readRefs(); err != nil {
			return nil, githost.Usage{}, err
		}
	}
	return h.Driver.ReadRefs(ctx, names)
}

func (h hooks) PushFirstContent(ctx context.Context, p githost.FirstPush) (githost.Usage, error) {
	call := func() (githost.Usage, error) { return h.Driver.PushFirstContent(ctx, p) }
	if h.push == nil {
		return call()
	}
	return h.push(call)
}

func (h hooks) ReadRefCommit(ctx context.Context, name string) (githost.Commit, bool, error) {
	if h.readLock != nil {
		if err := h.readLock(); err != nil {
			return githost.Commit{}, false, err
		}
	}
	return h.Driver.ReadRefCommit(ctx, name)
}

func (s *Stores) hook(h hooks) {
	s.wrapDriver = func(d githost.Driver) githost.Driver { h.Driver = d; return h }
}

func (s *Stores) unhook() { s.wrapDriver = func(d githost.Driver) githost.Driver { return d } }

// movesBranch reports whether a transaction writes content.
func movesBranch(tx githost.Transaction) bool {
	return slices.ContainsFunc(tx.Updates, func(u githost.RefUpdate) bool { return strings.HasPrefix(u.Name, "refs/heads/") })
}

func TestCheckoutAndCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			t.Run(string(policy), func(t *testing.T) {
				s := b.stores(t)
				s.settings.CommitPrefix = "kb: "
				st := b.policyStore(t, s, "scratch", policy)
				commitDocs(t, s, st, map[string]string{
					"notes/" + idA + "-plan.md": "plan\n", "notes/" + idA + "-att-x.png": "x", "notes/" + idA + "-att-old.txt": "old",
					"notes/" + idB + "-other.md": "other\n", "main.go": "ignored",
				})
				base := tipOf(t, s, st)
				co := checkOut(t, s, "plan")
				wantDir := filepath.Join(s.layout.AgentRoot, "checkouts", st.Key, idA, co.Ckid)
				if co.Path != filepath.Join(wantDir, idA+"-plan.md") || co.Base != base || co.Policy != policy ||
					co.Address.String() != "scratch:notes/plan" || !co.ByFragment || co.New || co.Config {
					t.Errorf("checkout = %+v", co)
				}
				if got, want := filesIn(t, wantDir), map[string]string{
					idA + "-plan.md": "plan\n", idA + "-att-x.png": "x", idA + "-att-old.txt": "old",
				}; !maps.Equal(got, want) {
					t.Errorf("copy = %v, want %v", got, want)
				}
				wantLocks := 0
				if policy == docformat.PolicyExclusive {
					wantLocks = 1
				}
				if got := locksOf(t, s, st); len(got) != wantLocks {
					t.Errorf("locks = %v", got)
				}

				got, err := s.Get(t.Context(), Input{Text: "plan"})
				if err != nil || got.Live == nil || got.Live.Path != co.Path {
					t.Errorf("Get's live checkout = %+v, %v", got.Live, err)
				}

				writeFile(t, co.Path, "edited\n")
				writeFile(t, filepath.Join(wantDir, idA+"-att-x.png"), "new x")
				writeFile(t, filepath.Join(wantDir, idA+"-att-y.png"), "y")
				if err := os.Remove(filepath.Join(wantDir, idA+"-att-old.txt")); err != nil {
					t.Fatal(err)
				}
				out := checkIn(t, s, wantDir)
				if out.Commit != tipOf(t, s, st) || out.Unchanged || out.Address.String() != "scratch:notes/plan" ||
					!slices.Equal(out.Added, []string{idA + "-att-y.png"}) || !slices.Equal(out.Replaced, []string{idA + "-att-x.png"}) ||
					!slices.Equal(out.Removed, []string{idA + "-att-old.txt"}) || out.Cost.BranchAttempts != 1 || out.Cost.HostWrites == 0 {
					t.Errorf("checkin = %+v", out)
				}
				dir := hostDir(t, s, st)
				if got := gittest.Run(t, dir, "diff-tree", "-r", "--no-commit-id", "--name-status", "--no-renames", "main"); got !=
					"D\tscratch/notes/"+idA+"-att-old.txt\nM\tscratch/notes/"+idA+"-att-x.png\nA\tscratch/notes/"+idA+"-att-y.png\nM\tscratch/notes/"+idA+"-plan.md" {
					t.Errorf("commit changed:\n%s", got)
				}
				if got := gittest.Run(t, dir, "log", "-1", "--format=%P|%an|%ae|%cn|%s", "main"); got != base+"|Ann Author|ann@example.com|Ann Author|kb: checkin scratch:notes/plan" {
					t.Errorf("commit = %s", got)
				}
				wantNothingLeft(t, s, st)
				if got := body(t, s, "plan"); got != "edited\n" {
					t.Errorf("body = %q", got)
				}
				if entries, _ := filepath.Glob(filepath.Join(dir, "*index*")); len(entries) > 0 || exists(t, s.layout.scratchDir(st.Key)) {
					t.Errorf("an index was left: %v", entries)
				}
			})
		}
	})
}

func TestLockHolder(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		got := gittest.Run(t, hostDir(t, s, st), "log", "-1", "--format=%an %B", lockRef(st, idA))
		for _, want := range []string{"Ann Author ", `"holder":"Ann Author"`, `"host":"laptop"`, `"pid":42`, `"kind":"checkout"`} {
			if !strings.Contains(got, want) {
				t.Errorf("lock = %s, want %s in it", got, want)
			}
		}
		if co.Cost.HostWrites == 0 {
			t.Errorf("cost = %+v", co.Cost)
		}
	})
}

func TestConcurrentCheckouts(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, tc := range map[string]struct {
			policy docformat.Policy
			file   string
		}{
			"exclusive":               {docformat.PolicyExclusive, "notes/" + idA + "-plan.md"},
			"optimistic":              {docformat.PolicyOptimistic, "notes/" + idA + "-plan.md"},
			"unregistered":            {docformat.PolicyExclusive, "notes/plan.md"},
			"unregistered optimistic": {docformat.PolicyOptimistic, "notes/plan.md"},
		} {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				st := b.policyStore(t, s, "scratch", tc.policy)
				commitDocs(t, s, st, map[string]string{tc.file: "plan"})
				const n = 4
				var wg sync.WaitGroup
				cos, errs := make([]Checkout, n), make([]error, n)
				for i := range n {
					wg.Go(func() { cos[i], errs[i] = s.Checkout(t.Context(), Input{Text: "scratch:notes/plan"}) })
				}
				wg.Wait()
				won := slices.IndexFunc(errs, func(err error) bool { return err == nil })
				if won < 0 {
					t.Fatalf("no checkout succeeded: %v", errs)
				}
				for i, err := range errs {
					if i == won {
						continue
					}
					p := wantCode(t, err, "CHECKED_OUT", 5)
					// A loser can meet the winner before its copy is whole.
					if got := detail(p, "checkout_path"); got != cos[won].Path && got != filepath.Dir(cos[won].Path) || detail(p, "age") == "" {
						t.Errorf("details = %v, want %s", p.Details, cos[won].Path)
					}
				}
				got, err := s.Get(t.Context(), Input{Text: "scratch:notes/plan"})
				if err != nil || got.Live == nil || got.Live.Path != cos[won].Path {
					t.Errorf("live = %+v, %v", got.Live, err)
				}
				if recs, err := s.records(st.Key); err != nil || len(recs) != 1 {
					t.Errorf("records = %v, %v", recs, err)
				}
			})
		}
	})
}

// died stands for the end of a process.
type died struct{}

// dieAt runs op and ends it right after its nth git run, and reports whether it
// got that far. Deferred work runs, as a process's end frees its file locks, but
// no error path does.
func dieAt(t *testing.T, s *Stores, n int, op func(*Stores) error) (dead bool) {
	t.Helper()
	var mu sync.Mutex
	runs := 0
	dying, err := New(Options{
		Kind:   testKind,
		Layout: s.layout, Settings: s.settings, Git: gitcli.ProcessEnv(), Host: "laptop",
		Trace: func(githost.Event) {
			mu.Lock()
			runs++
			now := runs == n
			mu.Unlock()
			if now {
				panic(died{})
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A hosted store's host is reached as s reaches it, and its requests are not
	// git runs.
	dying.gitHub, dying.sleep = s.gitHub, s.sleep
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(died); !ok {
				panic(r)
			}
			dead = true
		}
	}()
	if err := op(dying); err != nil {
		t.Fatalf("operation that was to die at run %d failed: %v", n, err)
	}
	return false
}

func TestCheckoutThatDiesCanBeDiscarded(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, file := range map[string]string{"registered": idA + "-plan.md", "unregistered": "plan.md"} {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				st := b.init(t, s, "scratch", "")
				commitDocs(t, s, st, map[string]string{file: "plan", idA + "-att-x.png": "x"})
				body(t, s, "plan")
				checkout := func(s *Stores) error { _, err := s.Checkout(t.Context(), Input{Text: "scratch:plan"}); return err }
				withRecord := 0
				for n := 1; dieAt(t, s, n, checkout); n++ {
					list, err := s.ListCheckouts(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if len(list) > 0 {
						withRecord++
						_, err = s.Checkout(t.Context(), Input{Text: "scratch:plan"})
						if err != nil {
							if fault.Payload(err).Code != "CHECKED_OUT" {
								t.Fatalf("run %d: second checkout: %v", n, err)
							}
						}
						if !list[0].Unfinished {
							t.Errorf("run %d: listed as %+v", n, list[0])
						}
						_, err = s.Checkin(t.Context(), list[0].Path)
						wantCode(t, err, "DOCUMENT_MISSING", 2)
						_, err = s.Diff(t.Context(), list[0].Path)
						wantCode(t, err, "DOCUMENT_MISSING", 2)
						_, err = s.Attach(t.Context(), list[0].Path, filepath.Join(t.TempDir(), "x.png"), "")
						wantCode(t, err, "DOCUMENT_MISSING", 2)
						if _, err := s.Discard(t.Context(), list[0].Path); err != nil {
							t.Fatalf("run %d: discard: %v", n, err)
						}
					}
					for _, id := range locksOf(t, s, st) {
						forceRelease(t, s, st, id)
					}
					wantNothingLeft(t, s, st)
					co := checkOut(t, s, "scratch:plan")
					if _, err := s.Discard(t.Context(), co.Path); err != nil {
						t.Fatal(err)
					}
				}
				if withRecord < 5 {
					t.Errorf("only %d deaths left a record", withRecord)
				}
				list, err := s.ListCheckouts(t.Context())
				if err != nil || len(list) != 1 {
					t.Errorf("the checkout that lived: %v, %v", list, err)
				}
			})
		}
	})
}

func TestHalfCopiedCheckoutCommitsNothing(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", idA + "-att-x.png": "x"})
		co := checkOut(t, s, "plan")
		opened, err := s.openCheckout(t.Context(), co.Path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.save(opened, func(r *record) { r.Base, r.BaseDir = "", "" }); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(filepath.Dir(co.Path), idA+"-att-x.png")); err != nil {
			t.Fatal(err)
		}
		before := tipOf(t, s, st)
		_, err = s.Checkin(t.Context(), co.Path)
		if p := wantCode(t, err, "DOCUMENT_MISSING", 2); !strings.Contains(p.Fix, "discard") {
			t.Errorf("fix = %q", p.Fix)
		}
		if tipOf(t, s, st) != before {
			t.Error("the branch moved")
		}
	})
}

// A claim whose checkout recorded no lock is never taken from it.
func TestClaimWithNoTokenIsKept(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			s := b.stores(t)
			st := b.policyStore(t, s, "scratch", policy)
			commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
			co := checkOut(t, s, "plan")
			opened, err := s.openCheckout(t.Context(), co.Path)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.save(opened, func(r *record) { r.Token = "" }); err != nil {
				t.Fatal(err)
			}
			if policy == docformat.PolicyExclusive {
				forceRelease(t, s, st, idA)
			}
			before := stateOf(t, s, st)
			_, err = s.Checkout(t.Context(), Input{Text: "plan"})
			wantCode(t, err, "CHECKED_OUT", 5)
			if after := stateOf(t, s, st); !slices.Equal(before, after) {
				t.Errorf("%s: state = %v, want %v", policy, after, before)
			}
			if len(locksOf(t, s, st)) != 0 {
				t.Errorf("%s: a lock was taken", policy)
			}
		}
	})
}

func TestCheckoutCopiesTheHeadReadUnderItsLock(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{"a/" + idA + "-plan.md": "old"})
		var newer string
		s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			if newer == "" {
				newer = commitDocs(t, s, st, map[string]string{"a/" + idA + "-plan.md": gone, "b/" + idA + "-plan.md": "new"})
			}
			return call()
		}})
		co := checkOut(t, s, "plan")
		if got := filesIn(t, filepath.Dir(co.Path))[idA+"-plan.md"]; got != "new" || co.Base != newer || co.Address.String() != "scratch:b/plan" {
			t.Errorf("copy = %q from %+v, want the head %s", got, co, newer)
		}
	})
}

func TestPolicyThatChangesDuringCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, tc := range map[string]struct {
			to    docformat.Policy
			locks int
			code  string
		}{
			"readonly":  {to: docformat.PolicyReadonly, code: "READONLY"},
			"exclusive": {to: docformat.PolicyExclusive, locks: 1},
		} {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				st := b.policyStore(t, s, "scratch", docformat.PolicyOptimistic)
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
				// The random source is read for the ckid, between the two reads of the head.
				s.rand = readerFunc(func(p []byte) (int, error) {
					commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", tc.to, "")})
					clear(p)
					return len(p), nil
				})
				co, err := s.Checkout(t.Context(), Input{Text: "plan"})
				if tc.code != "" {
					wantCode(t, err, tc.code, 4)
					wantNothingLeft(t, s, st)
					return
				}
				if err != nil || co.Policy != tc.to || len(locksOf(t, s, st)) != tc.locks {
					t.Errorf("checkout = %+v, %v with locks %v", co, err, locksOf(t, s, st))
				}
			})
		}
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestRefusedCheckoutsLeaveNothing(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		valid := configWith("scratch", docformat.PolicyExclusive, "")
		for name, tc := range map[string]struct {
			config string
			change func(*testing.T, *Stores)
			lock   bool
			code   string
			exit   int
			fix    string
		}{
			"readonly policy":  {configWith("scratch", docformat.PolicyReadonly, ""), nil, false, "READONLY", 4, "ask the user to change the policy"},
			"readonly machine": {valid, func(t *testing.T, s *Stores) { readOnlyHere(t, s) }, false, "READONLY", 4, "kb config set stores.scratch.readonly false"},
			"missing config":   {gone, nil, false, "STORE_CONFIG_MISSING", 78, map[bool]string{true: "ask the user to restore", false: "kb store register github.com/scratch/repo"}[b.host == nil]},
			"newer config":     {valid + "later: true\n", nil, false, "STORE_CONFIG_INVALID", 78, "kb store config checkout scratch"},
			"no identity":      {valid, func(_ *testing.T, s *Stores) { s.settings.Identity = gitcli.Identity{} }, false, "CONFIG_INVALID", 78, "author.name"},
			"locked elsewhere": {valid, nil, true, "LOCKED", 5, "kb lock release scratch:plan --force"},
		} {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				s.settings.Vocabulary = kbVocabulary
				st := b.init(t, s, "scratch", "")
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", "config.cue": tc.config})
				if tc.lock {
					lockElsewhere(t, s, st, idA)
				}
				if tc.change != nil {
					tc.change(t, s)
				}
				before := locksOf(t, s, st)
				_, err := s.Checkout(t.Context(), Input{Text: "plan"})
				p := wantCode(t, err, tc.code, tc.exit)
				if !strings.Contains(p.Fix, tc.fix) {
					t.Errorf("fix = %q, want %q in it", p.Fix, tc.fix)
				}
				if tc.lock && (detail(p, "host") != "desktop" || detail(p, "checkout_path") != "") {
					t.Errorf("details = %v", p.Details)
				}
				if got := stateOf(t, s, st); len(got) > 0 || !slices.Equal(locksOf(t, s, st), before) {
					t.Errorf("left %v and locks %v", got, locksOf(t, s, st))
				}
				if got, err := s.Get(t.Context(), Input{Text: "plan"}); tc.config == gone {
					wantCode(t, err, tc.code, tc.exit)
				} else if err != nil || string(got.Body) != "plan" {
					t.Errorf("a read is served %q, %v", got.Body, err)
				}
				if !tc.lock {
					_, err = s.Create(t.Context(), "scratch:other")
					wantCode(t, err, tc.code, tc.exit)
				}
			})
		}
	})
}

// lockElsewhere takes a document's lock as a checkout on another machine does.
func lockElsewhere(t *testing.T, s *Stores, st Store, id string) {
	t.Helper()
	dir := hostDir(t, s, st)
	tree := gittest.RunInput(t, dir, "", "mktree")
	commit := gittest.RunInput(t, dir, `{"v":1,"kind":"checkout","holder":"Bob","host":"desktop","pid":7}`, "commit-tree", tree)
	gittest.Run(t, dir, "update-ref", lockRef(st, id), commit)
}

func TestCheckoutNeedsAHostOnlyForALock(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.host = ""
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", "open/" + idB + "-plan.md": "plan",
			"config.cue": declared + "name: \"scratch\"\npolicy: paths: open: \"optimistic\"\nfields: {}\n"})
		if _, err := s.Checkout(t.Context(), Input{Text: idA}); err == nil || !strings.Contains(err.Error(), "host name") {
			t.Errorf("error = %v, want the missing host reported", err)
		}
		wantNothingLeft(t, s, st)
		s.settings.Identity = gitcli.Identity{}
		checkOut(t, s, idB)
	})
}

func TestCheckoutWhoseLockIsUnresolved(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, released := range map[string]bool{"then released": true, "never confirmed": false} {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				s.settings.Vocabulary = kbVocabulary
				st := b.init(t, s, "scratch", "")
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
				blind := false
				s.hook(hooks{
					transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
						if !tx.Updates[0].New.IsAbsent() || !released {
							blind = true
							if _, _, err := call(); err != nil {
								return "", githost.Usage{}, err
							}
							return "", githost.Usage{}, errors.New("connection dropped")
						}
						return call()
					},
					readRefs: func() error {
						if blind {
							return errors.New("unreachable")
						}
						return nil
					},
				})
				_, err := s.Checkout(t.Context(), Input{Text: "plan"})
				p := wantCode(t, err, "UPSTREAM_ERROR", 75)
				if strings.Contains(p.Message, "kb lock release scratch:plan --force") == released {
					t.Errorf("message = %q", p.Message)
				}
				if got := stateOf(t, s, st); len(got) > 0 {
					t.Errorf("left behind: %v", got)
				}
			})
		}
	})
}

func TestStaleClaimIsTakenOver(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		first := checkOut(t, s, "plan")
		writeFile(t, first.Path, "first's edit")
		forceRelease(t, s, st, idA)
		second := checkOut(t, s, "plan")
		if second.Path == first.Path {
			t.Fatal("two checkouts share a path")
		}
		_, err := s.Checkout(t.Context(), Input{Text: "plan"})
		if p := wantCode(t, err, "CHECKED_OUT", 5); detail(p, "checkout_path") != second.Path {
			t.Errorf("details = %v, want %s", p.Details, second.Path)
		}

		lock := locksOf(t, s, st)
		out, err := s.Discard(t.Context(), first.Path)
		if err != nil || out.Lock != LockSkipped {
			t.Errorf("Discard = %+v, %v, want the release skipped", out, err)
		}
		if exists(t, filepath.Dir(first.Path)) || !slices.Equal(locksOf(t, s, st), lock) {
			t.Error("discard left its copy, or changed the lock")
		}
		if got, err := s.Get(t.Context(), Input{Text: "plan"}); err != nil || got.Live == nil || got.Live.Path != second.Path {
			t.Errorf("live = %+v, %v", got.Live, err)
		}
		writeFile(t, second.Path, "second's edit")
		checkIn(t, s, second.Path)
		wantNothingLeft(t, s, st)
	})
}

func TestDiscard(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		head := tipOf(t, s, st)
		for name, arg := range map[string]func(Checkout) string{
			"document":    func(c Checkout) string { return c.Path },
			"directory":   func(c Checkout) string { return filepath.Dir(c.Path) },
			"old name":    func(c Checkout) string { return filepath.Join(filepath.Dir(c.Path), idA+"-before.md") },
			"deeper path": func(c Checkout) string { return filepath.Join(filepath.Dir(c.Path), "a", "b") },
			"through a symlink": func(c Checkout) string {
				alias := filepath.Join(t.TempDir(), "root")
				if err := os.Symlink(s.layout.AgentRoot, alias); err != nil {
					t.Skip(err)
				}
				return strings.Replace(c.Path, s.layout.AgentRoot, alias, 1) + "-gone"
			},
		} {
			co := checkOut(t, s, "plan")
			writeFile(t, co.Path, "edited")
			// A discard writes no commit, so it needs no identity.
			s.settings.Identity = gitcli.Identity{}
			out, err := s.Discard(t.Context(), arg(co))
			s.settings.Identity = testIdentity
			if err != nil || out.Lock != LockReleased || out.Address.String() != "scratch:plan" || out.Cost.HostWrites == 0 {
				t.Errorf("%s: Discard = %+v, %v", name, out, err)
			}
			wantNothingLeft(t, s, st)
			_, err = s.Discard(t.Context(), co.Path)
			wantCode(t, err, "NOT_FOUND", 3)
		}
		if tipOf(t, s, st) != head {
			t.Error("discard committed something")
		}
	})
}

func TestPathsThatNameNoCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		root := s.layout.copiesRoot()
		for path, want := range map[string]string{
			"scratch:plan": "INVALID_ARGUMENT", "plan.md": "INVALID_ARGUMENT",
			root: "NOT_FOUND", filepath.Join(root, st.Key, idA): "NOT_FOUND",
			filepath.Join(root, st.Key, idA, "ab23"):         "NOT_FOUND",
			filepath.Join(root, "other", idA, "ab23", "x"):   "NOT_FOUND",
			filepath.Join(root, "..", st.Key, idA, "ab23"):   "NOT_FOUND",
			filepath.Join(t.TempDir(), st.Key, idA, "ab23"):  "NOT_FOUND",
			filepath.Join(root, st.Key, "config", "ab23"):    "NOT_FOUND",
			filepath.Join(root, st.Key, ".config", "ab23"):   "NOT_FOUND",
			filepath.Join(root, st.Key, ".config", "..", ""): "NOT_FOUND",
		} {
			_, err := s.Discard(t.Context(), path)
			if p := fault.Payload(err); p == nil || p.Code != want || p.Fix == "" {
				t.Errorf("Discard(%s) = %v, want %s", path, err, want)
			}
		}
	})
}

func TestDiscardThatCannotConfirmTheRelease(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		before := stateOf(t, s, st)
		blind := false
		s.hook(hooks{
			transact: func(_ githost.Transaction, _ func() (string, githost.Usage, error)) (string, githost.Usage, error) {
				blind = true
				return "", githost.Usage{}, errors.New("connection dropped")
			},
			readRefs: func() error {
				if blind {
					return errors.New("unreachable")
				}
				return nil
			},
		})
		for name, op := range map[string]func() error{
			"discard": func() error { _, err := s.Discard(t.Context(), co.Path); return err },
			"checkin": func() error { _, err := s.Checkin(t.Context(), co.Path); return err },
		} {
			p := wantCode(t, op(), "UPSTREAM_ERROR", 75)
			if detail(p, "kept") != "checkout, lock" {
				t.Errorf("%s: details = %v", name, p.Details)
			}
			if after := stateOf(t, s, st); !slices.Equal(before, after) {
				t.Errorf("%s: state = %v, want %v", name, after, before)
			}
		}
		s.unhook()
		if out, err := s.Discard(t.Context(), co.Path); err != nil || out.Lock != LockReleased {
			t.Errorf("Discard = %+v, %v", out, err)
		}
	})
}

func TestListCheckouts(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		s.now = func() time.Time { return now }
		one, two := b.init(t, s, "one", ""), b.policyStore(t, s, "two", docformat.PolicyOptimistic)
		commitDocs(t, s, one, map[string]string{idA + "-live.md": "x", idB + "-stale.md": "x"})
		step := func() { now = now.Add(time.Minute) }

		live := checkOut(t, s, "one:live")
		step()
		fresh, err := s.Create(t.Context(), "two:notes/fresh")
		if err != nil {
			t.Fatal(err)
		}
		step()
		stale := checkOut(t, s, "one:stale")
		forceRelease(t, s, one, idB)
		step()
		config, err := s.CheckoutConfig(t.Context(), "two")
		if err != nil {
			t.Fatal(err)
		}
		step()
		before := snapshot(t, s.layout)
		list, err := s.ListCheckouts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if after := snapshot(t, s.layout); !maps.Equal(before, after) {
			t.Error("the listing changed the Layout")
		}
		type row struct {
			path, store, address, id string
			config, fresh, stale     bool
			age                      time.Duration
		}
		var got []row
		for _, c := range list {
			got = append(got, row{c.Path, c.Store.Name, c.Address.String(), c.ID, c.Config, c.New, c.Stale, c.Age})
			if c.Unfinished {
				t.Errorf("%s is listed as unfinished", c.Path)
			}
		}
		want := []row{
			{live.Path, "one", "one:live", idA, false, false, false, 4 * time.Minute},
			{fresh.Path, "two", "", fresh.ID, false, true, false, 3 * time.Minute},
			{stale.Path, "one", "one:stale", idB, false, false, true, 2 * time.Minute},
			{config.Path, "two", "", "", true, false, false, time.Minute},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("listing =\n%+v\nwant\n%+v", got, want)
		}
		for _, c := range list {
			if _, err := s.Discard(t.Context(), c.Path); err != nil {
				t.Errorf("Discard(%s): %v", c.Path, err)
			}
		}
		for _, st := range []Store{one, two} {
			wantNothingLeft(t, s, st)
		}
	})
}

func TestListCheckoutsBesideAStoreThatCannotBeRead(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		s.now = func() time.Time { return now }
		one, two := b.init(t, s, "one", ""), b.init(t, s, "two", "")
		commitDocs(t, s, one, map[string]string{idA + "-first.md": "x", idB + "-last.md": "x"})
		commitDocs(t, s, two, map[string]string{idA + "-broken.md": "x"})
		var paths []string
		for _, name := range []string{"one:first", "two:broken", "one:last"} {
			paths = append(paths, checkOut(t, s, name).Path)
			now = now.Add(time.Minute)
		}
		// The lock of a local store is read from its repository, and that of a
		// hosted one from its host.
		code, exit := "UPSTREAM_ERROR", 75
		if two.hosted() {
			b.host.repo(two.Repo.Owner).Hide()
			code, exit = "NOT_FOUND", 3
		} else if err := os.Remove(filepath.Join(s.layout.repoDir(two.repoKey), "HEAD")); err != nil {
			t.Fatal(err)
		}
		list, err := s.ListCheckouts(t.Context())
		if err != nil || len(list) != len(paths) {
			t.Fatalf("listing = %+v, %v", list, err)
		}
		for i, c := range list {
			if c.Path != paths[i] || c.Stale || (c.StaleErr != nil) != (i == 1) {
				t.Errorf("entry %d = %+v, want %s", i, c, paths[i])
			}
		}
		if p := wantCode(t, list[1].StaleErr, code, exit); !strings.Contains(p.Message, "store two") || p.Fix == "" {
			t.Errorf("payload = %+v", p)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.hook(hooks{readLock: func() error { cancel(); return context.Canceled }})
		if list, err := s.ListCheckouts(ctx); !errors.Is(err, context.Canceled) || list != nil {
			t.Errorf("listing = %+v, %v, want the cancellation", list, err)
		}
	})
}
