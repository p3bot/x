package docstore

import (
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// project is the stores docs, of documents, and tools, of scripts, of one hosted
// repository, with the tool for each, both synced at syncedAt by the clock.
func project(t *testing.T) (b *backend, kb, oi *Stores, docs, tools Store, clock *testClock) {
	t.Helper()
	b = newHostedBackend(t)
	b.shared = true
	kb, oi, docs, tools = b.twoKinds(t)
	clock = &testClock{t: syncedAt}
	kb.now, oi.now = clock.now, clock.now
	syncAll(t, kb)
	listAll(t, kb)
	listAll(t, oi)
	return b, kb, oi, docs, tools, clock
}

// importTo commits what the fast-import commands do to the head of the repository
// in dir.
func importTo(t *testing.T, dir string, commands ...string) {
	t.Helper()
	gittest.RunInput(t, dir, "commit refs/heads/main\ncommitter W <w@example.com> 1800000000 +0000\ndata 4\nmove\n"+
		"from refs/heads/main^0\n"+strings.Join(commands, "\n")+"\n", "fast-import", "--quiet")
}

func storeConfig(name string) string { return declared + "name: \"" + name + "\"\nfields: {}\n" }

// outcomes registers a repository again, and returns what became of each store by
// its directory.
func outcomes(t *testing.T, s *Stores, repo Repo, aliases ...string) map[string]RegisterOutcome {
	t.Helper()
	got, err := s.Register(t.Context(), repo.String(), aliased(aliases...))
	if err != nil {
		t.Fatalf("Register(%s): %v", repo, err)
	}
	out := map[string]RegisterOutcome{}
	for _, o := range got.Stores {
		out[o.Directory] = o
	}
	return out
}

var hostedRepo = Repo{Host: gitHubHost, Owner: "owner", Name: "repo"}

// registryOnDisk is the registry file.
func registryOnDisk(t *testing.T, s *Stores) string {
	t.Helper()
	b, err := os.ReadFile(s.layout.registryFile())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRegisterReportsEachStoreOfARepository(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{
		"docs/config.cue":           storeConfig("team"),
		"docs/" + idA + "-plan.md":  "plan\n",
		"broken/config.cue":         declared + "name: \"broken\"\n",
		"garbled/config.cue":        "format: \"docstore\nname\n",
		"taken/config.cue":          storeConfig("other"),
		"installer/config.cue":      "tools: [\"kb\"]\n",
		"deep/examples/config.cue":  storeConfig("deep"),
		"scripts/config.cue":        declare(scriptKind.StoreKind) + "name: \"tools\"\nfields: {}\n",
		"with space [x]/config.cue": storeConfig("spaced"),
	})
	fetches := recordFetches(s, nil)
	got := outcomes(t, s, hostedRepo)
	if len(fetches.all) != 1 || len(fetches.all[0]) != 7 {
		t.Errorf("fetched %v, want the config.cue files alone, once", fetches.all)
	}
	if len(got) != 6 {
		t.Errorf("outcomes = %+v, want six", got)
	}
	for dir, want := range map[string]struct {
		name string
		kind docformat.StoreKind
	}{"docs": {"team", testKind.StoreKind}, "scripts": {"tools", scriptKind.StoreKind}, "with space [x]": {"spaced", testKind.StoreKind}} {
		if o := got[dir]; o.Err != nil || o.Store.Name != want.name || o.Store.Directory != dir || o.Kind != want.kind || o.Existing || o.Name != want.name {
			t.Errorf("outcome of %s = %+v", dir, o)
		}
	}
	for dir, want := range map[string]struct {
		code string
		exit int
		fix  []string
	}{
		"broken":  {"STORE_CONFIG_INVALID", 78, []string{"ask the user to correct broken/config.cue", "run kb store register " + hostedAddress}},
		"garbled": {"STORE_CONFIG_INVALID", 78, []string{"ask the user whether garbled is a store", "correct garbled/config.cue", "run kb store register " + hostedAddress}},
		"taken":   {"CONFLICT", 5, []string{"run kb store register " + hostedAddress + " --alias other=<alias>"}},
	} {
		o := got[dir]
		wantInOrder(t, wantCode(t, o.Err, want.code, want.exit).Fix, want.fix...)
		if o.Store != (Store{}) || o.Existing {
			t.Errorf("outcome of %s = %+v, want no store", dir, o)
		}
	}
	wantOnly(t, s, "other", "spaced", "team", "tools")
	wantNoLeftovers(t, s, 2)
	if got := body(t, s, "team:plan"); got != "plan\n" {
		t.Errorf("body = %q", got)
	}

	commitTo(t, fake.Dir(), map[string]string{"broken/config.cue": storeConfig("broken"), "garbled/config.cue": storeConfig("garbled")})
	again := outcomes(t, s, hostedRepo, "other=theirs")
	for _, dir := range []string{"broken", "garbled", "taken"} {
		if o := again[dir]; o.Err != nil || o.Existing || o.Store.Directory != dir {
			t.Errorf("outcome of %s = %+v, want it added", dir, o)
		}
	}
	if again["taken"].Store.AddressName != "theirs" {
		t.Errorf("store = %+v, want its alias", again["taken"].Store)
	}
	for _, dir := range []string{"docs", "scripts", "with space [x]"} {
		if o := again[dir]; o.Err != nil || !o.Existing || o.Store != got[dir].Store {
			t.Errorf("outcome of %s = %+v, want it as before", dir, o)
		}
	}
}

func TestRegisterThatAddsNothingLeavesNothing(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{"a/config.cue": storeConfig("other"), "b/config.cue": "format: \"docstore\"\n"})
	before := snapshot(t, s.layout)
	got, err := s.Register(t.Context(), hostedAddress, nil)
	if err != nil || got.Path != "" || len(got.Stores) != 2 || got.Stores[0].Err == nil || got.Stores[1].Err == nil {
		t.Errorf("Register = %+v, %v; want an error for each of the two stores", got, err)
	}
	wantUnchanged(t, s, maps.Clone(before))

	_, err = s.Register(t.Context(), hostedAddress, map[string]string{"other": "theirs", "none": "x"})
	if p := wantCode(t, err, "INVALID_ARGUMENT", 2); !slices.Equal(p.ValidValues, []string{"other"}) {
		t.Errorf("valid values = %v", p.ValidValues)
	}
	wantUnchanged(t, s, before)
}

func TestRegisterOfStoresWithOneName(t *testing.T) {
	t.Parallel()
	// sameName asserts the error of a store that shares its name.
	sameName := func(t *testing.T, o RegisterOutcome, dirs ...string) {
		t.Helper()
		p := wantCode(t, o.Err, "CONFLICT", 5)
		wantHolds(t, "fix", p.Fix, append(dirs, "copy", "another name in its config.cue", "run kb store register "+hostedAddress)...)
		if strings.Contains(p.Fix, "alias") {
			t.Errorf("fix = %q offers an alias", p.Fix)
		}
	}
	t.Run("none registered", func(t *testing.T) {
		t.Parallel()
		_, s := hostedStores(t, map[string]string{"new/config.cue": storeConfig("team"), "old/config.cue": storeConfig("team"), "crew/config.cue": storeConfig("crew")})
		got := outcomes(t, s, hostedRepo, "team=t")
		sameName(t, got["new"], "new", "old")
		sameName(t, got["old"], "new", "old")
		if got["crew"].Err != nil {
			t.Errorf("crew = %v", got["crew"].Err)
		}
		wantOnly(t, s, "crew", "other")
	})
	t.Run("one registered", func(t *testing.T) {
		t.Parallel()
		fake, s := hostedStores(t, map[string]string{"old/config.cue": storeConfig("team")})
		first := register(t, s, hostedAddress)
		commitTo(t, fake.Dir(), map[string]string{"new/config.cue": storeConfig("team"), "copy/config.cue": storeConfig("team")})
		registry := registryOnDisk(t, s)
		got := outcomes(t, s, hostedRepo)
		if o := got["old"]; o.Err != nil || !o.Existing || o.Store != first.Store {
			t.Errorf("registered store = %+v, want it as it was", o)
		}
		sameName(t, got["new"], "stays registered from old", "new")
		sameName(t, got["copy"], "stays registered from old", "copy")
		if after := registryOnDisk(t, s); after != registry {
			t.Errorf("registry = %s, want %s", after, registry)
		}

		// Its own directory is gone, and which of the two is it cannot be told.
		commitTo(t, fake.Dir(), map[string]string{"old/config.cue": gone})
		got = outcomes(t, s, hostedRepo)
		for _, dir := range []string{"old", "new", "copy"} {
			sameName(t, got[dir], "copy", "new")
		}
		if after := registryOnDisk(t, s); after != registry {
			t.Errorf("registry = %s, want %s", after, registry)
		}
		commitTo(t, fake.Dir(), map[string]string{"copy/config.cue": gone})
		if o := outcomes(t, s, hostedRepo)["new"]; o.Err != nil || o.FormerDirectory != "old" || o.Store.Key != first.Store.Key {
			t.Errorf("once one is left: %+v, want the entry moved there", o)
		}
	})
	t.Run("create", func(t *testing.T) {
		t.Parallel()
		fake, s := hostedStores(t, map[string]string{"old/config.cue": storeConfig("team")})
		head := hostHead(t, fake)
		for _, registered := range []bool{false, true} {
			_, err := s.InitHosted(t.Context(), NewHostedStore{Repo: hostedAddress, Directory: "new", Name: "team", Alias: "t"})
			p := wantCode(t, err, "CONFLICT", 5)
			wantInOrder(t, p.Fix, "choose another name for the new store", "run kb store init <name> "+hostedAddress+" <directory>")
			if strings.Contains(p.Fix, "alias") || hostHead(t, fake) != head {
				t.Errorf("registered %v: fix = %q, or the host changed", registered, p.Fix)
			}
			register(t, s, hostedAddress)
		}
	})
}

