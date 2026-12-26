package docstore

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

const badRow = "order: string\n"

// wantOnlyObjectsAdded asserts that nothing under the Layout changed since
// before but the objects of the clone of st, and what SQLite keeps beside the
// index.
func wantOnlyObjectsAdded(t *testing.T, s *Stores, st Store, before map[string]string) {
	t.Helper()
	objects := filepath.Join(s.layout.repoDir(st.Key), "objects")
	drop := func(files map[string]string) map[string]string {
		for p := range files {
			if p == objects || strings.HasPrefix(p, objects+string(filepath.Separator)) {
				delete(files, p)
			}
		}
		return files
	}
	wantSnapshot(t, s, drop(before), drop(snapshot(t, s.layout)))
}

func TestDoctorJudgesTheHostsHead(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n", rowPath(t, idA): "order: \"a0\"\n"})
	hostCommit(t, b, st, map[string]string{rowPath(t, idA): badRow})
	before := snapshot(t, s.layout)
	fetches := recordFetches(s, nil)
	h := doctorOf(t, s)
	wantCodes(t, h, "SCHEMA_INVALID")
	if got := resultOf(t, h, "SCHEMA_INVALID").Subject; got != "team:notes/plan" {
		t.Errorf("subject = %s", got)
	}
	fetches.want(t, "doctor", b.blobs(t, s, st, rowPath(t, idA)))
	// The clone's refs, its sync time, and the index are as they were.
	wantOnlyObjectsAdded(t, s, st, before)
}

func TestDoctorOfAHealthyHostedStore(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	st := b.init(t, s, "team", "")
	hostCommit(t, b, st, map[string]string{planFile: "plan\n", rowPath(t, idA): "order: \"a0\"\n"})
	wantCodes(t, doctorOf(t, s))

	gittest.Run(t, b.repoDir(s, st), "branch", "--move", "main", "trunk")
	var asked []string
	s.hook(hooks{pushRule: func(ref string, call func() (githost.PushRule, error)) (githost.PushRule, error) {
		asked = append(asked, ref)
		return call()
	}})
	h := doctorOf(t, s)
	if !slices.Equal(asked, []string{"refs/heads/trunk"}) {
		t.Errorf("push rules asked of %v, want the renamed branch", asked)
	}
	wantCodes(t, h)
	wantHealth(t, h, true)
	if ref := gittest.Run(t, s.layout.repoDir(st.Key), "symbolic-ref", "HEAD"); ref != "refs/heads/main" {
		t.Errorf("clone HEAD = %s, want it left for a sync to move", ref)
	}
}

func TestDoctorOfAProtectedBranch(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	st := b.init(t, s, "scratch", "")
	b.host.repo(st.Repo.Owner).SetClassicRule("main", gittest.ClassicRule{
		PullRequest: &gittest.ClassicPullRequest{Approvals: 1}, EnforceAdmins: true,
	})
	uploads := b.host.blobUploads.Load()
	h := doctorOf(t, s)
	wantCodes(t, h, CheckBranchProtected)
	r := resultOf(t, h, CheckBranchProtected)
	if r.Level != LevelError || r.Subject != "scratch" {
		t.Errorf("result = %+v", r)
	}
	wantHolds(t, "fix", r.Fix, "allow a direct push to the branch main of "+st.Repo.String())
	if strings.Contains(r.Fix, "run ") {
		t.Errorf("fix = %q names a command", r.Fix)
	}
	if b.host.blobUploads.Load() != uploads+1 {
		t.Error("the write probe did not reach the host")
	}

	readOnlyHere(s)
	uploads = b.host.blobUploads.Load()
	wantCodes(t, doctorOf(t, s))
	if b.host.blobUploads.Load() != uploads {
		t.Error("a store read-only here was probed")
	}
}

func TestDoctorOfATokenThatCannotWrite(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	s.settings.Vocabulary = kbVocabulary
	st := b.init(t, s, "scratch", "")
	fake := b.host.repo(st.Repo.Owner)
	fake.SetClassicRule("main", gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{}, EnforceAdmins: true})
	fake.ReplyNext("POST "+fake.RepoPath("git", "blobs"), gittest.Reply{
		Status: http.StatusForbidden, Body: `{"message":"Resource not accessible by personal access token"}`,
	})
	h := doctorOf(t, s)
	wantCodes(t, h, "PERMISSION_DENIED")
	r := resultOf(t, h, "PERMISSION_DENIED")
	if r.Level != LevelError {
		t.Errorf("result = %+v", r)
	}
	wantHolds(t, "fix", r.Fix, "a token that can write to "+st.Repo.String(), "run kb config set stores.scratch.readonly true")
}

func TestDoctorWithTheHostDown(t *testing.T) {
	gittest.LocalZone(t)
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n", rowPath(t, idA): badRow})
	clock.add(time.Hour)
	b.host.down.Store(true)
	h := doctorOf(t, s)
	wantCodes(t, h, CheckIncomplete, "SCHEMA_INVALID")
	r := resultOf(t, h, CheckIncomplete)
	if r.Subject != st.AddressName {
		t.Errorf("result = %+v", r)
	}
	wantHolds(t, "problem", r.Problem, "judged at its clone's head", "could not give the head", "last synced at 2026-12-18T14:45:00+05:45")
	if strings.Contains(r.Problem, "sync store") {
		t.Errorf("problem = %q names a sync that doctor did not run", r.Problem)
	}

	// A row the clone lacks leaves the documents unjudged, without being lost.
	b.host.down.Store(false)
	b.commit(t, s, st, map[string]string{"notes/" + idB + "-other.md": "other\n", rowPath(t, idB): "order: \"b0\"\n"})
	b.host.down.Store(true)
	h = doctorOf(t, s)
	wantCodes(t, h, CheckIncomplete)
	wantHolds(t, "problem", resultOf(t, h, CheckIncomplete).Problem, "documents were not judged")
}

