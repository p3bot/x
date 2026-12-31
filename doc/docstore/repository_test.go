package docstore

import (
	"errors"
	"math"
	"path/filepath"
	"reflect"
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

// addTwin commits another store beside st in its hosted repository, with a copy of
// all that st holds, and registers it.
func addTwin(t *testing.T, s *Stores, st Store, name string) Store {
	t.Helper()
	files := map[string]string{}
	dir := hostDir(t, s, st)
	for _, p := range strings.Fields(gittest.Run(t, dir, "ls-tree", "-r", "--name-only", "HEAD:"+st.Directory)) {
		files[name+"/"+p] = gittest.Run(t, dir, "cat-file", "blob", "HEAD:"+st.at("").path(p)) + "\n"
	}
	config := name + "/config.cue"
	files[config] = strings.Replace(files[config], `name: "`+st.Name+`"`, `name: "`+name+`"`, 1)
	commitTo(t, dir, files)
	out := register(t, s, st.Repo.String())
	if out.Existing || out.Store.Name != name || out.Store.repoKey != st.repoKey {
		t.Fatalf("registered %+v, want %s beside %s", out, name, st.Name)
	}
	return out.Store
}

// twins is the hosted stores team and crew of one repository, which hold the same
// documents in directories of their own, synced and indexed at its head.
func twins(t *testing.T) (*backend, *Stores, Store, Store, *testClock) {
	t.Helper()
	b, s, team, clock := hostedTeam(t, docformat.PolicyExclusive, nil)
	crew := addTwin(t, s, team, "crew")
	listAll(t, s)
	return b, s, team, crew, clock
}

// headReads counts the requests for the host's head from now on.
func headReads(s *Stores) *int {
	n := new(int)
	s.hook(hooks{repoInfo: func() error { *n++; return nil }})
	return n
}

func TestStoreSettings(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "s")
	ctx := t.Context()
	if set, err := s.ReadSettings(ctx, "scratch"); err != nil || set != (StoreSettings{}) {
		t.Errorf("settings of a new store = %+v, %v", set, err)
	}
	full := StoreSettings{ReadOnly: new(true), SyncTTL: new(90 * time.Second), Identity: testIdentity}
	out, err := s.ChangeSettings(ctx, "s", func(set *StoreSettings) { *set = full })
	if err != nil || out.Store != st || out.Before != (StoreSettings{}) || !reflect.DeepEqual(out.After, full) {
		t.Errorf("set = %+v, %v", out, err)
	}
	registry := snapshot(t, s.layout)[s.layout.registryFile()]
	wantHolds(t, "registry", registry, "readonly: true", `sync_ttl: "1m30s"`, testIdentity.Email)

	// A read-only store still takes a change, and each field changes alone.
	if out, err = s.ChangeSettings(ctx, "scratch", func(set *StoreSettings) { set.ReadOnly = new(false) }); err != nil || !*out.Before.ReadOnly || *out.After.ReadOnly {
		t.Errorf("read-only off = %+v, %v", out, err)
	}
	// What a caller does to the settings it was given changes nothing saved.
	*out.After.SyncTTL = time.Hour
	if out, err = s.ChangeSettings(ctx, "scratch", func(set *StoreSettings) { set.ReadOnly, set.Identity.Name = nil, "" }); err != nil {
		t.Fatal(err)
	}
	if out.Before.Identity != testIdentity || *out.Before.SyncTTL != 90*time.Second {
		t.Errorf("unset = %+v", out)
	}
	left := StoreSettings{SyncTTL: new(90 * time.Second), Identity: gitcli.Identity{Email: testIdentity.Email}}
	if set, err := s.ReadSettings(ctx, "s"); err != nil || !reflect.DeepEqual(set, left) {
		t.Errorf("settings = %+v, %v; want %+v", set, err, left)
	}

	for name, change := range map[string]func(*StoreSettings){
		"negative age":     func(set *StoreSettings) { set.SyncTTL = new(-time.Second) },
		"part of a second": func(set *StoreSettings) { set.SyncTTL = new(1500 * time.Millisecond) },
		"name git drops":   func(set *StoreSettings) { set.Identity.Name = "a <b>" },
		"two lines":        func(set *StoreSettings) { set.Identity.Email = "a\nb" },
		"blank":            func(set *StoreSettings) { set.Identity.Name = " " },
		"not UTF-8":        func(set *StoreSettings) { set.Identity.Name = "a\xff" },
	} {
		_, err := s.ChangeSettings(ctx, "s", change)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		wantCode(t, err, "INVALID_ARGUMENT", 2)
		if set, err := s.ReadSettings(ctx, "s"); err != nil || !reflect.DeepEqual(set, left) {
			t.Errorf("%s: a refused change left %+v, %v", name, set, err)
		}
	}
	before := snapshot(t, s.layout)
	if out, err := s.ChangeSettings(ctx, "s", func(*StoreSettings) {}); err != nil || !reflect.DeepEqual(out.Before, out.After) {
		t.Errorf("no change = %+v, %v", out, err)
	}
	wantUnchanged(t, s, before)

	if _, err := s.SetAlias(ctx, "scratch", "t"); err != nil {
		t.Fatal(err)
	}
	if set, err := s.ReadSettings(ctx, "t"); err != nil || !reflect.DeepEqual(set, left) {
		t.Errorf("settings under a new alias = %+v, %v", set, err)
	}
	if _, err := s.Forget(ctx, "scratch"); err != nil {
		t.Fatal(err)
	}
	initStore(t, s, "scratch", "")
	if set, err := s.ReadSettings(ctx, "scratch"); err != nil || set != (StoreSettings{}) {
		t.Errorf("settings after a forget = %+v, %v", set, err)
	}
	_, err = s.ReadSettings(ctx, "none")
	wantCode(t, err, "NOT_FOUND", 3)
	_, err = s.ChangeSettings(ctx, "none", func(*StoreSettings) { t.Error("change ran for no store") })
	wantCode(t, err, "NOT_FOUND", 3)
}