func TestMovedStoreWorksOnceRegisteredAgain(t *testing.T) {
	t.Parallel()
	_, kb, _, docs, tools, clock := project(t)
	ctx, dir := t.Context(), hostDir(t, kb, docs)
	if _, err := kb.SetAlias(ctx, "docs", "d"); err != nil {
		t.Fatal(err)
	}
	saveSettings(t, kb, "docs", func(set *StoreSettings) { set.SyncTTL = new(time.Hour) })
	co := checkOut(t, kb, idA)
	write(t, kb, docs, WriteStaged, kb.set(t, idA, "status", "accepted"))
	writeFile(t, co.Path, "mine\n")
	att, err := kb.Attach(ctx, co.Path, writeTemp(t, "png"), "new.png")
	if err != nil {
		t.Fatal(err)
	}

	importTo(t, dir, "D docs/notes/"+idB+"-other.md", "D docs/"+rowPath(t, idB))
	importTo(t, dir, "R docs papers")
	clock.add(2 * time.Hour)
	_, err = kb.Get(ctx, Input{Text: "docs:notes/plan"})
	if p := wantCode(t, err, "STORE_CONFIG_MISSING", 78); !strings.Contains(p.Fix, "run kb store register "+docs.Repo.String()+" again") {
		t.Errorf("fix = %q", p.Fix)
	}

	got := outcomes(t, kb, docs.Repo)
	if o := got["papers"]; o.Err != nil || !o.Existing || o.FormerDirectory != "docs" || o.Store.Key != docs.Key || o.Store.Alias != "d" || o.Store.Directory != "papers" {
		t.Errorf("outcome = %+v, want docs moved to papers", o)
	}
	if o := got["tools"]; o.Err != nil || !o.Existing || o.FormerDirectory != "" || o.Store != tools {
		t.Errorf("outcome of tools = %+v", o)
	}
	if set, err := kb.ReadSettings(ctx, "d"); err != nil || *set.SyncTTL != time.Hour {
		t.Errorf("settings = %+v, %v", set, err)
	}
	if page := listAll(t, kb); page.Total != 1 || page.Items[0].Document.ID != idA {
		t.Errorf("List = %+v, want the document deleted before the move left out", page)
	}

	// The checkout is of the store as it was at its old directory.
	d, err := kb.Diff(ctx, co.Path)
	if err != nil || !strings.Contains(string(d.Text), "+mine") || strings.Contains(string(d.Text), "docs/") {
		t.Errorf("Diff = %s, %v", d.Text, err)
	}
	if m := metaGet(t, kb, idA); m.Live == nil || !metaField(m, "status").Staged {
		t.Errorf("metadata = %+v, want the staged status", m.Fields)
	}
	wantCodes(t, doctorOf(t, kb))
	out := checkIn(t, kb, co.Path)
	if out.Lock != LockReleased || !slices.Equal(out.Added, []string{filepath.Base(att.Path)}) {
		t.Errorf("checkin = %+v", out)
	}
	moved := entryOf(t, kb, docs.Key)
	if got := committed(t, kb, moved, planFile); got != "mine" {
		t.Errorf("plan = %q", got)
	}
	wantHolds(t, "row", committed(t, kb, moved, rowPath(t, idA)), "accepted", "summary")
	if left, err := gittest.RunErr(t, dir, "rev-parse", "--verify", "--quiet", "HEAD:docs"); err == nil {
		t.Errorf("the old directory is back as %s", left)
	}
}

// Its own document changed at the head too, so the checkin rebases across the move.
func TestCheckoutRebasedAcrossAMove(t *testing.T) {
	t.Parallel()
	_, kb, _, docs, _, _ := project(t)
	co := checkOut(t, kb, idA)
	write(t, kb, docs, WriteStaged, kb.set(t, idA, "status", "accepted"))
	writeFile(t, co.Path, "# The plan\nmine\n")
	dir := hostDir(t, kb, docs)
	importTo(t, dir, "R docs papers")
	commitTo(t, dir, map[string]string{"papers/" + planFile: "theirs\n# The plan\n", "papers/" + rowPath(t, idA): strings.Replace(planRow, "old", "new", 1)})
	outcomes(t, kb, docs.Repo)

	// The process dies with the rebase recorded, and another finishes it.
	steps := 0
	kb.rebaseStep = func() {
		if steps++; steps == 1 {
			panic("died")
		}
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = kb.Checkin(t.Context(), co.Path)
	}()
	recs, err := kb.records(docs.Key)
	if err != nil || len(recs) != 1 || recs[0].Pending == nil || recs[0].BaseDir != "docs" || recs[0].Pending.HeadDir != "papers" {
		t.Fatalf("records = %+v, %v; want a rebase from docs onto papers", recs, err)
	}
	replaceClone(t, kb, "docs")
	_, err = kb.Checkin(t.Context(), co.Path)
	if !hasCode(err, CodeRebased) && !hasCode(err, CodeConflicted) {
		t.Fatalf("checkin = %v, want the rebase finished", err)
	}
	if recs, err = kb.records(docs.Key); err != nil || recs[0].BaseDir != "papers" || recs[0].RowBaseDir != "papers" {
		t.Errorf("records = %+v, %v; want them at papers", recs, err)
	}
	writeFile(t, co.Path, "both\n")
	checkIn(t, kb, co.Path)
	row := committed(t, kb, entryOf(t, kb, docs.Key), rowPath(t, idA))
	wantHolds(t, "row", row, "accepted", "new")
}

func TestReadOfTheOldDirectoryWhileTheHostIsDown(t *testing.T) {
	t.Parallel()
	b, kb, _, docs, _, _ := project(t)
	built := headOf(t, kb, docs)
	dir := hostDir(t, kb, docs)
	importTo(t, dir, "R docs papers")
	commitTo(t, dir, map[string]string{"papers/" + planFile: "later\n"})
	if o := outcomes(t, kb, docs.Repo)["papers"]; o.FormerDirectory != "docs" {
		t.Fatalf("outcome = %+v", o)
	}
	b.down(true)
	got, err := get(t, kb, "docs:notes/plan")
	if err != nil || string(got.Body) != "# The plan\n" || got.Commit != built {
		t.Fatalf("Get = %+v, %v; want what the index was built at", got, err)
	}
	if len(got.Notices) != 1 || got.Notices[0].Commit != built || !hasCode(got.Notices[0].Cause, fault.CodeUpstreamError) {
		t.Errorf("notices = %+v", got.Notices)
	}
	m, err := kb.MetaGet(t.Context(), Input{Text: "docs:notes/plan"})
	if err != nil || m.ConfigErr != nil || metaField(m, "summary").Value.String() != `"old"` || len(m.Notices) == 0 {
		t.Errorf("MetaGet = %+v, %v", m, err)
	}
	b.down(false)
	if got := body(t, kb, "docs:notes/plan"); got != "later\n" {
		t.Errorf("body = %q once the host is back", got)
	}
}

