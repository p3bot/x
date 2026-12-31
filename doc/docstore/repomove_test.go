package docstore

import (
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/internal/gittest"
)

// movedRepo is the repository of a store made by syncedStore once the host has
// it as people/notes.
func movedRepo(st Store) Repo {
	return Repo{Host: gitHubHost, Owner: "people", Name: "notes", ID: st.Repo.ID}
}

// entryOf returns the registry entry of the store key.
func entryOf(t *testing.T, s *Stores, key string) Store {
	t.Helper()
	reg, err := s.loadRegistry(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reg.has(key) {
		t.Fatalf("store %s is not registered", key)
	}
	return reg.byKey(key)
}

// wantOrigin asserts that the clone of st fetches from repo.
func wantOrigin(t *testing.T, s *Stores, st Store, repo Repo) {
	t.Helper()
	urls, err := s.gitHub.URLs(repo.Owner, repo.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got := gittest.Run(t, s.layout.repoDir(st.repoKey), "config", "--get", "remote.origin.url"); got != urls[0] {
		t.Errorf("origin = %s, want %s", got, urls[0])
	}
}

// cloneState is the refs and objects of a store's clone.
func cloneState(t *testing.T, s *Stores, st Store) string {
	t.Helper()
	dir := s.layout.repoDir(st.repoKey)
	return gittest.Run(t, dir, "for-each-ref", "--format=%(refname) %(objectname)") + "\n" +
		gittest.Run(t, dir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
}

func TestReadFollowsAMovedRepository(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	if st.Repo.ID != b.host.repo("team").ID() {
		t.Fatalf("registered %+v, want the repository's id", st.Repo)
	}
	b.host.move(st, movedRepo(st))
	clock.add(DefaultSyncTTL)
	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "plan\n" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	moved := movedRepo(st)
	if len(got.Notices) != 1 || got.Notices[0].MovedFrom != st.Repo || got.Notices[0].Store.Repo != moved ||
		got.Notices[0].Cause != nil {
		t.Errorf("notices = %+v, want the move from %s to %s alone", got.Notices, st.Repo, moved)
	}
	if e := entryOf(t, s, st.Key); e.Repo != moved {
		t.Errorf("entry = %+v, want %+v", e.Repo, moved)
	}
	wantOrigin(t, s, st, moved)

	// Another repository takes the old address, and the store follows its own.
	b.host.add(t, "team", "repo", map[string]string{configPath: declared + "name: \"team\"\nfields: {}\n"})
	st = entryOf(t, s, st.Key)
	hostCommit(t, b, st, map[string]string{idB + "-new.md": "new\n"})
	clock.add(DefaultSyncTTL)
	got, err = get(t, s, "team:new")
	if err != nil || string(got.Body) != "new\n" || len(got.Notices) != 0 {
		t.Errorf("Get after the old address was taken = %+v, %v", got, err)
	}
}

// The move and the reason that the store was left out are one notice.
func TestListReportsAMoveOfAStoreItLeavesOut(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	b.init(t, s, "other", "")
	hostCommit(t, b, st, map[string]string{"config.cue": gone})
	b.host.move(st, movedRepo(st))
	clock.add(DefaultSyncTTL)
	page := listAll(t, s)
	if len(page.Notices) != 1 {
		t.Fatalf("notices = %+v, want one", page.Notices)
	}
	n := page.Notices[0]
	if n.Store.Key != st.Key || n.Store.Repo != movedRepo(st) || n.MovedFrom != st.Repo || !n.LeftOut || !notHeld(n.Cause) {
		t.Errorf("notice = %+v", n)
	}
}

func TestSyncReportsAMove(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	b.host.move(st, movedRepo(st))
	out := syncAll(t, s)
	if len(out) != 1 || out[0].Err != nil || out[0].MovedFrom != st.Repo || out[0].Store.Repo != movedRepo(st) {
		t.Errorf("Sync = %+v", out)
	}
	if out = syncAll(t, s); len(out) != 1 || out[0].Err != nil || out[0].MovedFrom != (Repo{}) {
		t.Errorf("Sync again = %+v, want no move", out)
	}
}

func TestWriteReportsAMove(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	co, err := s.Checkout(t.Context(), Input{Text: idA})
	if err != nil {
		t.Fatal(err)
	}
	b.host.move(st, movedRepo(st))
	writeFile(t, co.Path, "changed\n")
	out, err := s.Checkin(t.Context(), co.Path)
	if err != nil || out.Commit == "" {
		t.Fatalf("Checkin = %+v, %v", out, err)
	}
	if len(out.Notices) != 1 || out.Notices[0].MovedFrom != st.Repo || out.Notices[0].Store.Repo != movedRepo(st) {
		t.Errorf("notices = %+v, want the move", out.Notices)
	}
	wantOrigin(t, s, st, movedRepo(st))
}

// A process that died between moving the entry and the clone's origin leaves
// them apart until the next sync.
func TestSyncPointsTheOriginAtTheEntry(t *testing.T) {
	t.Parallel()
	_, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	gittest.Run(t, s.layout.repoDir(st.repoKey), "config", "remote.origin.url", "https://example.invalid/elsewhere.git")
	if out := syncAll(t, s); len(out) != 1 || out[0].Err != nil {
		t.Fatalf("Sync = %+v", out)
	}
	wantOrigin(t, s, st, st.Repo)
}

func TestReplacedRepository(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	co, err := s.Checkout(t.Context(), Input{Text: idA})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, co.Path, "changed\n")
	hostCommit(t, b, st, map[string]string{idB + "-new.md": "new\n"})
	b.host.repo("team").SetID("4242")
	before := cloneState(t, s, st)
	clock.add(DefaultSyncTTL)

	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "plan\n" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if n := wantNotice(t, got.Notices, st, syncedAt, ""); !hasCode(n.Cause, CodeRepoReplaced) {
		t.Errorf("cause = %v, want REPO_REPLACED", n.Cause)
	}
	ctx := t.Context()
	for name, write := range map[string]func() error{
		"meta set": func() error { _, err := s.MetaSet(ctx, Input{Text: idA}, "status", "accepted"); return err },
		"checkout": func() error { _, err := s.CheckoutConfig(ctx, "team"); return err },
		"checkin":  func() error { _, err := s.Checkin(ctx, co.Path); return err },
	} {
		p := wantCode(t, write(), "REPO_REPLACED", fault.ExitConfig)
		if !strings.Contains(p.Message, "4242") || !strings.Contains(p.Message, st.Repo.ID) ||
			!strings.Contains(p.Fix, "kb store register <host>/<owner>/<repo>") || detail(p, "repo_id") != "4242" {
			t.Errorf("%s: payload = %+v", name, p)
		}
		if name == "checkin" && !strings.HasPrefix(detail(p, "kept"), "checkout") {
			t.Errorf("checkin: kept = %q, want the checkout", detail(p, "kept"))
		}
	}
	out := syncAll(t, s)
	if len(out) != 1 || !hasCode(out[0].Err, CodeRepoReplaced) {
		t.Errorf("Sync = %+v", out)
	}
	if after := cloneState(t, s, st); after != before {
		t.Errorf("the clone changed:\n%s\nwas\n%s", after, before)
	}
	if e := entryOf(t, s, st.Key); e.Repo != st.Repo {
		t.Errorf("entry = %+v, want it unchanged", e.Repo)
	}
}

func TestRegisterTheNewAddressOfAMovedStore(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	b.host.move(st, movedRepo(st))
	dirs := repoDirs(t, s)
	got := register(t, s, "github.com/people/notes")
	moved := movedRepo(st)
	if !got.Existing || got.Store.Key != st.Key || got.Store.Repo != moved || got.Path != s.layout.repoDir(st.repoKey) {
		t.Errorf("Register = %+v, want store %s at %s as existing", got, st.Key, moved)
	}
	if got.MovedFrom != st.Repo {
		t.Errorf("moved from %s, want %s", got.MovedFrom, st.Repo)
	}
	if again := register(t, s, "github.com/people/notes"); !again.Existing || again.MovedFrom != (Repo{}) {
		t.Errorf("Register again = %+v, want existing with no move", again)
	}
	if e := entryOf(t, s, st.Key); e.Repo != moved {
		t.Errorf("entry = %+v, want %+v", e.Repo, moved)
	}
	wantOrigin(t, s, st, moved)
	if after := repoDirs(t, s); strings.Join(after, " ") != strings.Join(dirs, " ") {
		t.Errorf("repositories = %v, want %v", after, dirs)
	}
}

func TestInitHostedInARegisteredRepositoryByID(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	b.host.move(st, movedRepo(st))
	created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: "github.com/people/notes", Name: "crew"})
	if err != nil {
		t.Fatal(err)
	}
	if created.Store.repoKey != st.repoKey || created.Store.Repo != movedRepo(st) || created.Path != s.layout.repoDir(st.repoKey) {
		t.Errorf("created %+v, want it in the clone of %+v", created, st)
	}
	if e := entryOf(t, s, st.Key); e.Repo != movedRepo(st) {
		t.Errorf("entry = %+v, want %+v", e.Repo, movedRepo(st))
	}
	wantOnly(t, s, "crew", "team")
	wantNoLeftovers(t, s, 1)
}