func TestStoreSettingsOfAStoreTheToolCannotServe(t *testing.T) {
	t.Parallel()
	kb, _, _, tools := (&backend{}).twoKinds(t)
	setReadOnly(t, kb, "tools", true)
	commitDocs(t, kb, tools, map[string]string{"config.cue": "junk"})
	if out, err := kb.ChangeSettings(t.Context(), "tools", func(set *StoreSettings) { set.ReadOnly = nil }); err != nil || !out.Before.readOnly() {
		t.Errorf("ChangeSettings = %+v, %v", out, err)
	}
}

func TestStoreIdentityOverridesTheMachines(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		saveSettings(t, s, "scratch", func(set *StoreSettings) { set.Identity.Email = "store@example.com" })
		if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
		if got := gittest.Run(t, hostDir(t, s, st), "log", "-1", "--format=%an <%ae>", "HEAD"); got != "Ann Author <store@example.com>" {
			t.Errorf("author = %s", got)
		}
	})
}

// Two tools with settings of their own share all that is on the machine.
func TestToolsShareOneLayout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, st := b.metaStore(t, docformat.PolicyExclusive)
		other := b.open(t, kb.layout, Settings{Identity: gitcli.Identity{Name: "Other", Email: "o@example.com"}, SyncTTL: new(time.Hour), CommitPrefix: "start: "}, nil)
		ctx := t.Context()
		if got := registered(t, other); !slices.Equal(got, []Store{st}) {
			t.Errorf("the other tool sees %+v, want %+v", got, st)
		}
		co := checkOut(t, kb, idA)
		_, err := other.Checkout(ctx, Input{Text: idA})
		if p := wantCode(t, err, "CHECKED_OUT", 5); detail(p, "checkout_path") != co.Path {
			t.Errorf("details = %v", p.Details)
		}
		if all, err := other.ListCheckouts(ctx); err != nil || len(all) != 1 || all[0].Path != co.Path {
			t.Errorf("ListCheckouts = %+v, %v", all, err)
		}

		setReadOnly(t, kb, "scratch", true)
		if set, err := other.ReadSettings(ctx, "scratch"); err != nil || !set.readOnly() {
			t.Errorf("settings = %+v, %v", set, err)
		}
		if all, err := other.ListStores(ctx); err != nil || !all[0].ReadOnly {
			t.Errorf("ListStores = %+v, %v", all, err)
		}
		writeFile(t, co.Path, "mine\n")
		head, doc := tipOf(t, kb, st), Input{Text: idB}
		for name, op := range map[string]func() error{
			"checkin":  func() error { _, err := other.Checkin(ctx, co.Path); return err },
			"attach":   func() error { _, err := other.Attach(ctx, co.Path, co.Path, "x.png"); return err },
			"checkout": func() error { _, err := other.Checkout(ctx, doc); return err },
			"config":   func() error { _, err := other.CheckoutConfig(ctx, "scratch"); return err },
			"create":   func() error { _, err := other.Create(ctx, "scratch:new"); return err },
			"set":      func() error { _, err := other.MetaSet(ctx, doc, "status", "accepted"); return err },
			"move":     func() error { _, err := other.Move(ctx, doc, "scratch:notes/moved", nil); return err },
			"delete":   func() error { _, err := other.Delete(ctx, doc); return err },
			"release":  func() error { _, err := other.ForceRelease(ctx, Input{Text: idA}); return err },
		} {
			if err := op(); !hasCode(err, CodeReadOnly) {
				t.Errorf("%s = %v, want READONLY", name, err)
			}
		}
		if tipOf(t, kb, st) != head {
			t.Error("the branch moved")
		}
	})
}