// refusesContent asserts that each operation on the content of docs fails as a store
// that is not in its directory does, with a fix that holds the parts.
func refusesContent(t *testing.T, kb *Stores, co, config string, fix ...string) {
	t.Helper()
	ctx, doc := t.Context(), Input{Text: "docs:notes/plan"}
	for name, op := range map[string]func() error{
		"get":        func() error { _, err := kb.Get(ctx, doc); return err },
		"get by id":  func() error { _, err := kb.Get(ctx, Input{Text: idA}); return err },
		"meta get":   func() error { _, err := kb.MetaGet(ctx, doc); return err },
		"attachment": func() error { _, err := kb.GetAttachment(ctx, doc, "x.png"); return err },
		"list":       func() error { _, err := kb.List(ctx, ListRequest{Dir: "docs:"}); return err },
		"search": func() error {
			_, err := kb.Search(ctx, SearchRequest{Terms: "plan", Stores: []string{"docs"}})
			return err
		},
		"config":          func() error { _, err := kb.ReadConfig(ctx, "docs"); return err },
		"config checkout": func() error { _, err := kb.CheckoutConfig(ctx, "docs"); return err },
		"checkout":        func() error { _, err := kb.Checkout(ctx, doc); return err },
		"create":          func() error { _, err := kb.Create(ctx, "docs:notes/new"); return err },
		"checkin":         func() error { _, err := kb.Checkin(ctx, co); return err },
		"config checkin":  func() error { _, err := kb.Checkin(ctx, config); return err },
		"diff":            func() error { _, err := kb.Diff(ctx, co); return err },
		"attach":          func() error { _, err := kb.Attach(ctx, co, co, "y.png"); return err },
		"set":             func() error { _, err := kb.MetaSet(ctx, doc, "status", "draft"); return err },
		"order":           func() error { _, err := kb.Order(ctx, doc, Place{Rank: RankLast}); return err },
		"move":            func() error { _, err := kb.Move(ctx, doc, "docs:notes/moved", nil); return err },
		"delete":          func() error { _, err := kb.Delete(ctx, doc); return err },
		"reindex": func() error {
			out, err := kb.Reindex(ctx, "docs")
			if err != nil {
				return err
			}
			return out[0].Err
		},
	} {
		err := op()
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if p := fault.Payload(err); p.Code != "STORE_CONFIG_MISSING" {
			t.Errorf("%s = %v with code %s", name, err, p.Code)
		} else {
			wantHolds(t, name+" fix", p.Fix, fix...)
		}
	}
	d, err := kb.Details(ctx, "docs")
	if err != nil || !notHeld(d.ConfigErr) || !notHeld(d.KindErr) {
		t.Errorf("Details = %+v, %v; want the reason in it", d, err)
	}
}

// A list and a fragment find documents of the tool's own kind alone, so a store of
// another kind that is gone hides nothing from them. An alias can name a document of
// any kind.
func TestGoneStoreOfAnotherKindHasNoNotice(t *testing.T) {
	t.Parallel()
	_, kb, _, docs, _, clock := project(t)
	importTo(t, hostDir(t, kb, docs), "D tools")
	clock.add(DefaultSyncTTL)
	if page := listAll(t, kb); len(page.Notices) != 0 {
		t.Errorf("list: notices = %+v", page.Notices)
	}
	res, err := kb.Resolve(t.Context(), Input{Text: "pla"}, AcceptFind)
	if err != nil || !res.ByFragment || res.Address.String() != "docs:notes/plan" || len(res.Notices) != 0 {
		t.Errorf("fragment = %+v, %v", res, err)
	}
	_, err = kb.Resolve(t.Context(), Input{Text: "zebra"}, AcceptFind)
	wantCode(t, err, "STORE_CONFIG_MISSING", 78)
}

func TestStoreGoneFromItsDirectory(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(t *testing.T, dir string)
		files  []string
		// from reports that the last commit with the store's config is named.
		from bool
	}{
		"deleted": {func(t *testing.T, dir string) { importTo(t, dir, "D docs") }, []string{"tools"}, true},
		"replaced": {func(t *testing.T, dir string) {
			importTo(t, dir, "D docs")
			commitTo(t, dir, map[string]string{"docs/config.cue": storeConfig("crew"), "docs/" + planFile: "crew's\n", "docs/loose.md": "crew's\n"})
		}, []string{"docs", "tools"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, kb, oi, docs, tools, clock := project(t)
			ctx := t.Context()
			kb.settings.LockAgeWarning = new(time.Duration(0))
			co := checkOut(t, kb, idA)
			writeFile(t, co.Path, "mine\n")
			config, err := kb.CheckoutConfig(ctx, "docs")
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, config.Path, configWith("docs", docformat.PolicyOptimistic, testFields))
			lockElsewhere(t, kb, docs, idC[:9]+"3")
			dir := hostDir(t, kb, docs)
			tc.change(t, dir)
			docsTree := func() string {
				out, _ := gittest.RunErr(t, dir, "ls-tree", "HEAD", "docs")
				return out
			}
			theirs := docsTree()
			clock.add(DefaultSyncTTL)

			register := "run kb store register " + docs.Repo.String() + " again"
			// The read syncs, as its clone is old. What works on a checkout alone does not.
			_, err = get(t, kb, "docs:notes/plan")
			wantHolds(t, "fix", wantCode(t, err, "STORE_CONFIG_MISSING", 78).Fix, register)
			refusesContent(t, kb, co.Path, config.Path, register)
			h := doctorOf(t, kb)
			wantCodes(t, h, "STORE_CONFIG_MISSING")
			wantHolds(t, "fix", resultOf(t, h, "STORE_CONFIG_MISSING").Fix, register)
			synced := syncAll(t, kb)
			if len(synced) != 2 || !notHeld(synced[0].Err) || synced[1].Err != nil {
				t.Errorf("Sync = %+v, want docs alone to fail", synced)
			}

			// The other store of the repository goes on.
			if got := body(t, oi, idC); got != "# Sync everything\n" {
				t.Errorf("tools = %q", got)
			}
			if page := listAll(t, oi); page.Total != 1 {
				t.Errorf("List = %+v", page)
			}
			write(t, oi, tools, WriteCommitted, oi.set(t, idC, "status", "accepted"))
			if got, tip := headOf(t, oi, tools), tipOf(t, oi, tools); got != tip {
				t.Errorf("the clone is at %s, want the write %s", got, tip)
			}
			b.down(true)
			if _, err := oi.ReadConfig(ctx, "tools"); err != nil {
				t.Errorf("config of tools with the host down: %v", err)
			}
			_, err = kb.ReadConfig(ctx, "docs")
			wantHolds(t, "fix", wantCode(t, err, "STORE_CONFIG_MISSING", 78).Fix, register)
			b.down(false)

			got, err := kb.Register(ctx, docs.Repo.String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			o := got.Stores[0]
			p := wantCode(t, o.Err, "STORE_CONFIG_MISSING", 78)
			wantInOrder(t, p.Fix, "ask the user whether the store was removed on purpose", "run kb discard <path>", "run kb store forget docs", "restore the directory docs", "with git", "run kb sync docs")
			if o.Existing || o.Store != docs || strings.Contains(p.Fix, "register") || strings.Contains(p.Fix, "the last that held it") != tc.from {
				t.Errorf("outcome = %+v with fix %q", o, p.Fix)
			}

			// What is this machine's own still works.
			if out, err := kb.ForceRelease(ctx, Input{Text: idC[:9] + "3"}); err != nil || out.Lock == nil {
				t.Errorf("ForceRelease = %+v, %v", out, err)
			}
			saveSettings(t, kb, "docs", func(set *StoreSettings) { set.SyncTTL = new(time.Hour) })
			if _, err := kb.SetAlias(ctx, "docs", "d"); err != nil {
				t.Error(err)
			}
			if out, err := kb.Discard(ctx, co.Path); err != nil || out.Lock != LockReleased {
				t.Errorf("Discard = %+v, %v", out, err)
			}
			if _, err := kb.Discard(ctx, config.Path); err != nil {
				t.Error(err)
			}
			if out, err := kb.Forget(ctx, "docs"); err != nil || out.Path != "" {
				t.Errorf("Forget = %+v, %v; want the clone kept for tools", out, err)
			}
			if after := docsTree(); after != theirs {
				t.Errorf("docs on the host = %s, want %s", after, theirs)
			}
			if got := body(t, oi, idC); got != "# Sync everything\n" {
				t.Errorf("tools = %q", got)
			}
		})
	}
}