func TestDoctorOfANeverSyncedStoreWithTheHostDown(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	st := b.init(t, s, "team", "")
	if err := os.Remove(s.layout.syncFile(st.Key)); err != nil {
		t.Fatal(err)
	}
	b.host.down.Store(true)
	wantHolds(t, "problem", resultOf(t, doctorOf(t, s), CheckIncomplete).Problem, "never been synced")
}

func TestDoctorReportsNamesTheAPICannotCarry(t *testing.T) {
	t.Parallel()
	const (
		root   = `"caf\351.txt"`
		top    = `".docstore/caf\351.md"`
		nested = `".docstore/notes/` + idC + `-caf\351.md"`
		dir    = `".docstore/d\351p/sub/ok.txt"`
		// Nothing outside .docstore/ but the root is uploaded again.
		outside = `"src/caf\351.txt"`
	)
	files := map[string]string{root: "x", top: "x", nested: "x", dir: "x", outside: "x"}
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.doctorStore(t, docformat.PolicyOptimistic)
		commitTo(t, hostDir(t, s, st), files)
		h := doctorOf(t, s)
		got := map[string]CheckResult{}
		for _, r := range h.Results() {
			if r.Code == CheckTreeUnsendable {
				got[r.Subject] = r
			}
		}
		if b.host == nil {
			if len(got) != 0 {
				t.Errorf("a local store has %+v", got)
			}
			return
		}
		want := map[string]string{
			`scratch:"caf\xe9.txt"`:                            "every write to the store",
			`scratch:".docstore/caf\xe9.md"`:                   "every write to the store",
			`scratch:".docstore/notes/` + idC + `-caf\xe9.md"`: "every write under .docstore/notes/",
			`scratch:".docstore/d\xe9p"`:                       "every write to the store",
		}
		for subject, stops := range want {
			r, ok := got[subject]
			if !ok || r.Level != LevelError {
				t.Errorf("%s: result = %+v", subject, r)
				continue
			}
			wantHolds(t, "problem", r.Problem, "not valid UTF-8", stops)
			wantHolds(t, "fix", r.Fix, "cannot be made through the GitHub API driver", "git transport driver")
		}
		if len(got) != len(want) {
			t.Errorf("results = %+v", got)
		}
		wantHealth(t, h, false)

		// The writes fail as the results say.
		_, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
		wantCode(t, err, "UPSTREAM_REJECTED", 1)
	})
}

// The name stops only writes, and this machine makes none.
func TestDoctorOfAReadOnlyStoreAllowsNamesTheAPICannotCarry(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s, st := b.doctorStore(t, docformat.PolicyOptimistic)
	commitTo(t, hostDir(t, s, st), map[string]string{`"caf\351.txt"`: "x"})
	wantCodes(t, doctorOf(t, s), CheckTreeUnsendable)
	readOnlyHere(s)
	h := doctorOf(t, s)
	wantCodes(t, h)
	wantHealth(t, h, true)
}

// What stops a write is not looked for while a store is read-only here, so a fix
// that writes has the checks run again first, and keeps its later steps.
func TestDoctorFixesOfAReadOnlyStoreRunTheChecksAgain(t *testing.T) {
	t.Parallel()
	const again = "run the checks again and settle what stops a write"
	b := newHostedBackend(t)
	s, st := b.doctorStore(t, docformat.PolicyExclusive)
	stale := checkOut(t, s, "plan")
	forceRelease(t, s, st, idA)
	commitTo(t, hostDir(t, s, st), map[string]string{`"caf\351.txt"`: "x", ".docstore/" + rowPath(t, idB): gone})
	s.settings.Identity = gitcli.Identity{}
	readOnlyHere(s)
	h := doctorOf(t, s)
	wantCodes(t, h, CheckRowMissing, CheckStaleCheckout)
	wantHealth(t, h, true)
	row := resultOf(t, h, CheckRowMissing).Fix
	wantInOrder(t, row, "stores.scratch.readonly false", again, "run kb order")
	if strings.Contains(row, "own result") {
		t.Errorf("fix = %q names a result that this run does not have", row)
	}
	wantInOrder(t, resultOf(t, h, CheckStaleCheckout).Fix, "stores.scratch.readonly false", again,
		"run kb checkout scratch:notes/plan", "apply the edit to the new copy", "run kb checkin <path>", "run kb discard "+stale.Path)

	s.settings.Stores = nil
	h = doctorOf(t, s)
	wantCodes(t, h, "CONFIG_INVALID", CheckTreeUnsendable, CheckRowMissing, CheckStaleCheckout)
	if fix := resultOf(t, h, CheckRowMissing).Fix; strings.Contains(fix, again) {
		t.Errorf("fix = %q", fix)
	}
}