// An age for the operations of one Stores comes before every saved one, and is
// never saved.
func TestSyncTTLOfOneStores(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	aged := func(age time.Duration) (*Stores, *int) {
		other := *s
		other.overrideTTL = &age
		return &other, headReads(&other)
	}
	refresh, refreshed := aged(0)
	never, asked := aged(math.MaxInt64)
	saveSettings(t, s, "team", func(set *StoreSettings) { set.SyncTTL = new(time.Hour) })
	clock.add(time.Minute)
	hostCommit(t, b, st, map[string]string{planFile: "changed\n"})
	if got := body(t, never, idA); got != "plan\n" || *asked != 0 {
		t.Errorf("a very large age: body %q after %d requests", got, *asked)
	}
	if got := body(t, refresh, idA); got != "changed\n" || *refreshed != 1 {
		t.Errorf("an age of zero: body %q after %d requests", got, *refreshed)
	}

	saveSettings(t, s, "team", func(set *StoreSettings) { set.SyncTTL = new(time.Duration(0)) })
	clock.add(24 * time.Hour)
	if body(t, never, idA); *asked != 0 {
		t.Errorf("a very large age asked the host %d times over a saved age of zero", *asked)
	}
	for _, stores := range []*Stores{s, refresh, never} {
		if set, err := stores.ReadSettings(t.Context(), "team"); err != nil || *set.SyncTTL != 0 {
			t.Errorf("saved age = %+v, %v", set, err)
		}
		if all, err := stores.ListStores(t.Context()); err != nil || all[0].SyncTTL != 0 {
			t.Errorf("listed age = %+v, %v", all, err)
		}
	}

	// This machine's own write, which the clone lacks, is still looked for.
	rec := lastSync(t, s, st)
	rec.Own = &ownWrite{Commit: strings.Repeat("1", 40), Made: clock.now()}
	if err := s.writeSync(st.repoKey, rec); err != nil {
		t.Fatal(err)
	}
	if body(t, never, idA); *asked != 1 {
		t.Errorf("a clone that lacks an own write: %d requests, want 1", *asked)
	}
	if given, err := New(Options{Kind: testKind, Layout: s.layout, OverrideSyncTTL: new(time.Minute)}); err != nil || given.syncTTL(registry{}, st) != time.Minute {
		t.Errorf("New does not take the age it is given: %v", err)
	}
	if _, err := New(Options{Kind: testKind, Layout: s.layout, OverrideSyncTTL: new(-time.Second)}); err == nil {
		t.Error("New accepted a negative sync TTL")
	}
}