// wantLeftOut asserts that the only notice is that st was left out, and returns why.
func wantLeftOut(t *testing.T, what string, notices []Notice, st Store) error {
	t.Helper()
	if len(notices) != 1 {
		t.Errorf("%s: notices = %+v, want one", what, notices)
		return nil
	}
	n := notices[0]
	if want := (Notice{Store: st, Cause: n.Cause, LeftOut: true}); n != want || n.Cause == nil {
		t.Errorf("%s: notice = %+v, want store %s left out", what, n, st.AddressName)
	}
	return n.Cause
}

// A store with a fault of its own keeps no other from answering, and is never left
// out of an answer in silence.
func TestBrokenStoreLeavesTheOthersReadable(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		const idD, idE = "ddddddddd2", "eeeeeeeee2"
		for code, config := range map[string]string{
			"STORE_CONFIG_MISSING": gone,
			"STORE_CONFIG_INVALID": "format: \"docstore\"\nname: \"docs\"\n",
			"KIND_MISMATCH": declare(docformat.StoreKind{Name: testKind.Name, Extension: ".txt", Syntax: testKind.Syntax}) +
				"name: \"docs\"\nfields: {}\n",
		} {
			kb, oi, docs, _ := b.twoKinds(t)
			other := b.init(t, kb, "other", "")
			commitDocs(t, kb, other, map[string]string{idD + "-roadmap.md": "# Roadmap\n", idE + "-road.md": "# Road\n"})
			commitDocs(t, kb, docs, map[string]string{"config.cue": config})
			ctx := t.Context()
			leftOut := func(what string, notices []Notice) {
				t.Helper()
				wantCode(t, wantLeftOut(t, code+", "+what, notices, docs), code, 78)
			}

			list, err := kb.List(ctx, ListRequest{Recursive: true})
			if err != nil || list.Total != 2 {
				t.Errorf("%s: List = %+v, %v", code, list, err)
			}
			leftOut("list", list.Notices)
			found, err := kb.Search(ctx, SearchRequest{Terms: "roadmap"})
			if err != nil || found.Total != 1 {
				t.Errorf("%s: Search = %+v, %v", code, found, err)
			}
			leftOut("search", found.Notices)
			res, err := kb.Resolve(ctx, Input{Text: "roadm"}, AcceptFind)
			if err != nil || res.Address.String() != "other:roadmap" || !res.ByFragment {
				t.Errorf("%s: fragment = %+v, %v", code, res, err)
			}
			leftOut("fragment", res.Notices)
			_, err = kb.Resolve(ctx, Input{Text: "roa"}, AcceptFind)
			wantCode(t, err, "AMBIGUOUS", 2)
			carried, _, _ := fault.Result(err)
			if res, ok := carried.(Resolution); !ok {
				t.Errorf("%s: an ambiguous fragment carries %+v", code, carried)
			} else {
				leftOut("ambiguous fragment", res.Notices)
			}
			// An id is one document's, so nothing is missing from the answer.
			if res, err := kb.Resolve(ctx, Input{Text: idD}, AcceptExact); err != nil || len(res.Notices) != 0 {
				t.Errorf("%s: id = %+v, %v", code, res, err)
			}

			for what, input := range map[string]Input{"an id": {Text: idA}, "no match": {Text: "zebra"}} {
				_, err := kb.Resolve(ctx, input, AcceptFind)
				if wantCode(t, err, code, 78); err == nil {
					t.Errorf("%s: %s: no error", code, what)
				}
			}
			_, err = kb.AddAliases(ctx, Input{Text: idD}, "rm")
			wantCode(t, err, code, 78)
			if page, err := oi.List(ctx, ListRequest{Recursive: true}); code != "KIND_MISMATCH" && (err != nil || page.Total != 1) {
				t.Errorf("%s: the other tool's list = %+v, %v", code, page, err)
			}

			if _, err := kb.Forget(ctx, "other"); err != nil {
				t.Fatal(err)
			}
			_, err = kb.List(ctx, ListRequest{})
			wantCode(t, err, code, 78)
		}
	})
}

// A repository that holds no store is NO_STORE only when none was registered from it.
func TestRegisterAgainWhereNoStoreIsLeft(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig})
	st := register(t, s, hostedAddress).Store
	commitTo(t, fake.Dir(), map[string]string{configPath: gone, "main.go": "x"})
	got := outcomes(t, s, hostedRepo)
	o := got[testDir]
	if len(got) != 1 || o.Store != st || !notHeld(o.Err) {
		t.Errorf("outcomes = %+v, want the error of team", got)
	}
	if fix := fault.Payload(o.Err).Fix; strings.Contains(fix, "register") {
		t.Errorf("fix = %q", fix)
	}
}

func TestLocalStoreGoneFromItsDirectory(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{
		"config removed": "D scratch/config.cue", "directory renamed": "R scratch elsewhere",
		"another store's": "M 100644 inline scratch/config.cue\ndata 13\nname: \"crew\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, st := doctorStore(t, docformat.PolicyExclusive)
			importTo(t, s.layout.repoDir(st.repoKey), change)
			_, err := s.Get(t.Context(), Input{Text: "scratch:notes/plan"})
			_, writeErr := s.MetaSet(t.Context(), Input{Text: "scratch:notes/plan"}, "status", "draft")
			r := resultOf(t, doctorOf(t, s), "STORE_CONFIG_MISSING")
			for _, fix := range []string{wantCode(t, err, "STORE_CONFIG_MISSING", 78).Fix, wantCode(t, writeErr, "STORE_CONFIG_MISSING", 78).Fix, r.Fix} {
				wantHolds(t, "fix", fix, "ask the user to restore the store at scratch/config.cue with git in", s.layout.repoDir(st.repoKey))
				if strings.Contains(fix, "register") || strings.Contains(fix, "forget") {
					t.Errorf("fix = %q", fix)
				}
			}
		})
	}
}

// A store whose recorded directory has a config.cue with no name that can be read may
// still be there, and its reads give the config's own error.
func TestStoreWhoseNameCannotBeReadStays(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig})
	st := register(t, s, hostedAddress).Store
	for _, config := range []string{"junk {", "format: \"docstore\"\n", declared + "fields: {}\nname: \"No Good\"\n", declared + "fields: {}\nname: 3\n"} {
		commitTo(t, fake.Dir(), map[string]string{configPath: config, "new/config.cue": teamConfig})
		got := outcomes(t, s, hostedRepo)
		if o := got[testDir]; o.Err != nil || !o.Existing || o.Store != st {
			t.Errorf("%q: outcome = %+v, want the store as it was", config, o)
		}
		wantHolds(t, "fix", wantCode(t, got["new"].Err, "CONFLICT", 5).Fix, testDir, "new")
		details, err := s.Details(t.Context(), "team")
		if err != nil || !hasCode(details.ConfigErr, CodeStoreConfigInvalid) {
			t.Errorf("%q: Details = %+v, %v", config, details, err)
		}
	}
}

func TestStoresThatSwapDirectories(t *testing.T) {
	t.Parallel()
	_, kb, oi, docs, tools, _ := project(t)
	importTo(t, hostDir(t, kb, docs), "R docs swap", "R tools docs", "R swap tools")
	got := outcomes(t, kb, docs.Repo)
	if o := got["tools"]; o.Err != nil || o.Store.Key != docs.Key || o.FormerDirectory != "docs" {
		t.Errorf("tools = %+v, want docs there", o)
	}
	if o := got["docs"]; o.Err != nil || o.Store.Key != tools.Key || o.FormerDirectory != "tools" {
		t.Errorf("docs = %+v, want tools there", o)
	}
	if got := body(t, kb, idA); got != "# The plan\n" {
		t.Errorf("plan = %q", got)
	}
	if got := body(t, oi, idC); got != "# Sync everything\n" {
		t.Errorf("sync = %q", got)
	}
}