// A fix puts a name that the API cannot carry before a command exactly when the
// command would be refused for it.
func TestDoctorFixesWaitForUnsendableNames(t *testing.T) {
	t.Parallel()
	const settle = "settle each name that the GitHub API cannot carry"
	shard := filepath.ToSlash(filepath.Dir(rowPath(t, idB)))
	register := func(s *Stores) error {
		co, err := s.Checkout(t.Context(), Input{Text: "scratch:loose"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Checkin(t.Context(), co.Path)
		return err
	}
	order := func(s *Stores) error {
		_, err := s.Order(t.Context(), Input{Text: idB}, Place{Rank: RankLast})
		return err
	}
	for dir, want := range map[string]struct{ order, checkin, register bool }{
		"":                                     {true, true, true},
		".docstore/":                           {true, true, true},
		".docstore/notes/":                     {false, true, false},
		".docstore/elsewhere/":                 {false, false, false},
		".docstore/" + docformat.MetaDir + "/": {true, true, true},
		".docstore/" + shard + "/":             {true, true, false},
	} {
		t.Run("in "+dir, func(t *testing.T) {
			b := newHostedBackend(t)
			s, st := b.doctorStore(t, docformat.PolicyOptimistic)
			commitTo(t, hostDir(t, s, st), map[string]string{
				`"` + dir + `caf\351.txt"`: "x", ".docstore/loose.md": "x", ".docstore/" + rowPath(t, idB): gone,
			})
			if _, err := s.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			check := func(code string, blocked bool, op func(*Stores) error) {
				t.Helper()
				fix := resultOf(t, doctorOf(t, s), code).Fix
				if strings.Contains(fix, settle) != blocked {
					t.Errorf("%s: fix = %q, want it to name the obstacle: %t", code, fix, blocked)
				}
				if err := op(s); hasCode(err, fault.CodeUpstreamRejected) != blocked || (err != nil) != blocked {
					t.Errorf("%s: the write = %v, want it refused: %t", code, err, blocked)
				}
			}
			// The refused write of a row leaves nothing, so the edit goes first.
			co := checkOut(t, s, idB)
			writeFile(t, co.Path, "mine\n")
			check("ROW_MISSING", want.checkin, func(s *Stores) error {
				if err := order(s); err != nil {
					t.Fatal(err)
				}
				_, err := s.Checkin(t.Context(), co.Path)
				return err
			})
			if want.checkin {
				if _, err := s.Discard(t.Context(), co.Path); err != nil {
					t.Fatal(err)
				}
				check("ROW_MISSING", want.order, order)
			}
			// The id that a registration mints could fall in the shard.
			if !strings.Contains(dir, shard) {
				check("UNREGISTERED", want.register, register)
			}
		})
	}
}

// The fixes that create a document again, delete a copy, or move a document
// wait for a name in a directory that they write, and for no other.
func TestDoctorFixesOfOtherWritesWaitForUnsendableNames(t *testing.T) {
	t.Parallel()
	const settle = "settle each name that the GitHub API cannot carry"
	// doctorWith is Doctor on a hosted store with files committed to it, and
	// with a name in dir that the API cannot carry.
	doctorWith := func(t *testing.T, dir string, files map[string]string, before func(*Stores, Store)) Health {
		t.Helper()
		b := newHostedBackend(t)
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		if before != nil {
			before(s, st)
		}
		files[`"`+dir+`caf\351.txt"`] = "x"
		commitTo(t, hostDir(t, s, st), files)
		return doctorOf(t, s)
	}
	check := func(t *testing.T, fix string, blocked bool, command string) {
		t.Helper()
		if blocked {
			wantInOrder(t, fix, settle, command)
			return
		}
		wantHolds(t, "fix", fix, command)
		if strings.Contains(fix, settle) {
			t.Errorf("fix = %q names an obstacle", fix)
		}
	}
	const elsewhere = ".docstore/elsewhere/"
	t.Run("create a deleted document again", func(t *testing.T) {
		for dir, blocked := range map[string]bool{".docstore/notes/": true, elsewhere: false} {
			h := doctorWith(t, dir, map[string]string{".docstore/" + planFile: gone, ".docstore/" + rowPath(t, idA): gone},
				func(s *Stores, st Store) {
					checkOut(t, s, "plan")
					forceRelease(t, s, st, idA)
				})
			check(t, resultOf(t, h, CheckStaleCheckout).Fix, blocked, "create the document again")
		}
	})
	t.Run("delete a copy of a shared id", func(t *testing.T) {
		// The copies are in directories of which neither holds the other, and
		// have no attachment, so no path that a delete of one writes is in the
		// other's directory.
		for _, bad := range []string{"notes", "copies", "elsewhere"} {
			h := doctorWith(t, ".docstore/"+bad+"/", map[string]string{".docstore/copies/" + idA + "-plan.md": "x"}, nil)
			parts := strings.Split(resultOf(t, h, CheckDuplicateID).Fix, "; for ")
			if len(parts) != 3 {
				t.Fatalf("fix parts = %q", parts)
			}
			for i, dir := range []string{"copies", "notes"} {
				part := parts[i+1]
				wantHolds(t, "part", part, "scratch:"+dir+"/plan")
				check(t, part, bad == dir, "run kb delete")
			}
		}
	})
	t.Run("move a document of a shared name", func(t *testing.T) {
		for dir, blocked := range map[string]bool{".docstore/notes/": true, elsewhere: false} {
			h := doctorWith(t, dir, map[string]string{
				".docstore/notes/" + idC + "-plan.md": "x", ".docstore/" + rowPath(t, idC): "order: \"a5\"\n",
			}, nil)
			check(t, resultOf(t, h, "NAME_TAKEN").Fix, blocked, "run kb move")
		}
	})
}

// A checkin writes the document where the head has it, which another writer can
// have changed since the checkout began.
func TestDoctorFixesOfACheckinJudgeWhereItWrites(t *testing.T) {
	t.Parallel()
	const settle = "settle each name that the GitHub API cannot carry"
	const file = idB + "-other.md"
	// setup checks out notes/other, edits it, and commits files with a name in
	// the directory bad that the API cannot carry.
	setup := func(t *testing.T, config, bad string, files map[string]string) (*Stores, Checkout) {
		t.Helper()
		b := newHostedBackend(t)
		s, st := b.doctorStore(t, docformat.PolicyOptimistic)
		s.settings.LockAgeWarning = new(time.Hour)
		co := checkOut(t, s, idB)
		writeFile(t, co.Path, "other\nmine\n")
		if bad != "" {
			files[`".docstore/`+bad+`/caf\351.txt"`] = "x"
		}
		if config != "" {
			files[configPath] = config
		}
		commitTo(t, hostDir(t, s, st), files)
		if _, err := s.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		later(s)
		return s, co
	}
	moved := func(t *testing.T) map[string]string {
		return map[string]string{
			".docstore/notes/" + file: gone, ".docstore/ideas/" + file: "other\n", ".docstore/" + rowPath(t, idB): gone,
		}
	}
	refused := func(t *testing.T, err error, blocked bool) {
		t.Helper()
		if hasCode(err, fault.CodeUpstreamRejected) != blocked || (err != nil) != blocked {
			t.Errorf("checkin = %v, want it refused: %t", err, blocked)
		}
	}
	for bad, blocked := range map[string]bool{"notes": false, "ideas": true} {
		t.Run("moved, with the name in "+bad, func(t *testing.T) {
			s, co := setup(t, "", bad, moved(t))
			h := doctorOf(t, s)
			for _, code := range []string{CheckRowMissing, CheckOldCheckout} {
				fix := resultOf(t, h, code).Fix
				wantHolds(t, "fix", fix, "run kb checkin "+co.Path)
				if strings.Contains(fix, settle) != blocked {
					t.Errorf("%s: fix = %q, want it to name the obstacle: %t", code, fix, blocked)
				}
			}
			if _, err := s.Checkin(t.Context(), co.Path); !hasCode(err, CodeRebased) {
				t.Fatalf("checkin = %v, want REBASED", err)
			}
			_, err := s.Checkin(t.Context(), co.Path)
			refused(t, err, blocked)
		})
	}
	for dir, blocked := range map[string]bool{"notes": false, "ideas": true} {
		t.Run("moved, with a read-only "+dir, func(t *testing.T) {
			config := "name: \"scratch\"\npolicy: {default: \"optimistic\", paths: " + dir + ": \"readonly\"}\nfields: {" + testFields + "}\n"
			s, co := setup(t, config, "", moved(t))
			fix := resultOf(t, doctorOf(t, s), CheckOldCheckout).Fix
			if strings.Contains(fix, "ask the user to change the store's policy") != blocked {
				t.Errorf("fix = %q, want it to name the policy: %t", fix, blocked)
			}
			want := CodeRebased
			if blocked {
				want = CodeReadOnly
			}
			if _, err := s.Checkin(t.Context(), co.Path); !hasCode(err, want) {
				t.Errorf("checkin = %v, want %s", err, want)
			}
		})
	}
	for bad, blocked := range map[string]bool{"notes": true, "ideas": false} {
		t.Run("copied, with the name in "+bad, func(t *testing.T) {
			s, co := setup(t, "", bad, map[string]string{".docstore/ideas/" + file: "other\n"})
			h := doctorOf(t, s)
			if fix := resultOf(t, h, CheckOldCheckout).Fix; strings.Contains(fix, settle) != blocked {
				t.Errorf("fix = %q, want it to name the obstacle: %t", fix, blocked)
			}
			parts := strings.Split(resultOf(t, h, CheckDuplicateID).Fix, "; for ")
			if len(parts) != 3 {
				t.Fatalf("fix parts = %q", parts)
			}
			// Each part has the checkin, and that of ideas also deletes there.
			for i, want := range []bool{true, blocked} {
				wantHolds(t, "part", parts[i+1], "scratch:"+[]string{"ideas", "notes"}[i]+"/other", "run kb checkin "+co.Path)
				if strings.Contains(parts[i+1], settle) != want {
					t.Errorf("part = %q, want it to name the obstacle: %t", parts[i+1], want)
				}
			}
			_, err := s.Checkin(t.Context(), co.Path)
			refused(t, err, blocked)
		})
	}
}

func TestDoctorFixOfABadConfigWaitsForUnsendableNames(t *testing.T) {
	t.Parallel()
	const settle = "settle each name that the GitHub API cannot carry"
	for dir, blocked := range map[string]bool{"": true, ".docstore/notes/": false} {
		b := newHostedBackend(t)
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		s.settings.LockAgeWarning = new(time.Hour)
		lockElsewhere(t, s, st, idC)
		commitTo(t, hostDir(t, s, st), map[string]string{`"` + dir + `caf\351.txt"`: "x", configPath: "nope: 1\n"})
		h := doctorOf(t, s)
		if fix := resultOf(t, h, "STORE_CONFIG_INVALID").Fix; strings.HasPrefix(fix, settle) != blocked {
			t.Errorf("in %q: fix = %q", dir, fix)
		}
		// A force-release commits nothing.
		if fix := resultOf(t, h, CheckOldLock).Fix; strings.Contains(fix, settle) || !strings.Contains(fix, "lock release") {
			t.Errorf("in %q: fix = %q", dir, fix)
		}
	}
}

func TestCheckinBesideASubmodule(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s, st := b.metaStore(t, docformat.PolicyExclusive)
	dir := hostDir(t, s, st)
	gittest.RunInput(t, dir, "commit refs/heads/main\ncommitter A <a@example.com> 1800000000 +0000\ndata 3\nsub\n"+
		"from refs/heads/main^0\nM 160000 "+strings.Repeat("1", 40)+" lib\n", "fast-import", "--quiet")
	wantCodes(t, doctorOf(t, s))
	co := checkOut(t, s, "plan")
	writeFile(t, co.Path, "mine\n")
	if out := checkIn(t, s, co.Path); out.Commit == "" || out.Commit != tipOf(t, s, st) {
		t.Errorf("checkin = %+v", out)
	}
	if got := gittest.Run(t, dir, "ls-tree", "main", "lib"); !strings.HasPrefix(got, "160000 commit "+strings.Repeat("1", 40)) {
		t.Errorf("submodule = %q", got)
	}
}

func TestDoctorWithAnExpiredToken(t *testing.T) {
	t.Parallel()
	b, s, _, _ := syncedStore(t, map[string]string{planFile: "plan\n", rowPath(t, idA): badRow})
	s.settings.LockAgeWarning = new(time.Hour)
	s.gitHub.Env = gittest.FakeGitHubEnv("expired")
	h := doctorOf(t, s)
	wantCodes(t, h, "AUTH_EXPIRED", "SCHEMA_INVALID")
	if r := resultOf(t, h, "AUTH_EXPIRED"); r.Level != LevelError || r.Subject != "team" || strings.Contains(r.Problem, "sync store") {
		t.Errorf("result = %+v", r)
	}
	if n := b.host.repo("team").Count("POST /repos"); n != 0 {
		t.Errorf("%d writes after the token failed", n)
	}
}

func TestDoctorOfAnUnwritableClone(t *testing.T) {
	t.Parallel()
	for _, readOnly := range []bool{false, true} {
		b := newHostedBackend(t)
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		if readOnly {
			readOnlyHere(s)
		}
		clone := s.layout.repoDir(st.Key)
		chmod(t, clone, 0o500)
		h := doctorOf(t, s)
		wantCodes(t, h, CheckStoreUnwritable)
		wantHolds(t, "problem", resultOf(t, h, CheckStoreUnwritable).Problem, clone, "every sync needs")
	}
}

func TestDoctorOfALeftoverClone(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	initStore(t, s, "scratch", "")
	old := filepath.Join(s.layout.reposDir(), cloneDirPrefix+"old")
	fresh := filepath.Join(s.layout.reposDir(), cloneDirPrefix+"fresh")
	for _, dir := range []string{old, fresh} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	twoDays := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, twoDays, twoDays); err != nil {
		t.Fatal(err)
	}
	h := doctorOf(t, s)
	wantCodes(t, h, CheckLeftoverClone)
	r := resultOf(t, h, CheckLeftoverClone)
	if r.Level != LevelWarning || r.Subject != "" {
		t.Errorf("result = %+v", r)
	}
	wantHolds(t, "problem", r.Problem, old, "register")
	wantHolds(t, "fix", r.Fix, "delete the directory "+old)
	if _, err := os.Stat(old); err != nil {
		t.Errorf("the leftover clone is gone: %v", err)
	}
}

func TestDoctorOfGitNetworkSettings(t *testing.T) {
	b := newHostedBackend(t)
	s := b.stores(t)
	initStore(t, s, "local", "")
	config := filepath.Join(t.TempDir(), "gitconfig")
	writeFile(t, config, "[http]\n\tproxy = http://user:hunter2@proxy.example:3128\n\tsslCAPath = /etc/certs\n"+
		"\tproxySSLCAInfo = /etc/proxy.pem\n"+
		// The store's own repository, by git's path match; not the API.
		"[http \""+b.host.url+"/team/\"]\n\tsslCAInfo = /etc/team.pem\n"+
		// Hosts that no store reaches.
		"[http \"https://bob:pw@inside.example/\"]\n\tproxy = \"\"\n\tsslCAInfo = /etc/inside.pem\n"+
		"[http \"https://elsewhere.example/\"]\n\tproxy = http://elsewhere:pw@proxy\n")
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	s = b.open(t, s.layout, s.settings, nil)
	// With no hosted store, the stores' git reaches no host.
	wantCodes(t, doctorOf(t, s))

	b.init(t, s, "team", "")
	h := doctorOf(t, s)
	// Each setting is one result, for the one host that the git remote, the
	// REST resource, and the GraphQL endpoint share.
	wantCodes(t, h, slices.Repeat([]string{CheckGitSettingIgnored}, 4)...)
	var all string
	for _, r := range h.Machine {
		all += r.Problem + " " + r.Fix + "\n"
	}
	for _, secret := range []string{"hunter2", "pw", "bob", "user:"} {
		if strings.Contains(all, secret) {
			t.Errorf("results show %q:\n%s", secret, all)
		}
	}
	for _, absent := range []string{"inside", "elsewhere"} {
		if strings.Contains(all, absent) {
			t.Errorf("results name %s, which no store reaches:\n%s", absent, all)
		}
	}
	for _, want := range []string{"http.proxy for 127.0.0.1 to a proxy", "HTTPS_PROXY", "SSL_CERT_FILE to one bundle file",
		"/etc/team.pem", "/etc/proxy.pem"} {
		wantHolds(t, "results", all, want)
	}
}

// A setting is ignored only where git would differ from the stores' network.
func TestDiffersFromTheStoresNetwork(t *testing.T) {
	t.Parallel()
	github := &url.URL{Scheme: "https", Host: "github.com", Path: "/acme/repo.git"}
	env := func(environ ...string) githost.Env { return githost.Env{Environ: environ} }
	const proxy = "http://proxy.example:3128"
	for name, tc := range map[string]struct {
		key, value string
		env        githost.Env
		kind       ignoredKind
		differs    bool
	}{
		"a proxy the stores do not use":       {"http.proxy", proxy, env(), ignoredProxy, true},
		"the proxy the stores use":            {"http.proxy", "proxy.example:3128", env("HTTPS_PROXY=" + proxy), ignoredProxy, false},
		"another proxy":                       {"http.proxy", "http://other:3128", env("HTTPS_PROXY=" + proxy), ignoredProxy, true},
		"a proxy the stores bypass":           {"http.proxy", proxy, env("HTTPS_PROXY="+proxy, "NO_PROXY=github.com"), ignoredProxy, true},
		"no proxy where the stores use one":   {"http.proxy", "", env("HTTPS_PROXY=" + proxy), ignoredDirect, true},
		"no proxy where the stores bypass it": {"http.proxy", "", env("HTTPS_PROXY="+proxy, "NO_PROXY=github.com"), ignoredDirect, false},
		"no proxy, and none in the stores":    {"http.proxy", "", env(), ignoredDirect, false},
		"a proxy that does not parse":         {"http.proxy", "", env("HTTPS_PROXY=ftp://x"), 0, false},
		"a CA bundle the stores do not use":   {"http.sslcainfo", "/etc/ca.pem", env(), ignoredCA, true},
		"the CA bundle the stores use":        {"http.sslcainfo", "/etc//ca.pem", env("SSL_CERT_FILE=/etc/ca.pem"), ignoredCA, false},
		"another CA bundle":                   {"http.sslcainfo", "/etc/ca.pem", env("SSL_CERT_FILE=/etc/other.pem"), ignoredCA, true},
		"a proxy CA bundle":                   {"http.proxysslcainfo", "/etc/proxy.pem", env(), ignoredCA, true},
		"an empty CA bundle":                  {"http.sslcainfo", "", env(), ignoredCA, false},
		"a CA directory":                      {"http.sslcapath", "/etc/certs", env("SSL_CERT_FILE=/etc/ca.pem"), ignoredCAPath, true},
	} {
		kind, differs := differs(gitcli.ConfigEntry{Key: tc.key, Value: tc.value}, github, tc.env)
		if differs != tc.differs || differs && kind != tc.kind {
			t.Errorf("%s: differs = %v, kind %d; want %v, kind %d", name, differs, kind, tc.differs, tc.kind)
		}
	}
}

func TestDoctorOfAPublicStore(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		config string
		warned bool
	}{
		"exclusive by default": {"name: \"team\"\nfields: {}\n", true},
		"an exclusive path":    {"name: \"team\"\npolicy: {default: \"optimistic\", paths: {secret: \"exclusive\"}}\nfields: {}\n", true},
		"optimistic":           {"name: \"team\"\npolicy: default: \"optimistic\"\nfields: {}\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			b := newHostedBackend(t)
			s := b.stores(t)
			s.settings.Vocabulary = kbVocabulary
			st := b.init(t, s, "team", "")
			b.commit(t, s, st, map[string]string{docformat.ConfigFile: tc.config})
			fake := b.host.repo(st.Repo.Owner)
			fake.ReplyNext("GET "+fake.RepoPath(), gittest.Reply{
				Status: http.StatusOK, Body: `{"id":` + fake.ID() + `,"node_id":"` + fake.NodeID() + `","name":"` + fake.Repo() + `","owner":{"login":"` + fake.Owner() + `"},"default_branch":"main","visibility":"public","private":false}`,
			})
			h := doctorOf(t, s)
			if !tc.warned {
				wantCodes(t, h)
				return
			}
			wantCodes(t, h, CheckPublicLocks)
			r := resultOf(t, h, CheckPublicLocks)
			wantHolds(t, "fix", r.Fix, "run kb store config checkout team", "optimistic")
		})
	}
}