func TestOneSyncServesTheStoresOfARepository(t *testing.T) {
	t.Parallel()
	b, s, team, crew, clock := twins(t)
	asked := headReads(s)
	for _, st := range []Store{team, crew} {
		hostCommit(t, b, st, map[string]string{planFile: "theirs\n"})
	}
	clock.add(DefaultSyncTTL)
	if page := listAll(t, s); page.Total != 4 || *asked != 1 {
		t.Errorf("a read of both stores: %d entries after %d requests, want 4 after 1", page.Total, *asked)
	}
	for _, input := range []string{"team:notes/plan", "crew:notes/plan"} {
		if got := body(t, s, input); got != "theirs\n" {
			t.Errorf("%s = %q", input, got)
		}
	}

	*asked = 0
	hostCommit(t, b, team, map[string]string{planFile: "later\n"})
	b.host.move(team, movedRepo(team))
	out := syncAll(t, s)
	if len(out) != 2 || *asked != 1 {
		t.Fatalf("Sync = %+v after %d requests, want both stores after 1", out, *asked)
	}
	for i, st := range []Store{crew, team} {
		if out[i].Err != nil || out[i].Store.Key != st.Key || out[i].Store.Repo != movedRepo(team) || out[i].MovedFrom != team.Repo || !out[i].LastSync.Equal(clock.now()) {
			t.Errorf("outcome of %s = %+v", st.Name, out[i])
		}
		if e := entryOf(t, s, st.Key); e.Repo != movedRepo(team) {
			t.Errorf("entry of %s = %+v", st.Name, e.Repo)
		}
	}
}

// Every store that a read covers is served at the head that the least of their
// sync ages asks for, whichever is read first.
func TestAReadSyncsForTheLeastAgeItCovers(t *testing.T) {
	t.Parallel()
	for _, eager := range []string{"team", "crew"} {
		b, s, team, crew, _ := twins(t)
		asked := headReads(s)
		saveSettings(t, s, eager, func(set *StoreSettings) { set.SyncTTL = new(time.Duration(0)) })
		hostCommit(t, b, team, map[string]string{"notes/" + idC + "-late.md": "findme\n"})
		hostCommit(t, b, crew, map[string]string{"notes/" + idC + "-late.md": "findme\n"})
		page, err := s.Search(t.Context(), SearchRequest{Terms: "findme"})
		if err != nil || page.Total != 2 || *asked != 1 {
			t.Errorf("%s has age zero: search = %+v, %v, after %d requests", eager, page, err, *asked)
		}
		*asked = 0
		other := map[string]string{"team": "crew", "crew": "team"}[eager]
		if body(t, s, other+":notes/plan"); *asked != 0 {
			t.Errorf("a read of %s alone asked the host %d times", other, *asked)
		}
	}
}

func TestAFailedSyncIsTheNoticeOfEachStoreOfTheRepository(t *testing.T) {
	t.Parallel()
	b, s, _, _, clock := twins(t)
	clock.add(DefaultSyncTTL)
	b.down(true)
	page, err := s.List(t.Context(), ListRequest{Recursive: true})
	if err != nil || page.Total != 4 || len(page.Notices) != 2 {
		t.Fatalf("List = %+v, %v; want a notice for each store", page, err)
	}
	for _, n := range page.Notices {
		if !hasCode(n.Cause, fault.CodeUpstreamError) || n.Commit == "" || !n.LastSync.Equal(syncedAt) {
			t.Errorf("notice = %+v", n)
		}
	}
}