func TestSyncNamesTheStoresThatAreNotRegistered(t *testing.T) {
	t.Parallel()
	_, kb, _, docs, _, clock := project(t)
	ctx := t.Context()
	if out, err := kb.Sync(ctx); err != nil || len(out.Unregistered) != 0 || out.UnregisteredErr != nil {
		t.Errorf("Sync = %+v, %v; want no other store", out, err)
	}
	if _, err := kb.Forget(ctx, "tools"); err != nil {
		t.Fatal(err)
	}
	dir := hostDir(t, kb, docs)
	commitTo(t, dir, map[string]string{"crew/config.cue": storeConfig("crew"), "broken/config.cue": "format: \"docstore\"\n", "app/config.cue": "a: 1\n"})
	registry := registryOnDisk(t, kb)
	want := func(when string) {
		t.Helper()
		out, err := kb.Sync(ctx, "docs")
		if err != nil || len(out.Stores) != 1 || out.UnregisteredErr != nil || len(out.Unregistered) != 2 {
			t.Fatalf("%s: Sync = %+v, %v; want two stores that are not registered", when, out, err)
		}
		for i, w := range []UnregisteredStore{
			{Repo: docs.Repo, Name: "crew", Directory: "crew", Kind: testKind.StoreKind},
			{Repo: docs.Repo, Name: "tools", Directory: "tools", Kind: scriptKind.StoreKind},
		} {
			got := out.Unregistered[i]
			wantInOrder(t, got.Fix, "ask the user whether to add the store", "run kb store register "+docs.Repo.String())
			if got.Fix = ""; got != w {
				t.Errorf("%s: unregistered %+v, want %+v", when, got, w)
			}
		}
	}
	want("as it is")
	clock.add(DefaultSyncTTL)
	if got, err := get(t, kb, idA); err != nil || len(got.Notices) != 0 {
		t.Errorf("a read that syncs = %+v, %v; want nothing said of other stores", got.Notices, err)
	}
	if after := registryOnDisk(t, kb); after != registry {
		t.Error("a sync registered a store")
	}
	// One that was moved is registered, though not where it is.
	importTo(t, dir, "R docs papers")
	want("with docs moved")

	kb.hook(hooks{fetch: func([]string, func() error) error { return errors.New("cut off") }})
	commitTo(t, dir, map[string]string{"late/config.cue": storeConfig("late")})
	out, err := kb.Sync(ctx, "docs")
	if err != nil || out.UnregisteredErr == nil || !strings.Contains(out.UnregisteredErr.Error(), docs.Repo.String()) {
		t.Errorf("Sync whose search fails = %+v, %v", out, err)
	}
}

// A registration refuses a name that two directories have, so the fix of a sync
// must not be to register.
func TestSyncOfACopiedStoreGivesTheFixOfItsRefusal(t *testing.T) {
	t.Parallel()
	_, kb, _, docs, _, _ := project(t)
	dir := hostDir(t, kb, docs)
	want := func(when string, directories ...string) {
		t.Helper()
		out, err := kb.Sync(t.Context(), "docs")
		if err != nil || out.UnregisteredErr != nil {
			t.Fatalf("%s: Sync = %+v, %v", when, out, err)
		}
		got := outcomes(t, kb, docs.Repo)
		var listed []string
		for _, u := range out.Unregistered {
			listed = append(listed, u.Directory)
			refused := wantCode(t, got[u.Directory].Err, "CONFLICT", 5)
			if u.Fix != refused.Fix {
				t.Errorf("%s: fix of %s = %q, want that of its refusal %q", when, u.Directory, u.Fix, refused.Fix)
			}
		}
		if !slices.Equal(listed, directories) {
			t.Errorf("%s: unregistered %v, want %v", when, listed, directories)
		}
	}
	commitTo(t, dir, map[string]string{"docs-old/config.cue": storeConfig("docs")})
	want("with a copy", "docs-old")
	importTo(t, dir, "R docs papers")
	want("with the store moved from beside its copy", "docs-old", "papers")
}

func TestTwoProcessesWriteToTwoStoresAtOnce(t *testing.T) {
	t.Parallel()
	b, kb, _, docs, tools, clock := project(t)
	theirs := b.open(t, kb.layout, kb.settings, nil)
	theirs.kind, theirs.now = scriptKind, clock.now
	co := checkOut(t, kb, idA)
	writeFile(t, co.Path, "mine\n")
	// Each builds on the head that both read, and the host takes one at a time.
	var host sync.Mutex
	var meet, done sync.WaitGroup
	meet.Add(2)
	for _, s := range []*Stores{kb, theirs} {
		var once sync.Once
		s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			if movesBranch(tx) {
				once.Do(func() { meet.Done(); meet.Wait() })
				host.Lock()
				defer host.Unlock()
			}
			return call()
		}})
	}
	var in CheckedIn
	var set Written
	var inErr, setErr error
	done.Go(func() { in, inErr = kb.Checkin(t.Context(), co.Path) })
	done.Go(func() { set, setErr = theirs.MetaSet(t.Context(), Input{Text: idC}, "status", "accepted") })
	done.Wait()
	if inErr != nil || in.Commit == "" || in.Rebase != nil || setErr != nil || set.Outcome != WriteCommitted {
		t.Fatalf("checkin = %+v, %v; set = %+v, %v", in, inErr, set, setErr)
	}
	if in.Cost.BranchAttempts+set.Cost.BranchAttempts != 3 {
		t.Errorf("%d and %d attempts, want one write to lose the branch once", in.Cost.BranchAttempts, set.Cost.BranchAttempts)
	}
	if got := committed(t, kb, docs, planFile); got != "mine" {
		t.Errorf("plan = %q", got)
	}
	wantHolds(t, "row", committed(t, kb, tools, rowPath(t, idC)), "accepted")
}