func TestDoctorOfAHostThatCannotAnswer(t *testing.T) {
	t.Parallel()
	limited := func() error {
		return fault.CodeRateLimited.New("the host limited the rate", "wait, then run the command again")
	}
	down := func() error { return fault.CodeUpstreamError.New("the host is down", "run the command again") }
	unknown := func(string, func() (githost.PushRule, error)) (githost.PushRule, error) {
		return githost.PushUnknown("the rulesets cannot be read"), nil
	}
	for name, tc := range map[string]struct {
		h       hooks
		problem string
	}{
		"rate limited before the head": {h: hooks{repoInfo: limited}, problem: "the host limited the rate"},
		"down for the write probe":     {h: hooks{probeWrite: down}, problem: "the host is down"},
		"down for the push rule": {h: hooks{pushRule: func(string, func() (githost.PushRule, error)) (githost.PushRule, error) {
			return githost.PushRule{}, down()
		}}, problem: "the host is down"},
		"an unknown push rule": {h: hooks{pushRule: unknown}, problem: "the rulesets cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newHostedBackend(t)
			s := b.stores(t)
			b.init(t, s, "team", "")
			s.hook(tc.h)
			h := doctorOf(t, s)
			wantCodes(t, h, CheckIncomplete)
			wantHolds(t, "problem", resultOf(t, h, CheckIncomplete).Problem, tc.problem)
		})
	}
}