// Another process registers the repository, under its old address, while this
// register clones it.
func TestRegisterOfARepositoryRegisteredMeanwhileByID(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig})
	theirs := storesOn(t, fake, s.layout, nil)
	var other Store
	var once sync.Once
	s.hook(hooks{fetch: func(_ []string, call func() error) error {
		once.Do(func() {
			other = register(t, theirs, hostedAddress).Store
			before := Repo{Host: gitHubHost, Owner: "before", Name: "rename", ID: fake.ID()}
			if _, err := s.updateRegistry(t.Context(), func(reg registry) (registry, error) { return reg.relocated(other.repoKey, before), nil }); err != nil {
				t.Error(err)
			}
		})
		return call()
	}})
	got := register(t, s, hostedAddress)
	if !got.Existing || got.Store != other || got.MovedFrom.Owner != "before" {
		t.Errorf("Register = %+v, want store %+v as existing", got, other)
	}
	wantOnly(t, s, "other", "team")
	if dirs := repoDirs(t, s); len(dirs) != 2 {
		t.Errorf("repositories = %v, want the new clone removed", dirs)
	}
}

func TestAnEntryWithNoIDGainsItAtTheNextSync(t *testing.T) {
	t.Parallel()
	_, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	_, err := s.updateRegistry(t.Context(), func(reg registry) (registry, error) {
		old := st.Repo
		old.ID = ""
		return reg.relocated(st.repoKey, old), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(s.layout.registryFile())
	if err != nil || strings.Contains(string(src), "id:") {
		t.Fatalf("registry = %s, %v; want no id", src, err)
	}

	// Inside the TTL a read does not ask the host, so the entry keeps no id.
	if got := body(t, s, idA); got != "plan\n" {
		t.Errorf("body = %q", got)
	}
	if e := entryOf(t, s, st.Key); e.Repo.ID != "" {
		t.Errorf("entry = %+v before a sync", e.Repo)
	}
	clock.add(DefaultSyncTTL)
	got, err := get(t, s, idA)
	if err != nil || len(got.Notices) != 0 {
		t.Errorf("Get = %+v, %v; want no notice for a recorded id", got, err)
	}
	if e := entryOf(t, s, st.Key); e.Repo != st.Repo {
		t.Errorf("entry = %+v, want %+v", e.Repo, st.Repo)
	}
}

func TestRegistryWithTwoEntriesOfOneRepository(t *testing.T) {
	t.Parallel()
	entry := func(name string, repo registryRepo) registryRepository {
		return registryRepository{Key: name + "-" + idA, Backend: "github", Repo: &repo,
			Stores: []registryStore{{Key: name + "-" + idB, Name: name, Directory: testDir}}}
	}
	team := registryRepo{Host: gitHubHost, Owner: "o", Name: "a", ID: "7"}
	for name, tc := range map[string]struct {
		other   registryRepo
		refused bool
	}{
		"same id":                  {registryRepo{Host: gitHubHost, Owner: "o", Name: "b", ID: "7"}, true},
		"same address":             {registryRepo{Host: gitHubHost, Owner: "O", Name: "A"}, true},
		"another":                  {registryRepo{Host: gitHubHost, Owner: "o", Name: "b", ID: "8"}, false},
		"same id, of another host": {registryRepo{Host: "gitlab.com", Owner: "o", Name: "a", ID: "7"}, false},
	} {
		_, err := registryOf([]registryRepository{entry("team", team), entry("crew", tc.other)})
		if refused := err != nil && strings.Contains(err.Error(), "one repository"); refused != tc.refused {
			t.Errorf("%s: registryOf = %v, want refused %v", name, err, tc.refused)
		}
	}
}

func TestDoctorReportsAMovedAndAReplacedRepository(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n", rowPath(t, idA): "order: \"a0\"\n"})
	fake := b.host.move(st, movedRepo(st))
	registry, err := os.ReadFile(s.layout.registryFile())
	if err != nil {
		t.Fatal(err)
	}
	h := doctorOf(t, s)
	wantCodes(t, h, "REPO_MOVED")
	r := resultOf(t, h, "REPO_MOVED")
	if r.Level != LevelWarning || r.Subject != "team" || !strings.Contains(r.Problem, "github.com/team/repo to github.com/people/notes") ||
		!strings.Contains(r.Fix, "kb sync team") {
		t.Errorf("result = %+v", r)
	}
	wantHealth(t, h, true)

	fake.SetID("4242")
	h = doctorOf(t, s)
	wantCodes(t, h, "REPO_REPLACED")
	if r := resultOf(t, h, "REPO_REPLACED"); r.Level != LevelError || !strings.Contains(r.Fix, "kb store register") {
		t.Errorf("result = %+v", r)
	}
	if after, err := os.ReadFile(s.layout.registryFile()); err != nil || string(after) != string(registry) {
		t.Errorf("registry = %s, %v; want it unchanged", after, err)
	}
	wantOrigin(t, s, st, st.Repo)
}