func TestReplaceCloneServesEveryStoreOfIt(t *testing.T) {
	t.Parallel()
	b, kb, oi, docs, tools, _ := project(t)
	ctx := t.Context()
	if _, err := kb.SetAlias(ctx, "docs", "d"); err != nil {
		t.Fatal(err)
	}
	saveSettings(t, kb, "docs", func(set *StoreSettings) { set.SyncTTL = new(time.Hour) })
	co := checkOut(t, kb, idA)
	write(t, kb, docs, WriteStaged, kb.set(t, idA, "status", "accepted"))
	writeFile(t, co.Path, "mine\n")
	// The checkout is of the store before it moved, and a store was left out here.
	dir := hostDir(t, kb, docs)
	importTo(t, dir, "R docs papers")
	commitTo(t, dir, map[string]string{"crew/config.cue": storeConfig("crew")})
	reg, err := kb.updateRegistry(ctx, func(reg registry) (registry, error) {
		return reg.editing(docs.Key, func(e *storeEntry) { e.directory = "papers" }), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	registry := registryOnDisk(t, kb)
	loseObject(t, kb.layout.repoDir(docs.repoKey), "HEAD^{tree}")

	if out := replaceClone(t, oi, "tools"); out.Store != tools {
		t.Errorf("ReplaceClone = %+v", out)
	}
	if after := registryOnDisk(t, kb); after != registry {
		t.Errorf("registry = %s, want %s", after, registry)
	}
	b.down(true)
	if got := body(t, kb, "docs:notes/plan"); got != "# The plan\n" {
		t.Errorf("plan = %q", got)
	}
	if got := body(t, oi, idC); got != "# Sync everything\n" {
		t.Errorf("sync = %q", got)
	}
	if d, err := kb.Diff(ctx, co.Path); err != nil || !d.Staged || !strings.Contains(string(d.Text), "+mine") {
		t.Errorf("Diff = %+v, %v", d, err)
	}
	b.down(false)
	checkIn(t, kb, co.Path)
	if got := committed(t, kb, reg.byKey(docs.Key), planFile); got != "mine" {
		t.Errorf("plan = %q", got)
	}

	// One that is gone does not stop it.
	importTo(t, dir, "D papers")
	out, err := oi.ReplaceClone(ctx, "tools")
	if !notHeld(err) || out.Store.Key != tools.Key {
		t.Errorf("ReplaceClone = %+v, %v; want it done, with the error of docs", out, err)
	}
	if got := body(t, oi, "tools:bin/sync"); got != "# Sync everything\n" {
		t.Errorf("sync = %q", got)
	}
}

func TestInitHostedBesideOtherStores(t *testing.T) {
	t.Parallel()
	for _, registered := range []bool{false, true} {
		fake, s := hostedStores(t, map[string]string{"docs/config.cue": storeConfig("team"), "docs/" + idA + "-plan.md": "plan\n", "main.go": "x"})
		want, dirs := []string{"crew", "other"}, 2
		if registered {
			register(t, s, hostedAddress)
			want = append(want, "team")
		}
		before := gittest.Run(t, fake.Dir(), "ls-tree", "main")
		created, err := s.InitHosted(t.Context(), NewHostedStore{Repo: hostedAddress, Directory: ".crew [1]", Name: "crew", Alias: "c"})
		if err != nil {
			t.Fatal(err)
		}
		if st := created.Store; st.Directory != ".crew [1]" || st.Alias != "c" || created.Commit != gittest.Run(t, fake.Dir(), "rev-parse", "main") {
			t.Errorf("created = %+v", created)
		}
		after := gittest.Run(t, fake.Dir(), "ls-tree", "main")
		if rest := slices.DeleteFunc(strings.Split(after, "\n"), func(l string) bool { return strings.HasSuffix(l, "\t.crew [1]") }); strings.Join(rest, "\n") != before {
			t.Errorf("tree = %s, want one directory added to %s", after, before)
		}
		wantOnly(t, s, want...)
		if got := repoDirs(t, s); len(got) != dirs {
			t.Errorf("repositories = %v, want one clone", got)
		}
		if _, err := s.Create(t.Context(), "crew:first"); err != nil {
			t.Errorf("registered %v: Create: %v", registered, err)
		}
		if registered {
			if got := body(t, s, "team:plan"); got != "plan\n" {
				t.Errorf("plan = %q", got)
			}
		}
		if out, err := s.Sync(t.Context(), "crew"); err != nil || out.Stores[0].Err != nil || (len(out.Unregistered) == 0) != registered {
			t.Errorf("registered %v: Sync = %+v, %v", registered, out, err)
		}
	}
}

// A failure of an init in the clone of a registered store leaves that clone.
func TestFailedInitHostedKeepsTheCloneOfOthers(t *testing.T) {
	t.Parallel()
	lost := errors.New("connection lost")
	for name, h := range map[string]hooks{
		"before the push": {push: func(func() (githost.Usage, error)) (githost.Usage, error) {
			return githost.Usage{}, fault.CodeUpstreamRejected.New("a rule refuses the push", "")
		}},
		"unresolved": {push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
			usage, err := call()
			return usage, errors.Join(err, lost)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, s := hostedStores(t, map[string]string{"docs/config.cue": storeConfig("team"), "docs/" + idA + "-plan.md": "plan\n"})
			st := register(t, s, hostedAddress).Store
			listAll(t, s)
			registry := registryOnDisk(t, s)
			pushed := false
			unresolved := h
			if name == "unresolved" {
				push := h.push
				unresolved.push = func(call func() (githost.Usage, error)) (githost.Usage, error) { pushed = true; return push(call) }
				unresolved.readRefs = func() error {
					if pushed {
						return lost
					}
					return nil
				}
			}
			s.hook(unresolved)
			n := NewHostedStore{Repo: hostedAddress, Directory: "crew", Name: "crew"}
			_, err := s.InitHosted(t.Context(), n)
			if err == nil {
				t.Fatal("no error")
			}
			s.unhook()
			if after := registryOnDisk(t, s); after != registry || len(repoDirs(t, s)) != 2 {
				t.Errorf("registry = %s", after)
			}
			if entries, err := os.ReadDir(filepath.Dir(s.layout.recordsDir("any"))); err != nil || slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), "crew-") }) {
				t.Errorf("records = %v, %v; want none of crew", entries, err)
			}
			if got := body(t, s, "team:plan"); got != "plan\n" {
				t.Errorf("plan = %q", got)
			}
			if name != "unresolved" {
				return
			}
			wantInOrder(t, fault.Payload(err).Fix, "run kb store register "+hostedAddress, "run kb store init crew "+hostedAddress+" crew again")
			_, err = s.InitHosted(t.Context(), n)
			wantInOrder(t, wantCode(t, err, "CONFLICT", 5).Fix, "run kb store register "+hostedAddress, "otherwise choose another name")
			if o := outcomes(t, s, hostedRepo); o["crew"].Err != nil || o["crew"].Existing || o["docs"].Store != st {
				t.Errorf("the fix gives %+v", o)
			}
		})
	}
}

// The reply to the push is lost, and another writer moves the branch on before it is
// read back.
func TestInitHostedBesideOthersWhoseCommitIsBuiltOn(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"docs/config.cue": storeConfig("team")})
	register(t, s, hostedAddress)
	pushes := 0
	s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
		pushes++
		usage, err := call()
		commitTo(t, fake.Dir(), map[string]string{"late.go": "2", "crew/config.cue": storeConfig("crew") + "size_cap: \"1MiB\"\n"})
		return usage, errors.Join(err, errors.New("connection lost"))
	}})
	created, err := s.InitHosted(t.Context(), NewHostedStore{Repo: hostedAddress, Directory: "crew", Name: "crew"})
	if err != nil || pushes != 1 || created.Commit != gittest.Run(t, fake.Dir(), "rev-parse", "main^") {
		t.Fatalf("%d pushes, created = %+v, %v", pushes, created, err)
	}
	if clone, host := gittest.Run(t, created.Path, "rev-parse", "main"), gittest.Run(t, fake.Dir(), "rev-parse", "main"); clone != host {
		t.Errorf("the clone is at %s, want the host's head %s", clone, host)
	}
	fake.Close()
	for _, name := range []string{"crew", "team"} {
		if _, err := s.ReadConfig(t.Context(), name); err != nil {
			t.Errorf("config of %s: %v", name, err)
		}
	}
}

// A read of another process brings the clone past the new store's first commit before
// the store is registered, to a head whose config of it the clone lacks.
func TestInitHostedHoldsTheConfigOfALaterHead(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig})
	register(t, s, hostedAddress)
	theirs := storesOn(t, fake, s.layout, nil)
	theirs.now = func() time.Time { return s.now().Add(DefaultSyncTTL) }
	s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
		usage, err := call()
		commitTo(t, fake.Dir(), map[string]string{"crew/config.cue": storeConfig("crew") + "size_cap: \"1MiB\"\n"})
		listAll(t, theirs)
		return usage, err
	}})
	if _, err := s.InitHosted(t.Context(), NewHostedStore{Repo: hostedAddress, Directory: "crew", Name: "crew"}); err != nil {
		t.Fatal(err)
	}
	fake.Close()
	src, err := s.ReadConfig(t.Context(), "crew")
	if err != nil || !strings.Contains(string(src.Source), "1MiB") {
		t.Errorf("config of crew = %s, %v", src.Source, err)
	}
}

// Another process registers what the repository held before this init's push.
func TestInitHostedJoinsARepositoryRegisteredMeanwhile(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"docs/config.cue": storeConfig("team")})
	theirs := storesOn(t, fake, s.layout, nil)
	s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
		register(t, theirs, hostedAddress)
		return call()
	}})
	created, err := s.InitHosted(t.Context(), NewHostedStore{Repo: hostedAddress, Directory: "crew", Name: "crew"})
	if err != nil {
		t.Fatal(err)
	}
	wantOnly(t, s, "crew", "other", "team")
	if e := entryOf(t, s, created.Store.Key); len(repoDirs(t, s)) != 2 || created.Path != s.layout.repoDir(e.repoKey) {
		t.Errorf("created = %+v with repositories %v, want it in the one clone", created, repoDirs(t, s))
	}
	if _, err := s.ReadConfig(t.Context(), "crew"); err != nil {
		t.Error(err)
	}
}