func TestDoctorOfATokenThatCannotRead(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		code, fix string
		set       func(b *backend, s *Stores, st Store)
	}{
		"missing": {"UNAUTHENTICATED", "GITHUB_TOKEN", func(_ *backend, s *Stores, _ Store) { s.gitHub.Env = githost.Env{} }},
		"blind": {"NOT_FOUND", "that the token can read the repository", func(b *backend, _ *Stores, st Store) {
			b.host.repo(st.Repo.Owner).Hide()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newHostedBackend(t)
			s := b.stores(t)
			st := b.init(t, s, "team", "")
			commitDocs(t, s, st, map[string]string{"pic.png": "x"})
			tc.set(b, s, st)
			h := doctorOf(t, s)
			// The clone's head is still judged.
			wantCodes(t, h, tc.code, CheckOwnerlessFile)
			wantHolds(t, "fix", resultOf(t, h, tc.code).Fix, tc.fix)
		})
	}
}

func TestDoctorOfACloneWithoutItsConfigAndTheHostDown(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	st := b.init(t, s, "team", "")
	loseObject(t, s.layout.repoDir(st.Key), "HEAD:"+configPath)
	b.host.down.Store(true)
	h := doctorOf(t, s)
	// One for the host, one for the documents that could not be read.
	wantCodes(t, h, CheckIncomplete, CheckIncomplete)
	var problems string
	for _, r := range h.Results() {
		problems += r.Problem + "\n"
	}
	wantHolds(t, "problems", problems, "could not give the head", "lacks config.cue")
}