// Each store falls back to the commit of its own index, so the record of an own
// write stays until no index is older than it.
func TestOwnWriteIsKeptUntilEveryIndexHoldsIt(t *testing.T) {
	t.Parallel()
	b, s, team, crew, _ := twins(t)
	hostCommit(t, b, crew, map[string]string{"notes/" + idC + "-late.md": "late\n"})
	out, err := s.MetaSet(t.Context(), Input{Text: "team:notes/plan"}, "status", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	if own := lastSync(t, s, team).Own; own == nil || own.Commit != out.Commit {
		t.Fatalf("own write = %+v after the index of team alone holds it, want %s", own, out.Commit)
	}

	// The clone has the new document of crew at its head, and not its content.
	s.hook(hooks{fetch: func([]string, func() error) error { return errors.New("unreachable") }})
	got, err := get(t, s, "crew:notes/plan")
	if err != nil {
		t.Fatal(err)
	}
	wantNotice(t, got.Notices, crew, syncedAt, out.Commit)
	if lastSync(t, s, team).Own == nil {
		t.Error("a read that fell back to an older index dropped the own write")
	}

	s.unhook()
	body(t, s, "crew:notes/plan")
	if own := lastSync(t, s, team).Own; own != nil {
		t.Errorf("own write = %+v once every index holds it", own)
	}
}

func TestOwnWriteIsNotKeptForAStoreNeverIndexed(t *testing.T) {
	t.Parallel()
	_, s, team, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	addTwin(t, s, team, "crew")
	if _, err := s.MetaSet(t.Context(), Input{Text: "team:notes/plan"}, "status", "accepted"); err != nil {
		t.Fatal(err)
	}
	if own := lastSync(t, s, team).Own; own != nil {
		t.Errorf("own write = %+v, want it dropped", own)
	}
}

func TestForgetKeepsWhatOtherStoresUse(t *testing.T) {
	t.Parallel()
	b, s, team, crew, _ := twins(t)
	apart := b.init(t, s, "apart", "")
	for _, st := range []Store{team, crew} {
		if _, err := s.GetAttachment(t.Context(), Input{Text: st.Name + ":notes/plan"}, "x.txt"); err != nil {
			t.Fatal(err)
		}
	}
	setReadOnly(t, s, "crew", true)
	saveSettings(t, s, "team", func(set *StoreSettings) { set.SyncTTL = new(time.Hour) })
	listAll(t, s)
	co := checkOut(t, s, "team:notes/other")
	l := s.layout
	ofRepo := []string{l.repoDir(team.repoKey), l.syncFile(team.repoKey)}
	there := func(when string, want bool, paths ...string) {
		t.Helper()
		for _, p := range paths {
			if exists(t, p) != want {
				t.Errorf("%s: exists(%s) = %v", when, p, !want)
			}
		}
	}

	out, err := s.Forget(t.Context(), "crew")
	if err != nil || out.Store.Key != crew.Key || out.Path != "" || out.OnlyCopy {
		t.Errorf("Forget(crew) = %+v, %v; want the repository kept", out, err)
	}
	there("crew forgotten", true, append(ofRepo, co.Path, l.readsDir(team.Key), l.repoDir(apart.repoKey), l.syncFile(apart.repoKey))...)
	there("crew forgotten", false, l.readsDir(crew.Key), l.recordsDir(crew.Key))
	wantOnly(t, s, "apart", "team")
	if set, err := s.ReadSettings(t.Context(), "team"); err != nil || *set.SyncTTL != time.Hour {
		t.Errorf("settings of team = %+v, %v", set, err)
	}
	b.down(true)
	if got := body(t, s, "team:notes/plan"); got != planText {
		t.Errorf("team:notes/plan = %q", got)
	}
	b.down(false)

	if _, err := s.Discard(t.Context(), co.Path); err != nil {
		t.Fatal(err)
	}
	if out, err = s.Forget(t.Context(), "team"); err != nil || out.Path != l.repoDir(team.repoKey) {
		t.Errorf("Forget(team) = %+v, %v; want the repository deleted", out, err)
	}
	there("team forgotten", false, append(ofRepo, l.repoStateDir(team.repoKey), l.readsDir(team.Key), l.recordsDir(team.Key))...)
	there("team forgotten", true, l.repoDir(apart.repoKey), l.syncFile(apart.repoKey), l.repoLock(team.repoKey))
	wantOnly(t, s, "apart")
}

func TestLocksOfTwoStoresInOneRepository(t *testing.T) {
	t.Parallel()
	_, s, team, crew, _ := twins(t)
	ctx := t.Context()
	mine := checkOut(t, s, "team:notes/plan")
	theirs := checkOut(t, s, "crew:notes/plan")
	fresh, err := s.Create(ctx, "crew:notes/fresh")
	if err != nil {
		t.Fatal(err)
	}
	// A ref of the former form is no lock of either.
	dir := hostDir(t, s, team)
	gittest.Run(t, dir, "update-ref", "refs/locks/"+idB, gittest.Run(t, dir, "rev-parse", lockRef(team, idA)))
	for name, want := range map[string][]string{"team": {mine.ID}, "crew": {theirs.ID, fresh.ID}} {
		list, err := s.ListLocks(ctx, name)
		var ids []string
		for _, l := range list.Locks {
			ids = append(ids, l.ID)
		}
		slices.Sort(ids)
		slices.Sort(want)
		if err != nil || !slices.Equal(ids, want) {
			t.Errorf("locks of %s = %v, %v; want %v", name, ids, err, want)
		}
	}
	if got, err := s.GetLock(ctx, Input{Text: "team:notes/other"}); err != nil || got.Lock != nil {
		t.Errorf("a ref of the former form is read as %+v, %v", got.Lock, err)
	}
	if out, err := s.ForceRelease(ctx, Input{Text: "team:notes/plan"}); err != nil || out.Lock == nil {
		t.Errorf("ForceRelease = %+v, %v", out, err)
	}
	if out := checkInEdited(t, s, theirs.Path); out.Lock != LockReleased {
		t.Errorf("checkin = %+v, want its own lock released", out)
	}
	if e := entryOf(t, s, crew.Key); e.repoKey != team.repoKey {
		t.Errorf("entry = %+v", e)
	}
}

// The alias is a name on this machine alone, and a lock is read on every one.
func TestLockRefHasTheStoresOwnName(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	initStore(t, s, "scratch", "")
	st := initStore(t, s, "scratch", "mine")
	commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
	checkOut(t, s, "mine:plan")
	if got := locksOf(t, s, st); !slices.Equal(got, []string{idA}) || st.AddressName != "mine" {
		t.Errorf("locks of %+v = %v", st, got)
	}
}

func checkInEdited(t *testing.T, s *Stores, path string) CheckedIn {
	t.Helper()
	writeFile(t, path, "edited\n")
	return checkIn(t, s, path)
}

// The only driver that a config can name is the default of GitHub, so the store
// here is taken for one on a host with no default.
func TestDriverChangeIsRefusedForALockOfAnyStore(t *testing.T) {
	t.Parallel()
	b, s, team, _, _ := twins(t)
	s.settings.Vocabulary.KindTools = map[string]string{"document": "kb"}
	if _, err := s.SetAlias(t.Context(), "crew", "mates"); err != nil {
		t.Fatal(err)
	}
	b.init(t, s, "apart", "")
	lockElsewhere(t, s, entryOf(t, s, registered(t, s)[0].Key), idA)
	co, err := s.CheckoutConfig(t.Context(), "team")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, co.Path, "driver: \"github-api\"\n"+configWith("team", docformat.PolicyExclusive, testFields))
	checkin := func(tool *Stores) error {
		t.Helper()
		open, err := tool.openCheckout(t.Context(), co.Path)
		if err != nil {
			t.Fatal(err)
		}
		_, locks, err := tool.hostOf(t.Context(), nil, open.st)
		if err != nil {
			t.Fatal(err)
		}
		held, err := locks.Count(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		open.st.Backend = BackendGitLab
		c := &committer{stores: tool, out: &CheckedIn{}, w: &branchWriter{stores: tool, st: open.st, author: gitcli.Signature{Name: "a", Email: "a@example.com"}, cost: &githost.Cost{}}}
		return tool.withStore(t.Context(), open.st, func() error {
			if c.edit, err = tool.readEdit(t.Context(), open); err != nil {
				return err
			}
			_, err = c.buildConfig(t.Context(), open.rec.Base, held)
			return err
		})
	}
	if err := checkin(s); err != nil {
		t.Errorf("with no lock in the repository: %v", err)
	}

	lockElsewhere(t, s, team, idA)
	wantHolds(t, "message", wantCode(t, checkin(s), "CONFLICT", 5).Message, ": store team holds 1 lock")
	forceRelease(t, s, team, idA)

	lockElsewhere(t, s, Store{Key: team.Key, Name: "crew", Backend: team.Backend, Repo: team.Repo}, idA)
	p := wantCode(t, checkin(s), "CONFLICT", 5)
	if want := "the driver of store team cannot change while its repository holds a lock of any store: store crew holds 1 lock"; p.Message != want {
		t.Errorf("message = %q, want %q", p.Message, want)
	}
	if want := "keep the driver as it is, or first have every checkout of store crew checked in or discarded on every machine"; p.Fix != want {
		t.Errorf("fix = %q, want %q", p.Fix, want)
	}

	far := Store{Name: "far", Backend: team.Backend, Repo: team.Repo}
	lockElsewhere(t, s, far, idA)
	lockElsewhere(t, s, far, idB)
	script := as(s, scriptKind)
	p = wantCode(t, checkin(script), "CONFLICT", 5)
	wantHolds(t, "message", p.Message, "store crew holds 1 lock, and store far, which is not registered here, holds 2 locks")
	wantHolds(t, "fix", p.Fix, "every checkout of store crew and of store far checked in or discarded on every machine",
		"for store crew, in kb, the tool for stores of kind document", "for store far, in the tool for its kind")
	for _, text := range []string{p.Message, p.Fix} {
		if strings.Contains(text, "apart") || strings.Contains(strings.ToLower(text), "release") {
			t.Errorf("%q names a store without a lock, or a release", text)
		}
	}
}

func TestDoctorChecksARepositoryOnce(t *testing.T) {
	t.Parallel()
	b, s, team, _, _ := twins(t)
	asked := map[string]int{}
	count := func(what string) func() error { return func() error { asked[what]++; return nil } }
	s.hook(hooks{repoInfo: count("info"), probeWrite: count("probe"), pushRule: func(_ string, call func() (githost.PushRule, error)) (githost.PushRule, error) {
		asked["rule"]++
		return call()
	}})
	// Both stores hold every document, which their ids show.
	wantCodes(t, doctorOf(t, s), CheckInterruptedMove, CheckInterruptedMove)
	if asked["info"] != 1 || asked["probe"] != 1 || asked["rule"] != 1 {
		t.Errorf("the host was asked %v, want each once", asked)
	}
	setReadOnly(t, s, "crew", true)
	if doctorOf(t, s); asked["probe"] != 2 {
		t.Errorf("a repository with one store to write was probed %d times", asked["probe"]-1)
	}
	setReadOnly(t, s, "crew", false)
	s.unhook()

	once := func(what, code string) CheckResult {
		t.Helper()
		r := resultOf(t, doctorOf(t, s), code)
		if r.Subject != "crew" && r.Subject != "" {
			t.Errorf("%s: subject = %q, want the first store or none", what, r.Subject)
		}
		return r
	}
	writeFile(t, s.layout.syncFile(team.repoKey), "{")
	once("sync record", "CONFIG_INVALID")
	if err := s.withStore(t.Context(), team, func() error { return s.writeSync(team.repoKey, syncRecord{Synced: syncedAt}) }); err != nil {
		t.Fatal(err)
	}
	b.down(true)
	once("host", CheckIncomplete)
	b.down(false)
	b.host.move(team, movedRepo(team))
	once("move", CheckRepoMoved)
	t.Run("directory", func(t *testing.T) {
		chmod(t, filepath.Join(s.layout.repoDir(team.repoKey), "objects"), 0o500)
		once("directory", CheckStoreUnwritable)
	})
	t.Run("sync record directory", func(t *testing.T) {
		chmod(t, s.layout.repoStateDir(team.repoKey), 0o500)
		wantHolds(t, "problem", once("directory", CheckStoreUnwritable).Problem, "every sync needs")
	})
}

func TestDoctorReadOnlyFixNamesEachStoreThatIsWritten(t *testing.T) {
	t.Parallel()
	_, s, _, _, _ := twins(t)
	s.hook(hooks{probeWrite: func() error { return fault.CodePermissionDenied.New("the token cannot write", "use another token") }})
	const crew, team = "run kb config set stores.crew.readonly true", "run kb config set stores.team.readonly true"
	wantInOrder(t, resultOf(t, doctorOf(t, s), "PERMISSION_DENIED").Fix, crew+" and "+team)
	setReadOnly(t, s, "crew", true)
	if fix := resultOf(t, doctorOf(t, s), "PERMISSION_DENIED").Fix; !strings.HasSuffix(fix, team) || strings.Contains(fix, crew) {
		t.Errorf("fix = %q, want the store that is not read-only yet alone", fix)
	}
}

// A lookup of one operation can need a sync that an earlier one did not.
func TestALaterLookupSyncsForALesserTTL(t *testing.T) {
	t.Parallel()
	_, s, team, crew, _ := twins(t)
	asked := headReads(s)
	rd := newReading()
	for _, step := range []struct {
		st   Store
		ttl  time.Duration
		want int
	}{{team, time.Hour, 0}, {crew, 0, 1}, {team, 0, 1}} {
		if err := rd.syncFirst(t.Context(), s, step.st, step.ttl); err != nil {
			t.Fatal(err)
		}
		if *asked != step.want {
			t.Errorf("%s within %v: %d requests, want %d", step.st.Name, step.ttl, *asked, step.want)
		}
	}
}

func TestAStoreOfAnotherKindDoesNotShortenTheTTL(t *testing.T) {
	t.Parallel()
	_, s, _, crew, _ := twins(t)
	// Both stores read one config.cue, so only the index can give crew another kind.
	sqlExec(t, s, "UPDATE stores SET kind = 'script' WHERE key = '"+crew.Key+"'")
	saveSettings(t, s, "crew", func(set *StoreSettings) { set.SyncTTL = new(time.Duration(0)) })
	asked := headReads(s)
	if page := listAll(t, s); page.Total != 2 || *asked != 0 {
		t.Errorf("a read that leaves out crew: %d entries after %d requests, want those of team after none", page.Total, *asked)
	}
}

func TestEachNoticeHasTheAddressThatARepositoryMovedTo(t *testing.T) {
	t.Parallel()
	b, s, team, _, clock := twins(t)
	hostCommit(t, b, team, map[string]string{planFile: "theirs\n"})
	b.host.move(team, movedRepo(team))
	clock.add(DefaultSyncTTL)
	s.hook(hooks{fetchCommits: func() error { return errors.New("unreachable") }})
	page, err := s.List(t.Context(), ListRequest{Recursive: true})
	if err != nil || len(page.Notices) != 2 {
		t.Fatalf("List = %+v, %v; want a notice for each store", page, err)
	}
	moves := 0
	for _, n := range page.Notices {
		if n.Store.Repo != movedRepo(team) || n.Cause == nil {
			t.Errorf("notice = %+v, want the new address and a cause", n)
		}
		if n.MovedFrom != (Repo{}) {
			moves++
		}
	}
	if moves != 1 {
		t.Errorf("the move is reported %d times, want once", moves)
	}
}

func TestSyncGoesOnWhenOneStoreOfTheRepositoryIsForgotten(t *testing.T) {
	t.Parallel()
	b, s, team, crew, _ := twins(t)
	head := hostCommit(t, b, team, map[string]string{planFile: "theirs\n"})
	s.hook(hooks{repoInfo: func() error {
		_, err := s.updateRegistry(t.Context(), func(reg registry) (registry, error) { return reg.without(team.Key), nil })
		return err
	}})
	if got, err := s.syncClone(t.Context(), nil, team, 0); err != nil || !got.Moved || headOf(t, s, crew) != head {
		t.Errorf("syncClone = %+v, %v; want the clone at %s for crew", got, err, head)
	}
}