// A store registered while a sync asks for the configs of the others is not left
// without its own.
func TestSyncHoldsTheConfigOfAStoreRegisteredMeanwhile(t *testing.T) {
	t.Parallel()
	b, kb, _, docs, _, _ := project(t)
	if _, err := kb.Forget(t.Context(), "tools"); err != nil {
		t.Fatal(err)
	}
	theirs := b.open(t, kb.layout, kb.settings, nil)
	theirs.now = kb.now
	dir := hostDir(t, kb, docs)
	var once sync.Once
	kb.hook(hooks{fetchCommits: func() error {
		once.Do(func() { outcomes(t, theirs, docs.Repo) })
		return nil
	}})
	commitTo(t, dir, map[string]string{"tools/config.cue": toolsConfig(scriptKind) + "size_cap: \"2MiB\"\n"})
	if out := syncAll(t, kb, "docs"); out[0].Err != nil {
		t.Fatal(out[0].Err)
	}
	b.down(true)
	src, err := kb.ReadConfig(t.Context(), "tools")
	if err != nil || !strings.Contains(string(src.Source), "2MiB") {
		t.Errorf("config of tools = %s, %v", src.Source, err)
	}
}

// A store can be registered after a write asked which configs its head needs, and the
// clone then lacks that of the new store.
func TestSettleWriteLeavesTheBranchWhereAConfigIsLacking(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig, "crew/config.cue": storeConfig("crew")})
	team := registerAll(t, s, hostedAddress)["team"]
	dir := s.layout.repoDir(team.repoKey)
	branch := func() string { return gittest.Run(t, dir, "rev-parse", "main") }
	from := branch()
	commitTo(t, fake.Dir(), map[string]string{"crew/config.cue": storeConfig("crew") + "size_cap: \"1MiB\"\n"})
	head := gittest.Run(t, fake.Dir(), "rev-parse", "main")
	host, err := s.hostedRepo(t.Context(), nil, team)
	if err == nil {
		err = host.FetchCommits(t.Context(), dir, []string{head})
	}
	if err == nil {
		err = s.settleWrite(t.Context(), team, hostedWrite{from: from, commit: head})
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := branch(); got != from {
		t.Errorf("the clone is at %s, want it left at %s", got, from)
	}

	// The next read syncs, as the branch lacks the write.
	listAll(t, s)
	if got := branch(); got != head {
		t.Errorf("the clone is at %s after a read, want the write %s", got, head)
	}
	fake.Close()
	src, err := s.ReadConfig(t.Context(), "crew")
	if err != nil || !strings.Contains(string(src.Source), "1MiB") {
		t.Errorf("config of crew = %s, %v", src.Source, err)
	}
}

// A link to a document of a store that is gone from its directory is never taken for
// one to a deleted document, whatever the directory holds now.
func TestLinksToAStoreGoneFromItsDirectory(t *testing.T) {
	t.Parallel()
	const linking, never, crews = "ddddddddd2", "eeeeeeeee2", "fffffffff2"
	for name, tc := range map[string]struct {
		change string
		files  map[string]string
	}{
		"deleted": {change: "D docs"},
		"moved":   {change: "R docs papers"},
		"replaced": {change: "D docs", files: map[string]string{
			"docs/config.cue": storeConfig("crew"), "docs/" + crews + "-crews.md": "crew's\n",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, kb, _, docs, _, clock := project(t)
			other := b.init(t, kb, "other", "")
			commitDocs(t, kb, other, map[string]string{
				"config.cue": configWith("other", docformat.PolicyExclusive, testFields), linking + "-road.md": "# Road\n",
				rowPath(t, linking): fmt.Sprintf("order: \"a0\"\nrelated: [%q, %q, %q]\n", idA, never, crews),
			})
			dir := hostDir(t, kb, docs)
			importTo(t, dir, tc.change)
			if tc.files != nil {
				commitTo(t, dir, tc.files)
			}
			clock.add(DefaultSyncTTL)
			links := metaField(metaGet(t, kb, linking), "related").Links
			if len(links) != 3 {
				t.Fatalf("links = %+v", links)
			}
			if l := links[0]; l.ID != idA || !notHeld(l.Err) {
				t.Errorf("link to a document of docs = %+v, want the reason that docs cannot be read", l)
			}
			for i, id := range []string{never, crews} {
				if l := links[i+1]; l != (Link{DocumentRef: DocumentRef{ID: id}}) {
					t.Errorf("link to a document that docs never held = %+v", l)
				}
			}
		})
	}
}

// Another process corrects the directory of a store between a read's look at the
// registry and its look at the store.
func TestReadWhileADirectoryIsCorrected(t *testing.T) {
	t.Parallel()
	b, kb, _, docs, _, clock := project(t)
	theirs := b.open(t, kb.layout, kb.settings, nil)
	theirs.now = kb.now
	importTo(t, hostDir(t, kb, docs), "R docs papers")
	clock.add(DefaultSyncTTL)
	var once sync.Once
	kb.hook(hooks{fetchCommits: func() error {
		once.Do(func() { outcomes(t, theirs, docs.Repo) })
		return nil
	}})
	_, err := get(t, kb, "docs:notes/plan")
	if p := wantCode(t, err, "CONFLICT", 5); p.Fix != "run the command again" {
		t.Errorf("fix = %q", p.Fix)
	}
	if got := body(t, kb, "docs:notes/plan"); got != "# The plan\n" {
		t.Errorf("plan = %q", got)
	}
}

// A registration judges the head that the clone is at, not one that another process
// has since synced past.
func TestRegisterOvertakenByASync(t *testing.T) {
	t.Parallel()
	b, kb, _, docs, _, _ := project(t)
	theirs := b.open(t, kb.layout, kb.settings, nil)
	theirs.now = kb.now
	dir := hostDir(t, kb, docs)
	commitTo(t, dir, map[string]string{"crew/config.cue": storeConfig("crew")})
	var once sync.Once
	kb.hook(hooks{fetch: func(_ []string, call func() error) error {
		err := call()
		once.Do(func() {
			importTo(t, dir, "R docs papers")
			if o := outcomes(t, theirs, docs.Repo)["papers"]; o.Err != nil {
				t.Error(o.Err)
			}
		})
		return err
	}})
	got := outcomes(t, kb, docs.Repo)
	if o := got["papers"]; o.Err != nil || o.Store.Directory != "papers" || entryOf(t, kb, docs.Key).Directory != "papers" {
		t.Errorf("outcomes = %+v, want docs left in papers", got)
	}
}

// No request to the host comes between a registration's last look at the clone and
// this, so only a direct call can be overtaken here.
func TestEnterOfAForgottenRepository(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{configPath: teamConfig})
	st := register(t, s, hostedAddress).Store
	if _, err := s.Forget(t.Context(), "team"); err != nil {
		t.Fatal(err)
	}
	before := registryOnDisk(t, s)
	_, err := s.enter(t.Context(), st, func(reg registry) (registry, error) { return reg.with(st), nil })
	if !errors.Is(err, errOvertaken) {
		t.Errorf("enter = %v, want errOvertaken", err)
	}
	if after := registryOnDisk(t, s); after != before {
		t.Errorf("registry = %s, want it unchanged: %s", after, before)
	}
}