// A staged row is compared at its base, which the clone can lack once the host's
// head has moved on. Doctor does not have git fetch it.
func TestDoctorOfAStagedRowWhoseBaseTheCloneLacks(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s, st := b.doctorStore(t, docformat.PolicyOptimistic)
	checkOut(t, s, "plan")
	if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
		t.Fatal(err)
	}
	takeClaim(t, s, st, idA, checkOut(t, s, "other"))
	recs, err := s.records(st.Key)
	if err != nil {
		t.Fatal(err)
	}
	var base string
	for _, rec := range recs {
		if rec.ID == idA {
			base = rec.RowBase
		}
	}
	hostCommit(t, b, st, map[string]string{rowPath(t, idA): "order: \"a0\"\nstatus: \"draft\"\n"})
	clone := s.layout.repoDir(st.Key)
	loseObject(t, clone, base+":.docstore/"+rowPath(t, idA))
	fix := resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
	wantHolds(t, "fix", fix, "could not be read, so keep it")
	lacked, err := s.repo(st).lacking(t.Context(), []treeFile{{path: rowPath(t, idA), blob: gittest.Run(t, b.repoDir(s, st), "rev-parse", base+":.docstore/"+rowPath(t, idA))}})
	if err != nil || len(lacked) != 1 {
		t.Errorf("the clone lacks %v, %v; want the row at the base still lacked", lacked, err)
	}
}