// stripID removes the id from the entry of st, as one that a user wrote without it.
func stripID(t *testing.T, s *Stores, st Store) {
	t.Helper()
	_, err := s.updateRegistry(t.Context(), func(reg registry) (registry, error) {
		old := st.Repo
		old.ID = ""
		return reg.relocated(st.repoKey, old), nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSyncOfAMovedRepositoryWithNoID(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	stripID(t, s, st)
	b.host.move(st, movedRepo(st))
	out := syncAll(t, s)
	was := st.Repo.address()
	if len(out) != 1 || out[0].Err != nil || out[0].MovedFrom != was || out[0].Store.Repo != movedRepo(st) {
		t.Errorf("Sync = %+v, want the move from %s with the id recorded", out, was)
	}
	if e := entryOf(t, s, st.Key); e.Repo != movedRepo(st) {
		t.Errorf("entry = %+v, want %+v", e.Repo, movedRepo(st))
	}
}

// GitHub compares names without case, so a change of case alone is no move,
// though the entry takes the host's spelling.
func TestSyncOfARepositoryWhoseNameChangedCase(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	spelled := Repo{Host: gitHubHost, Owner: "Team", Name: "Repo", ID: st.Repo.ID}
	b.host.move(st, spelled)
	out := syncAll(t, s)
	if len(out) != 1 || out[0].Err != nil || out[0].MovedFrom != (Repo{}) || out[0].Store.Repo != spelled {
		t.Errorf("Sync = %+v, want no move and the host's spelling", out)
	}
	wantOrigin(t, s, st, spelled)
}

// An entry with no id at the address the repository moved to is the same
// repository, which the registry never holds twice.
func TestSyncOfAMoveOntoAnotherEntry(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	other := Store{Key: "crew-" + idA, Name: "crew", Directory: "crew", Backend: BackendGitHub, Repo: movedRepo(st).address(), repoKey: "crew-" + idA}
	if _, err := s.updateRegistry(t.Context(), func(reg registry) (registry, error) { return reg.with(other), nil }); err != nil {
		t.Fatal(err)
	}
	b.host.move(st, movedRepo(st))
	out := syncAll(t, s, "team")
	if len(out) != 1 || !hasCode(out[0].Err, fault.CodeConflict) || !strings.Contains(out[0].Err.Error(), "are both") {
		t.Fatalf("Sync = %+v, want CONFLICT for two entries of one repository", out)
	}
	if fix := fault.Payload(out[0].Err).Fix; fix != "ask the user which of stores team and crew to keep, then run kb store forget <the other store>" {
		t.Errorf("fix = %q", fix)
	}
	if e := entryOf(t, s, st.Key); e.Repo != st.Repo {
		t.Errorf("entry = %+v, want it unchanged", e.Repo)
	}
}

func TestAdoptRepoOfAForgottenStore(t *testing.T) {
	t.Parallel()
	_, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	if _, err := s.updateRegistry(t.Context(), func(reg registry) (registry, error) { return reg.without(st.Key), nil }); err != nil {
		t.Fatal(err)
	}
	_, err := s.adoptRepo(t.Context(), st, movedRepo(st))
	if p := wantCode(t, err, "NOT_FOUND", fault.ExitNotFound); !strings.Contains(p.Message, "forgotten") {
		t.Errorf("message = %q", p.Message)
	}
}