// Another process forgot the repository on purpose, so whether to add it back is the
// user's decision.
func TestRegisterOfARepositoryForgottenMeanwhile(t *testing.T) {
	t.Parallel()
	for name, at := range map[string]func(forget func()) hooks{
		"as the branch is read": func(forget func()) hooks {
			return hooks{readRefs: func() error { forget(); return nil }}
		},
		"as the head is fetched": func(forget func()) hooks {
			return hooks{fetchCommits: func() error { forget(); return nil }}
		},
		"once a config is fetched": func(forget func()) hooks {
			return hooks{fetch: func(_ []string, call func() error) error {
				defer forget()
				return call()
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake, s := hostedStores(t, map[string]string{configPath: teamConfig})
			register(t, s, hostedAddress)
			commitTo(t, fake.Dir(), map[string]string{"crew/config.cue": storeConfig("crew")})
			theirs := storesOn(t, fake, s.layout, nil)
			s.hook(at(sync.OnceFunc(func() {
				if _, err := theirs.Forget(t.Context(), "team"); err != nil {
					t.Error(err)
				}
			})))
			_, err := s.Register(t.Context(), hostedAddress, nil)
			p := wantCode(t, err, "NOT_FOUND", 3)
			wantHolds(t, "message", p.Message, "was forgotten while the command ran")
			wantHolds(t, "fix", p.Fix, "ask the user", "register it again")
			wantOnly(t, s, "other")
			wantNoLeftovers(t, s, 1)

			registerAll(t, s, hostedAddress)
			wantOnly(t, s, "crew", "other", "team")
			wantNoLeftovers(t, s, 2)
		})
	}
}

func TestForgottenStoreIsAddedAgain(t *testing.T) {
	t.Parallel()
	_, kb, oi, docs, tools, _ := project(t)
	if _, err := kb.Forget(t.Context(), "tools"); err != nil {
		t.Fatal(err)
	}
	o := outcomes(t, kb, docs.Repo)["tools"]
	if o.Err != nil || o.Existing || o.Store.Name != "tools" || o.Store.Key == tools.Key || o.Store.repoKey != docs.repoKey {
		t.Errorf("outcome = %+v, want tools added under a new key", o)
	}
	if got := body(t, oi, idC); got != "# Sync everything\n" {
		t.Errorf("sync = %q", got)
	}
}

func TestNewDirectoryNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"docs", ".tickets", "My Docs", "Docs.v2", "a[b]", "-x", "ä", "console", "com10", ".github", strings.Repeat("a", 255)} {
		if err := checkNewDirectory(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{
		"", ".", "..", "a/b", "/", `a\b`, ".git", ".GIT", "git~1", "a:b", "a*", "a?", `a"b`, "a<b", "a>b", "a|b", "a.", "a ", "a\nb", "a\x00", "a\x7f",
		"con", "NUL", "nul.txt", "Com1", "lpt9.d", "COM¹", "aux .x", ".g\u200cit", "a\u202eb", "\xff", strings.Repeat("a", 256),
	} {
		if err := checkNewDirectory(name); !hasCode(err, fault.CodeInvalidArgument) {
			t.Errorf("%q: %v, want INVALID_ARGUMENT", name, err)
		}
	}
}

// Names that git, a pathspec, a shell, or a message could misread.
func TestStoresInDirectoriesWithOddNames(t *testing.T) {
	t.Parallel()
	names := []string{":(glob)docs", "*", "a[b]c", "it's $HOME", "-rf", "new\\nline", "ä b"}
	files := map[string]string{"docs/config.cue": storeConfig("plain"), "abc/config.cue": storeConfig("abc")}
	for i, dir := range names {
		quoted := `"` + strings.ReplaceAll(strings.ReplaceAll(dir, `\`, `\\`), `\\n`, `\n`) + `/`
		files[quoted+`config.cue"`] = storeConfig("s" + string(rune('a'+i)))
		files[quoted+planFile+`"`] = "plan " + dir
	}
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: map[string]string{"main.go": "x"}})
	commitTo(t, fake.Dir(), files)
	s := storesOn(t, fake, testLayout(t), nil)
	got := outcomes(t, s, hostedRepo)
	if len(got) != len(names)+2 {
		t.Fatalf("outcomes = %+v", got)
	}
	for dir, o := range got {
		if o.Err != nil {
			t.Errorf("%q: %v", dir, o.Err)
			continue
		}
		if dir == "docs" || dir == "abc" {
			continue
		}
		in := Input{Text: o.Store.Name + ":notes/plan"}
		if content, err := s.Get(t.Context(), in); err != nil || !strings.HasPrefix(string(content.Body), "plan ") {
			t.Errorf("%q: Get = %+v, %v", dir, content, err)
			continue
		}
		co := checkOut(t, s, in.Text)
		writeFile(t, co.Path, "mine\n")
		if d, err := s.Diff(t.Context(), co.Path); err != nil || !strings.Contains(string(d.Text), "+mine") {
			t.Errorf("%q: Diff = %s, %v", dir, d.Text, err)
		}
		checkIn(t, s, co.Path)
		if got := body(t, s, in.Text); got != "mine\n" {
			t.Errorf("%q: body = %q", dir, got)
		}
	}
}

func TestStoreInADirectoryThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig})
	commitTo(t, fake.Dir(), map[string]string{`"caf\351/config.cue"`: storeConfig("cafe")})
	got := outcomes(t, s, hostedRepo)
	if len(got) != 2 || got[testDir].Err != nil {
		t.Errorf("outcomes = %+v", got)
	}
	refused := wantCode(t, got["caf\xe9"].Err, "INVALID_FILENAME", 2)
	wantHolds(t, "message", refused.Message, `"caf\xe9"`)
	out, err := s.Sync(t.Context(), "team")
	if err != nil || len(out.Unregistered) != 1 || out.Unregistered[0].Fix != refused.Fix {
		t.Errorf("Sync = %+v, %v; want the fix of the refusal %q", out, err, refused.Fix)
	}
}

func TestMigrationGivesCheckoutsTheirDirectory(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, idA)
		write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
		writeFile(t, co.Path, "mine\n")
		fresh, err := s.Create(t.Context(), "scratch:notes/new")
		if err != nil {
			t.Fatal(err)
		}
		// As version 1 wrote them.
		names, err := filepath.Glob(filepath.Join(s.layout.checkoutsDir(st.Key), "*.json"))
		if err != nil || len(names) != 2 {
			t.Fatalf("records = %v, %v", names, err)
		}
		want := map[string]record{}
		for _, file := range names {
			src, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			name := strings.TrimSuffix(filepath.Base(file), ".json")
			if want[name], err = s.readRecord(st.Key, name); err != nil {
				t.Fatal(err)
			}
			var rec map[string]any
			if err := json.Unmarshal(src, &rec); err != nil {
				t.Fatal(err)
			}
			delete(rec, "base_dir")
			delete(rec, "row_base_dir")
			rec["later"] = 1
			if src, err = json.Marshal(rec); err != nil {
				t.Fatal(err)
			}
			writeFile(t, file, string(src))
		}
		writeFile(t, filepath.Join(s.layout.checkoutsDir(st.Key), "junk-x.json"), "{")
		writeFile(t, s.layout.versionFile(), "1\n")

		// Doctor reads them as they are, and migrates nothing.
		before := snapshot(t, s.layout)
		h := doctorOf(t, s)
		wantCodes(t, h, CheckIncomplete)
		if b.host == nil {
			wantUnchanged(t, s, before)
		}
		if err := os.Remove(filepath.Join(s.layout.checkoutsDir(st.Key), "junk-x.json")); err != nil {
			t.Fatal(err)
		}

		if _, err := s.ListStores(t.Context()); err != nil {
			t.Fatal(err)
		}
		for name, rec := range want {
			got, err := s.readRecord(st.Key, name)
			if err != nil || !reflect.DeepEqual(got, rec) || rec.BaseDir != st.Directory {
				t.Errorf("record %s = %+v, %v; want %+v", name, got, err, rec)
			}
			src, err := os.ReadFile(s.layout.recordFile(st.Key, name))
			if err != nil || !strings.Contains(string(src), `"later": 1`) {
				t.Errorf("the step dropped what it does not know: %s, %v", src, err)
			}
		}
		checkIn(t, s, co.Path)
		if _, err := s.Discard(t.Context(), fresh.Path); err != nil {
			t.Error(err)
		}
	})
}

func TestMigrationOfAPendingRebase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "a.json")
	const base = `"1111111111111111111111111111111111111111"`
	writeFile(t, file, `{"base":`+base+`,"base_dir":"kept","pending":{"head":`+base+`,"path":"a"}}`)
	for range 2 {
		if err := addDirectories(dir, "docs"); err != nil {
			t.Fatal(err)
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		wantHolds(t, "record", string(src), `"base_dir": "kept"`, `"head_dir": "docs"`)
	}
}

func TestDoctorOfAPartialStoreJudgesTheOther(t *testing.T) {
	t.Parallel()
	b, kb, _, docs, _, _ := project(t)
	// The clone is at a head whose rows of docs it lacks, and the host is down.
	commitDocs(t, kb, docs, map[string]string{rowPath(t, idA): planRow + "area: \"x\"\n"})
	loose := commitDocs(t, kb, docs, map[string]string{rowPath(t, idB): "order: \"a2\"\n"})
	if loose == "" {
		t.Fatal("no commit")
	}
	b.down(true)
	h := doctorOf(t, kb)
	r := resultOf(t, h, CheckIncomplete)
	wantHolds(t, "problem", r.Problem, "the documents of store docs were not judged")
	if strings.Contains(r.Problem, "tools") {
		t.Errorf("problem = %q", r.Problem)
	}
}