func TestDoctorOfAHeadWhoseContentCannotBeFetched(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	st := b.init(t, s, "team", "")
	hostCommit(t, b, st, map[string]string{planFile: "plan\n", rowPath(t, idA): "order: \"a0\"\n"})
	s.hook(hooks{fetchCommits: func() error { return errors.New("the clone refused the pack") }})
	r := resultOf(t, doctorOf(t, s), CheckIncomplete)
	wantHolds(t, "problem", r.Problem, "the content of the head of "+st.Repo.String()+" could not be fetched into the clone", "refused the pack")
	if strings.Contains(r.Problem, "could not give") {
		t.Errorf("problem = %q blames the host for the fetch", r.Problem)
	}
}

// A host that stopped answering is asked nothing more in the run, and each store
// has one result for it.
func TestDoctorAsksAnUnreachableHostNothingMore(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	s.settings.LockAgeWarning = new(time.Hour)
	for _, name := range []string{"one", "two"} {
		b.init(t, s, name, "")
	}
	asked := 0
	s.hook(hooks{repoInfo: func() error {
		asked++
		return fault.CodeUpstreamError.New("the host is down", "run the command again")
	}})
	h := doctorOf(t, s)
	wantCodes(t, h, CheckIncomplete, CheckIncomplete)
	if asked != 1 {
		t.Errorf("the host was asked %d times, want once", asked)
	}
	wantHolds(t, "problem", h.Stores[1].Results[0].Problem, "was not asked", "the host is down")

	// It stops answering after it gave the head of the first store: the lock
	// listing fails, and neither store's host is asked anything more.
	lockElsewhere(t, s, registered(t, s)[0], idA)
	unasked := func() { t.Error("a host that stopped answering was asked again") }
	s.hook(hooks{
		readLock:   func() error { return fault.CodeUpstreamError.New("the host is down", "run the command again") },
		probeWrite: func() error { unasked(); return nil },
		pushRule: func(string, func() (githost.PushRule, error)) (githost.PushRule, error) {
			unasked()
			return githost.PushAllowed(), nil
		},
		repoInfo: func() error {
			if asked++; asked > 2 {
				unasked()
			}
			return nil
		},
	})
	asked = 1
	h = doctorOf(t, s)
	want := map[string]string{"one": "after its head was read could not all run", "two": "github.com was not asked for the head of github.com/two/repo"}
	for _, st := range h.Stores {
		if len(st.Results) != 1 || st.Results[0].Code != CheckIncomplete {
			t.Errorf("results of store %s = %+v, want one CHECK_INCOMPLETE", st.Store.Name, st.Results)
			continue
		}
		wantHolds(t, "problem of "+st.Store.Name, st.Results[0].Problem, want[st.Store.Name], "the host is down")
	}
}

// A fetch writes into one store's clone, so its failure leaves the host asked
// for the others, and the clone's directory is the one result for it, which says
// what the run judged instead.
func TestDoctorOfACloneThatCannotTakeAFetch(t *testing.T) {
	t.Parallel()
	for name, judged := range map[string]string{
		"whole":   "so the store was judged at its clone's head",
		"partial": "the store's documents were not judged, as its clone lacks some of their content",
	} {
		t.Run(name, func(t *testing.T) {
			b := newHostedBackend(t)
			s := b.stores(t)
			one := b.init(t, s, "one", "")
			b.init(t, s, "two", "")
			clone := s.layout.repoDir(one.Key)
			if name == "partial" {
				// A blobless clone lacks the row's content until a read fetches it.
				b.commit(t, s, one, map[string]string{planFile: "plan\n", rowPath(t, idA): "order: \"a0\"\n"})
			}
			hostCommit(t, b, one, map[string]string{planFile: "later\n"})
			pack := filepath.Join(clone, "objects", "pack")
			chmod(t, pack, 0o555)
			h := doctorOf(t, s)
			wantCodes(t, h, CheckStoreUnwritable)
			wantHolds(t, "problem", resultOf(t, h, CheckStoreUnwritable).Problem, pack, "every sync needs",
				"this run's fetch of the host's head failed on it", judged)
			if two := h.Stores[1]; two.Store.Name != "two" || len(two.Results) != 0 {
				t.Errorf("store two = %+v, want it judged at the host's head with no results", two)
			}
		})
	}
}

// A fetch that git could not write is its own result when the directory check
// found another cause, which is not what the fetch writes.
func TestDoctorOfAFetchTheCloneCannotTakeBesideAnotherDirectory(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	st := b.init(t, s, "team", "")
	hostCommit(t, b, st, map[string]string{planFile: "plan\n"})
	clone := s.layout.repoDir(st.Key)
	locks := filepath.Join(clone, "refs", "locks")
	if err := os.MkdirAll(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	chmod(t, locks, 0o555)
	s.hook(hooks{fetchCommits: func() error {
		return githost.CodeCloneUnwritable.New("git could not write the repository on this machine: No space left on device", "")
	}})
	h := doctorOf(t, s)
	wantCodes(t, h, CheckStoreUnwritable, githost.CodeCloneUnwritable.String())
	wantHolds(t, "problem", resultOf(t, h, CheckStoreUnwritable).Problem, locks)
	r := resultOf(t, h, githost.CodeCloneUnwritable.String())
	if r.Level != LevelError || r.Subject != "team" {
		t.Errorf("result = %+v", r)
	}
	wantHolds(t, "fix", r.Fix, clone, "free space")
	wantHolds(t, "problem", r.Problem, "No space left on device", "so the store was judged at its clone's head")
	if p := resultOf(t, h, CheckStoreUnwritable).Problem; strings.Contains(p, "fetch") {
		t.Errorf("the check of %s blames it for the fetch: %s", locks, p)
	}
}

// A fetch of the head's content that git could not write is the clone's result,
// not the host's, which is still asked for the other store.
func TestDoctorOfACloneThatCannotTakeTheHeadsContent(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	one := b.init(t, s, "one", "")
	b.init(t, s, "two", "")
	fetchCommit(t, s, one, hostCommit(t, b, one, map[string]string{planFile: "plan\n", rowPath(t, idA): "order: \"a0\"\n"}))
	asked, probed := 0, 0
	s.hook(hooks{
		repoInfo:   func() error { asked++; return nil },
		probeWrite: func() error { probed++; return nil },
		fetch: func([]string, func() error) error {
			return githost.CodeCloneUnwritable.New("git could not write the repository on this machine: No space left on device", "")
		},
	})
	h := doctorOf(t, s)
	wantCodes(t, h, githost.CodeCloneUnwritable.String())
	wantHolds(t, "fix", resultOf(t, h, githost.CodeCloneUnwritable.String()).Fix, s.layout.repoDir(one.Key))
	if asked != 2 || probed != 2 {
		t.Errorf("the host was asked for %d heads and %d write probes, want both for each store", asked, probed)
	}
}

// A fetch that the host could not answer stops the host being asked for the
// other stores, as a head it could not give does.
func TestDoctorAsksAHostWhoseFetchFailedNothingMore(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	one := b.init(t, s, "one", "")
	b.init(t, s, "two", "")
	hostCommit(t, b, one, map[string]string{planFile: "plan\n"})
	asked := 0
	s.hook(hooks{
		repoInfo: func() error { asked++; return nil },
		fetchCommits: func() error {
			return fault.CodeUpstreamError.New("the host is down", "run the command again")
		},
	})
	h := doctorOf(t, s)
	wantCodes(t, h, CheckIncomplete, CheckIncomplete)
	if asked != 1 {
		t.Errorf("the host was asked for a head %d times, want once", asked)
	}
	wantHolds(t, "problem", h.Stores[0].Results[0].Problem, "could not be fetched into the clone", "the host is down")
	wantHolds(t, "problem", h.Stores[1].Results[0].Problem, "was not asked", "the host is down")
}
