package docstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
	"github.com/p3bot/x/internal/gittest"
)

func words(command string) gitlock.Template { return gitlock.Template{Words: strings.Fields(command)} }

var kbVocabulary = Vocabulary{
	Get: words("kb get"), Search: words("kb search"), List: words("kb list"), Checkouts: words("kb checkout"),
	Checkin: words("kb checkin"), Discard: words("kb discard"), ConfigCheckout: words("kb store config checkout"),
	StoreInit: gitlock.Template{Words: []string{"kb", "store", "init"}, Flags: []string{"--local"}}, StoreInitHosted: words("kb store init"), StoreRegister: words("kb store register"),
	StoreForget: words("kb store forget"), StoreAlias: words("kb store alias"), StoreList: words("kb store list"), ReplaceClone: words("kb store reclone"), ConfigSet: words("kb config set"),
	Diff: words("kb diff"), LockRelease: gitlock.Template{Words: []string{"kb", "lock", "release"}, Flags: []string{"--force"}},
	Checkout: words("kb checkout"), MetaGet: words("kb meta get"), MetaSet: words("kb meta set"), MetaUnset: words("kb meta unset"), MetaRemove: words("kb meta remove"), Reindex: words("kb reindex"), Order: gitlock.Template{Words: []string{"kb", "order"}, Flags: []string{"<position>"}},
	OrderLast: gitlock.Template{Words: []string{"kb", "order"}, Flags: []string{"--last"}}, OrderAfter: words("kb order --after"),
	Sync: words("kb sync"), Move: words("kb move"), Delete: gitlock.Template{Words: []string{"kb", "delete"}, Flags: []string{"--force"}},
	AliasFlag: "--alias", AttachNameFlag: "--name",
}

// registered is the registered stores, without the neighbours of a shared backend.
func registered(t *testing.T, s *Stores) []Store {
	t.Helper()
	all, err := s.ListStores(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var out []Store
	for _, st := range all {
		if st.Kind != neighbourKind {
			out = append(out, st.Store)
		}
	}
	return out
}

func repoDirs(t *testing.T, s *Stores) []string {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(s.layout.reposDir(), "*"))
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestInitLocalCommitsTheConfig(t *testing.T) {
	t.Parallel()
	gittest.Hermetic(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.FixedZone("", 10*3600))
	s, err := New(Options{
		Kind:     testKind,
		Layout:   testLayout(t),
		Settings: Settings{Identity: testIdentity, CommitPrefix: "kb: "},
		Git:      gitcli.ProcessEnv(),
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, schema := range map[string]docformat.Schema{
		"empty": {},
		"full": {
			{Name: "status", Type: docformat.FieldEnum, Values: []string{"draft", "accepted"}},
			{Name: "summary", Type: docformat.FieldText},
			{Name: "related", Type: docformat.FieldRelation},
		},
	} {
		created, err := s.InitLocal(t.Context(), NewLocalStore{Name: name, Schema: schema})
		if err != nil {
			t.Fatal(err)
		}
		src := gittest.Run(t, created.Path, "cat-file", "blob", "main:"+created.Store.Directory+"/config.cue")
		cfg, err := docformat.DecodeConfig([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		if want := (docformat.Config{Name: name, Kind: testKind.StoreKind, SizeCap: docformat.DefaultSizeCap, Schema: schema}); !reflect.DeepEqual(cfg, want) {
			t.Errorf("config = %+v, want %+v", cfg, want)
		}
		if got := gittest.Run(t, created.Path, "log", "-1", "--format=%H|%an|%ae|%cn|%cI|%s", "main"); got !=
			created.Commit+"|Ann Author|ann@example.com|Ann Author|2026-12-01T09:00:00+10:00|kb: store init "+name {
			t.Errorf("commit = %s", got)
		}
		if got := gittest.Run(t, created.Path, "ls-tree", "-r", "--name-only", "main"); got != created.Store.Directory+"/config.cue" {
			t.Errorf("tree = %s", got)
		}
		if created.Cost.HostWrites == 0 || created.Cost.BranchAttempts != 1 {
			t.Errorf("cost = %+v", created.Cost)
		}
		raw, err := s.ReadConfig(t.Context(), name)
		if err != nil || strings.TrimSpace(string(raw.Source)) != src {
			t.Errorf("ReadConfig = %q, %v; want %q", raw.Source, err, src)
		}
	}
}

func TestInitLocalRefusals(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.settings.Vocabulary = kbVocabulary
	initStore(t, s, "taken", "short")
	before := snapshot(t, s.layout)
	for name, tc := range map[string]struct {
		store NewLocalStore
		code  string
		exit  int
		fix   string
	}{
		"bad name":             {NewLocalStore{Name: "No Good"}, "INVALID_ARGUMENT", 2, "lowercase"},
		"bad alias":            {NewLocalStore{Name: "ok", Alias: "a:b"}, "INVALID_ARGUMENT", 2, "lowercase"},
		"bad schema":           {NewLocalStore{Name: "ok", Schema: docformat.Schema{{Name: "title", Type: "text"}}}, "INVALID_ARGUMENT", 2, "schema"},
		"name taken":           {NewLocalStore{Name: "taken"}, "CONFLICT", 5, "another name"},
		"name is an alias":     {NewLocalStore{Name: "short"}, "CONFLICT", 5, "kb store alias short <alias>"},
		"aliased, still taken": {NewLocalStore{Name: "short", Alias: "other"}, "CONFLICT", 5, "kb store alias short <alias>"},
		"alias is a name":      {NewLocalStore{Name: "ok", Alias: "taken"}, "CONFLICT", 5, "another alias"},
		"alias is an alias":    {NewLocalStore{Name: "ok", Alias: "short"}, "CONFLICT", 5, "another alias"},
		"alias is its name":    {NewLocalStore{Name: "ok", Alias: "ok"}, "CONFLICT", 5, "another alias"},
	} {
		_, err := s.InitLocal(t.Context(), tc.store)
		if p := wantCode(t, err, tc.code, tc.exit); !strings.Contains(p.Fix, tc.fix) {
			t.Errorf("%s: fix = %q, want %q in it", name, p.Fix, tc.fix)
		}
	}
	if after := snapshot(t, s.layout); !reflect.DeepEqual(before, after) {
		t.Error("a refused init changed the Layout")
	}
}

func TestInitLocalNameClashFix(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		vocabulary Vocabulary
		want       string
	}{
		"full vocabulary": {kbVocabulary, "if the registered store is the one wanted, use it (run kb store list for the name that addresses it); " +
			"otherwise choose another name and run kb store init <name> --local"},
		"zero vocabulary": {Vocabulary{}, "if the registered store is the one wanted, use it (list the registered stores for the name that addresses it); " +
			"otherwise choose another name and create the store"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStores(t)
			s.settings.Vocabulary = tc.vocabulary
			initStore(t, s, "taken", "short")
			_, err := s.InitLocal(t.Context(), NewLocalStore{Name: "taken"})
			if p := wantCode(t, err, "CONFLICT", 5); p.Fix != tc.want {
				t.Errorf("fix = %q, want %q", p.Fix, tc.want)
			}
		})
	}
}

// constantReader is a random source that repeats itself.
type constantReader struct{}

func (constantReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestInitWithARepeatingRandomSource(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.rand = constantReader{}
	st := initStore(t, s, "scratch", "")
	want := repoDirs(t, s)
	_, err := s.InitLocal(context.Background(), NewLocalStore{Name: "scratch", Alias: "other"})
	if err == nil || !strings.Contains(err.Error(), "random source") {
		t.Errorf("second init = %v, want the repeated key reported", err)
	}
	if got := repoDirs(t, s); !slices.Equal(got, want) {
		t.Errorf("repositories = %v, want %v", got, want)
	}

	// The registry holds the key even when its repository is gone.
	if err := os.RemoveAll(s.layout.repoDir(st.repoKey)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InitLocal(context.Background(), NewLocalStore{Name: "scratch", Alias: "other"}); err == nil {
		t.Error("an init took a registered key")
	}
	if got := repoDirs(t, s); len(got) != 0 {
		t.Errorf("repositories = %v, want none", got)
	}
}

func TestDiscardRepoKeepsARegisteredStore(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	orphan, err := s.makeRepoDir(registry{}, Store{Name: "orphan"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []repoKey{st.repoKey, orphan.repoKey} {
		if err := s.discardRepo(key); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(t, s.layout.repoDir(st.repoKey)) || exists(t, s.layout.repoDir(orphan.repoKey)) {
		t.Errorf("repositories = %v, want only the registered store's", repoDirs(t, s))
	}
}

func TestIdentity(t *testing.T) {
	gittest.Hermetic(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	set := func(content string) {
		writeFile(t, global, content)
		t.Setenv("GIT_CONFIG_GLOBAL", global)
	}
	author := func(set Settings, name string) (string, *Stores, error) {
		s := openStores(t, testLayout(t), set)
		created, err := s.InitLocal(t.Context(), NewLocalStore{Name: name})
		if err != nil {
			return "", s, err
		}
		return gittest.Run(t, created.Path, "log", "-1", "--format=%an <%ae>"), s, nil
	}

	set("[user]\n\tname = Global\n\temail = global@example.com\n")
	for _, tc := range []struct {
		set  Settings
		want string
	}{
		{Settings{}, "Global <global@example.com>"},
		{Settings{Identity: gitcli.Identity{Name: "Machine"}}, "Machine <global@example.com>"},
	} {
		if got, _, err := author(tc.set, "scratch"); err != nil || got != tc.want {
			t.Errorf("author = %q, %v; want %q", got, err, tc.want)
		}
	}

	set("[user]\n\tname = Global\n")
	for _, tc := range []struct {
		set      Settings
		fix, not string
	}{
		{Settings{Vocabulary: kbVocabulary}, "run kb config set author.email <email>", "stores."},
		{Settings{Vocabulary: kbVocabulary, Identity: gitcli.Identity{Name: "a <b>", Email: "x@example.com"}}, "author.name", "\x00"},
		{Settings{}, "user.email", "run "},
	} {
		_, s, err := author(tc.set, "scratch")
		if p := wantCode(t, err, "CONFIG_INVALID", 78); !strings.Contains(p.Fix, tc.fix) || strings.Contains(p.Fix, tc.not) {
			t.Errorf("fix = %q", p.Fix)
		}
		if dirs := repoDirs(t, s); len(dirs) != 0 || len(registered(t, s)) != 0 {
			t.Errorf("init without an identity left %v", dirs)
		}
	}
}

// openTraced is openStores with trace called after each git run.
func openTraced(t *testing.T, l Layout, set Settings, trace githost.Trace) *Stores {
	t.Helper()
	s, err := New(Options{Kind: testKind, Layout: l, Settings: set, Git: gitcli.ProcessEnv(), Trace: trace})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReadsNeedNoIdentity(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	commitDocs(t, s, st, map[string]string{"notes/" + idA + "-plan.md": "# Plan\n"})

	var mu sync.Mutex
	runs := map[string]int{}
	s = openTraced(t, s.layout, Settings{}, func(e githost.Event) {
		mu.Lock()
		defer mu.Unlock()
		runs[e.Name]++
	})
	identityReads := func() int {
		mu.Lock()
		defer mu.Unlock()
		return runs["git config"]
	}
	ctx := t.Context()
	for _, op := range []struct {
		name string
		run  func() error
	}{
		{"get", func() error { _, err := s.Get(ctx, Input{Text: "plan"}); return err }},
		{"list", func() error { _, err := s.List(ctx, ListRequest{Filter: "scratch:"}); return err }},
		{"search", func() error { _, err := s.Search(ctx, SearchRequest{Terms: "plan"}); return err }},
		{"resolve", func() error { _, err := s.Resolve(ctx, Input{Text: "plan"}, AcceptFind); return err }},
		{"reindex", func() error {
			out, err := s.Reindex(ctx)
			for _, o := range out {
				err = join(err, o.Err)
			}
			return err
		}},
		{"forget", func() error { _, err := s.Forget(ctx, "scratch"); return err }},
	} {
		if err := op.run(); err != nil {
			t.Errorf("%s: %v", op.name, err)
		}
		if n := identityReads(); n != 0 {
			t.Fatalf("%s ran git config %d times", op.name, n)
		}
	}

	// The control: an operation that reads identity is seen to.
	_, err := s.InitLocal(ctx, NewLocalStore{Name: "other"})
	wantCode(t, err, "CONFIG_INVALID", 78)
	if identityReads() == 0 {
		t.Errorf("init read no identity through git config: %v", runs)
	}
}

func TestInitThatLosesItsNameLeavesNoRepository(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.settings.Vocabulary = kbVocabulary
	winner := Store{Key: "scratch-" + idA, Name: "scratch", Directory: "scratch", Backend: BackendLocal, repoKey: "scratch-" + idB}
	var once sync.Once
	var hookErr error
	s = openTraced(t, s.layout, s.settings, func(e githost.Event) {
		if e.Name != "git update-ref" {
			return
		}
		once.Do(func() {
			_, hookErr = s.updateRegistry(t.Context(), func(reg registry) (registry, error) { return reg.with(winner), nil })
		})
	})
	_, err := s.InitLocal(t.Context(), NewLocalStore{Name: "scratch"})
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if p := wantCode(t, err, "CONFLICT", 5); p.Fix != kbVocabulary.localNameFix() {
		t.Errorf("fix = %q, want %q", p.Fix, kbVocabulary.localNameFix())
	}
	if dirs := repoDirs(t, s); len(dirs) != 0 {
		t.Errorf("repositories = %v, want none", dirs)
	}
	if got := registered(t, s); len(got) != 1 || got[0].Key != winner.Key {
		t.Errorf("registered = %+v, want only %s", got, winner.Key)
	}
}

func TestInitThatFailsInGitLeavesNoRepository(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	made := 0
	s = openTraced(t, s.layout, s.settings, func(e githost.Event) {
		if e.Name == "git mktree" {
			made = len(repoDirs(t, s))
			cancel()
		}
	})
	if _, err := s.InitLocal(ctx, NewLocalStore{Name: "scratch"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("InitLocal = %v, want the cancellation", err)
	}
	if made != 1 {
		t.Errorf("%d repositories existed at the failure, want 1", made)
	}
	if dirs := repoDirs(t, s); len(dirs) != 0 || len(registered(t, s)) != 0 {
		t.Errorf("a failed init left %v", dirs)
	}
}

func TestConcurrentInits(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	names := []string{"one", "two", "same", "same"}
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() { _, errs[i] = s.InitLocal(t.Context(), NewLocalStore{Name: name}) })
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Errorf("inits of different names: %v, %v", errs[0], errs[1])
	}
	if (errs[2] == nil) == (errs[3] == nil) {
		t.Fatalf("inits of one name: %v, %v; want one to succeed", errs[2], errs[3])
	}
	wantCode(t, fault.WithResult(join(errs[2], errs[3]), nil), "CONFLICT", 5)
	var got []string
	for _, st := range registered(t, s) {
		got = append(got, st.Name)
	}
	if want := []string{"one", "same", "two"}; !slices.Equal(got, want) {
		t.Errorf("registered %v, want %v", got, want)
	}
	if dirs := repoDirs(t, s); len(dirs) != 3 {
		t.Errorf("repositories = %v, want the loser's removed", dirs)
	}
}

func TestTwoStoresOfOneName(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	first := initStore(t, s, "notes", "")
	second := initStore(t, s, "notes", "work")
	if first.Key == second.Key {
		t.Fatalf("both stores have the key %s", first.Key)
	}
	if first.NonPortable() || !second.NonPortable() || second.AddressName != "work" {
		t.Errorf("stores = %+v, %+v", first, second)
	}
	for _, st := range []Store{first, second} {
		commitDocs(t, s, st, map[string]string{
			idA + "-plan.md":         "body of " + st.Key,
			idA + "-att-diagram.png": "image of " + st.Key,
		})
	}
	for input, st := range map[string]Store{"notes:plan": first, "work:plan": second} {
		got, err := s.Get(t.Context(), Input{Text: input})
		if err != nil {
			t.Fatal(err)
		}
		if string(got.Body) != "body of "+st.Key || got.Address.String() != input {
			t.Errorf("%s = %q at %s", input, got.Body, got.Address)
		}
		att, err := s.GetAttachment(t.Context(), Input{Text: input}, "diagram.png")
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(s.layout.AgentRoot, "reads", st.Key, idA, idA+"-att-diagram.png"); att.Path != want {
			t.Errorf("attachment path = %s, want %s", att.Path, want)
		}
		if b, err := os.ReadFile(att.Path); err != nil || string(b) != "image of "+st.Key {
			t.Errorf("attachment = %q, %v", b, err)
		}
	}

	if _, err := s.Forget(t.Context(), "work"); err != nil {
		t.Fatal(err)
	}
	ses, err := s.openSession(t.Context(), nil, s.pick())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ses.close() }()
	if built, err := ses.index.Built(t.Context(), first.Key); err != nil || built.Commit == "" {
		t.Errorf("forgetting one store dropped the other's index: %q, %v", built, err)
	}
	if built, err := ses.index.Built(t.Context(), second.Key); err != nil || built.Commit != "" {
		t.Errorf("the forgotten store is still indexed at %q, %v", built, err)
	}
	if got := body(t, s, "notes:plan"); got != "body of "+first.Key {
		t.Errorf("body = %q", got)
	}
}

// When both stores of a name have an alias, the name alone means neither.
func TestSharedNameWithTwoAliases(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	initStore(t, s, "notes", "home")
	initStore(t, s, "notes", "work")
	_, err := s.Details(t.Context(), "notes")
	if p := wantCode(t, err, "AMBIGUOUS", 2); !slices.Equal(slices.Sorted(slices.Values(p.ValidValues)), []string{"home", "work"}) {
		t.Errorf("valid values = %v", p.ValidValues)
	}
}

func TestAliases(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	ctx := t.Context()
	initStore(t, s, "alpha", "")
	initStore(t, s, "beta", "")
	st, err := s.SetAlias(ctx, "alpha", "a")
	if err != nil || st.Alias != "a" || st.AddressName != "alpha" {
		t.Fatalf("SetAlias = %+v, %v", st, err)
	}
	registry, err := os.ReadFile(s.layout.registryFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"beta", "alpha"} {
		_, err := s.SetAlias(ctx, "a", alias)
		wantCode(t, err, "CONFLICT", 5)
	}
	_, err = s.SetAlias(ctx, "beta", "a")
	wantCode(t, err, "CONFLICT", 5)
	_, err = s.SetAlias(ctx, "beta", "B")
	wantCode(t, err, "INVALID_ARGUMENT", 2)
	_, err = s.SetAlias(ctx, "gamma", "g")
	wantCode(t, err, "NOT_FOUND", 3)
	if _, err := s.SetAlias(ctx, "a", "a"); err != nil {
		t.Errorf("setting the current alias: %v", err)
	}
	if after, err := os.ReadFile(s.layout.registryFile()); err != nil || string(after) != string(registry) {
		t.Errorf("the registry changed to\n%s\n%v", after, err)
	}
	if st, err = s.SetAlias(ctx, "a", "aa"); err != nil || st.Alias != "aa" {
		t.Errorf("replacing the alias = %+v, %v", st, err)
	}
	if st, err = s.ClearAlias(ctx, "aa"); err != nil || st.Alias != "" {
		t.Errorf("ClearAlias = %+v, %v", st, err)
	}

	initStore(t, s, "beta", "b2")
	for _, store := range []string{"b2", "beta"} {
		_, err := s.ClearAlias(ctx, store)
		wantCode(t, err, "CONFLICT", 5)
	}
	if st, err := s.SetAlias(ctx, "b2", "b3"); err != nil || st.AddressName != "b3" {
		t.Errorf("SetAlias = %+v, %v; want it addressed as b3", st, err)
	}
}

func TestDetails(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "s")
	ttl, machine := time.Hour, time.Minute
	s.settings.SyncTTL = &machine
	s.settings.Vocabulary = kbVocabulary
	saveSettings(t, s, "s", func(set *StoreSettings) { set.SyncTTL, set.ReadOnly = &ttl, new(true) })

	got, err := s.Details(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}
	want := StoreDetails{
		StoreStatus: StoreStatus{Store: st, Kind: testKind.StoreKind, ReadOnly: true, SyncTTL: time.Hour},
		Config:      &StoreConfig{DefaultPolicy: docformat.PolicyExclusive},
		Commit:      headOf(t, s, st),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Details = %+v, want %+v", got, want)
	}

	head := commitDocs(t, s, st, map[string]string{"config.cue": declared + `name: "scratch"
driver: "github-api"
policy: {default: "readonly", paths: notes: "optimistic"}
fields: {}
`})
	if got, err = s.Details(t.Context(), "scratch"); err != nil {
		t.Fatal(err)
	}
	if want := (&StoreConfig{
		Driver:          docformat.DriverGitHubAPI,
		DefaultPolicy:   docformat.PolicyReadonly,
		PolicyOverrides: map[string]docformat.Policy{"notes": docformat.PolicyOptimistic},
	}); !reflect.DeepEqual(got.Config, want) || got.ConfigErr != nil {
		t.Errorf("Config = %+v, %v; want %+v", got.Config, got.ConfigErr, want)
	}

	for _, tc := range []struct{ content, code, fix string }{
		{declared + "name: \"scratch\"\nfuture: true\nfields: {}\n", "STORE_CONFIG_INVALID", "kb store config checkout scratch"},
		{gone, "STORE_CONFIG_MISSING", ""},
	} {
		at := commitDocs(t, s, st, map[string]string{"config.cue": tc.content, idA + "-plan.md": tc.code})
		got, err := s.Details(t.Context(), "scratch")
		if err != nil {
			t.Fatal(err)
		}
		if got.Config != nil || got.Store != st || got.SyncTTL != time.Hour || !got.ReadOnly || got.Commit != at {
			t.Errorf("Details = %+v", got)
		}
		fix := tc.fix
		if tc.content == gone {
			fix = head // the last commit that held it
		}
		if p := wantCode(t, got.ConfigErr, tc.code, 78); !strings.Contains(p.Fix, fix) {
			t.Errorf("fix = %q, want %q in it", p.Fix, fix)
		}
		// A read needs the kind alone.
		if doc, err := s.Get(t.Context(), Input{Text: "scratch:plan"}); tc.content == gone {
			wantCode(t, err, tc.code, 78)
			wantCode(t, got.KindErr, tc.code, 78)
		} else if err != nil || string(doc.Body) != tc.code || got.Kind != testKind.StoreKind || got.KindErr != nil {
			t.Errorf("Get = %q, %v, of kind %s, %v", doc.Body, err, got.Kind, got.KindErr)
		}
		src, err := s.ReadConfig(t.Context(), "scratch")
		if tc.content == gone {
			wantCode(t, err, "STORE_CONFIG_MISSING", 78)
		} else if err != nil || string(src.Source) != tc.content {
			t.Errorf("ReadConfig = %q, %v", src.Source, err)
		}
		head = at
	}
}

// A store is either read whole or reported as forgotten, never as damaged.
func TestConfigReadsExcludeForget(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	other := openStores(t, s.layout, s.settings)
	var once sync.Once
	s = openTraced(t, s.layout, s.settings, func(githost.Event) {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if _, err := other.Forget(ctx, "scratch"); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("forget during the read = %v, want it to wait", err)
			}
		})
	})
	if got, err := s.Details(t.Context(), "scratch"); err != nil || got.Config == nil {
		t.Errorf("Details = %+v, %v", got, err)
	}

	lock, err := other.lockStore(t.Context(), st)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.ReadConfig(t.Context(), "scratch")
		done <- err
	}()
	select {
	case err := <-done:
		t.Errorf("ReadConfig finished without the repository's lock: %v", err)
		done <- err
	case <-time.After(100 * time.Millisecond):
	}
	_, err = other.updateRegistry(t.Context(), func(reg registry) (registry, error) { return reg.without(st.Key), nil })
	if err = join(err, lock.Release()); err != nil {
		t.Fatal(err)
	}
	wantCode(t, <-done, "NOT_FOUND", 3)
}

func TestDetailsKeepsAFailedReleaseBesideTheConfigError(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	commitDocs(t, s, st, map[string]string{"config.cue": gone})
	failed := errors.New("release failed")
	s.release = func(l *filelock.Lock) error { return join(l.Release(), failed) }
	got, err := s.Details(t.Context(), "scratch")
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, got.ConfigErr, "STORE_CONFIG_MISSING", 78)
	if !errors.Is(got.ConfigErr, failed) {
		t.Errorf("ConfigErr = %v, want the failed release in it", got.ConfigErr)
	}
}

func TestDefaultSyncTTL(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	initStore(t, s, "scratch", "")
	zero := time.Duration(0)
	for _, tc := range []struct {
		ttl  *time.Duration
		want time.Duration
	}{{nil, 5 * time.Minute}, {&zero, 0}} {
		s.settings.SyncTTL = tc.ttl
		all, err := s.ListStores(t.Context())
		if err != nil || all[0].SyncTTL != tc.want {
			t.Errorf("SyncTTL = %v, %v; want %v", all, err, tc.want)
		}
	}
}

func TestForget(t *testing.T) {
	t.Parallel()
	for name, corrupt := range map[string]func(*testing.T, *Stores){
		"healthy index":          func(*testing.T, *Stores) {},
		"index cannot be opened": func(t *testing.T, s *Stores) { corruptIndex(t, s, 0) },
		"index damaged inside":   func(t *testing.T, s *Stores) { corruptIndex(t, s, 4096) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStores(t)
			st := initStore(t, s, "scratch", "")
			commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", idA + "-att-x.png": "x"})
			if _, err := s.GetAttachment(t.Context(), Input{Text: "plan"}, "x.png"); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(s.layout.recordsDir(st.Key), "synced"), "x")
			corrupt(t, s)

			got, err := s.Forget(t.Context(), "scratch")
			if err != nil {
				t.Fatal(err)
			}
			if want := (ForgottenStore{Store: st, Path: s.layout.repoDir(st.repoKey), OnlyCopy: true}); got != want {
				t.Errorf("Forget = %+v, want %+v", got, want)
			}
			for _, p := range []string{s.layout.repoDir(st.repoKey), s.layout.readsDir(st.Key), s.layout.recordsDir(st.Key)} {
				if exists(t, p) {
					t.Errorf("%s is still there", p)
				}
			}
			if left := registered(t, s); len(left) != 0 {
				t.Errorf("registered = %v", left)
			}
			if !exists(t, s.layout.repoLock(st.repoKey)) {
				t.Error("the lock file was deleted")
			}
			_, err = s.Forget(t.Context(), "scratch")
			wantCode(t, err, "NOT_FOUND", 3)
		})
	}
}

func TestForgetRefusesACheckout(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", idB + "-notes.md": "notes"})
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	oldest := checkOut(t, s, "plan")
	now = now.Add(time.Hour)
	checkOut(t, s, "notes")
	now = now.Add(30 * time.Minute)
	before := snapshot(t, s.layout)
	s.settings.Vocabulary = kbVocabulary
	_, err := s.Forget(t.Context(), "scratch")
	if p := wantCode(t, err, "CHECKED_OUT", 5); !strings.Contains(p.Fix, "kb checkin <path>") || !strings.Contains(p.Fix, "report the path and age to the user") || !strings.Contains(p.Fix, "(run kb checkout)") {
		t.Errorf("fix = %q", p.Fix)
	} else if detail(p, "checkout_path") != oldest.Path || detail(p, "age") != "1h30m" {
		t.Errorf("details = %v, want the oldest checkout", p.Details)
	}
	if after := snapshot(t, s.layout); !reflect.DeepEqual(before, after) {
		t.Error("a refused forget changed the Layout")
	}
}

// A newer binary can take over the Layout once forget gives up the repository's lock
// to replace a damaged index.
func TestForgetStopsAtANewerState(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
	if got := body(t, s, "plan"); got != "plan" {
		t.Fatalf("body = %q", got)
	}
	record := filepath.Join(s.layout.recordsDir(st.Key), "synced")
	writeFile(t, record, "x")
	corruptIndex(t, s, 4096)

	ses, err := s.openSession(t.Context(), nil, s.pick())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ses.close() }()
	lock, err := s.lockStore(t.Context(), st)
	if err != nil {
		t.Fatal(err)
	}
	writeNewerState(t, s)
	lock, err = s.removeStore(t.Context(), ses, st, true, lock)
	if p := wantCode(t, err, "UPGRADE_REQUIRED", 78); detail(p, "state_version") != "3" || detail(p, "supported_version") != "2" {
		t.Errorf("details = %v", p.Details)
	}
	if lock != nil {
		t.Error("removeStore returned a lock it gave up")
	}
	for _, p := range []string{s.layout.repoDir(st.repoKey), record, s.layout.indexFile()} {
		if !exists(t, p) {
			t.Errorf("%s was removed", p)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	again, err := filelock.Acquire(ctx, s.layout.repoLock(st.repoKey))
	if err != nil {
		t.Fatalf("the repository's lock is still held: %v", err)
	}
	if err := again.Release(); err != nil {
		t.Error(err)
	}
}

// What forget cannot remove is reported with what it did.
func TestForgetReportsAPartialRemoval(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	if err := os.Chmod(s.layout.reposDir(), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.layout.reposDir(), 0o700) })
	_, err := s.Forget(t.Context(), "scratch")
	if err == nil {
		t.Fatal("Forget reported no failure")
	}
	if v, _, ok := fault.Result(err); !ok || v.(ForgottenStore).Store != st {
		t.Errorf("result = %+v, %v", v, ok)
	}
	if left := registered(t, s); len(left) != 0 {
		t.Errorf("registered = %v", left)
	}
}

// unsyncedConfig makes every registry write replace the file and then fail, as
// the directory that holds it cannot be opened to sync it.
func unsyncedConfig(t *testing.T, s *Stores) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a directory mode that stops the sync")
	}
	if err := os.Chmod(s.layout.Config, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.layout.Config, 0o700) })
}

// wantResult asserts that err reports an unsynced registry, carries want, and
// never says to repeat the write.
func wantResult(t *testing.T, err error, want any) {
	t.Helper()
	if !errors.Is(err, atomicfile.ErrNotDurable) {
		t.Errorf("error = %v, want ErrNotDurable", err)
	}
	if p := fault.Payload(err); !strings.Contains(p.Fix, "do not run the command again") {
		t.Errorf("fix = %q", p.Fix)
	}
	if got, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("result = %+v, %v; want %+v", got, ok, want)
	}
}

func TestForgetFinishesAfterAnUnsyncedRegistry(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", idA + "-att-x.png": "x"})
	if _, err := s.GetAttachment(t.Context(), Input{Text: "plan"}, "x.png"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(s.layout.recordsDir(st.Key), "synced"), "x")
	unsyncedConfig(t, s)

	got, err := s.Forget(t.Context(), "scratch")
	want := ForgottenStore{Store: st, Path: s.layout.repoDir(st.repoKey), OnlyCopy: true}
	wantResult(t, err, want)
	if got != want {
		t.Errorf("Forget = %+v, want %+v", got, want)
	}
	for _, p := range []string{s.layout.repoDir(st.repoKey), s.layout.readsDir(st.Key), s.layout.recordsDir(st.Key)} {
		if exists(t, p) {
			t.Errorf("%s is still there", p)
		}
	}
	if left := registered(t, s); len(left) != 0 {
		t.Errorf("registered = %v", left)
	}
}

func TestForgetThatCannotWriteTheRegistryRemovesNothing(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a directory mode that stops the write")
	}
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	if err := os.Chmod(s.layout.Config, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.layout.Config, 0o700) })
	got, err := s.Forget(t.Context(), "scratch")
	if err == nil || got != (ForgottenStore{}) {
		t.Errorf("Forget = %+v, %v; want only an error", got, err)
	}
	if v, _, ok := fault.Result(err); ok {
		t.Errorf("the error carries %+v", v)
	}
	if len(registered(t, s)) != 1 || !exists(t, s.layout.repoDir(st.repoKey)) {
		t.Error("the store was not kept")
	}
}

// A lock is gone even when its release fails, so forget still removes the rest
// and reports it.
func TestForgetReportsAFailedRelease(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// The release numbered fails, from 1, is the one that fails.
		fails, releases int
		damaged         bool
	}{
		"Layout":                  {fails: 1, releases: 2},
		"store":                   {fails: 2, releases: 2},
		"store, to replace index": {fails: 2, releases: 3, damaged: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStores(t)
			st := initStore(t, s, "scratch", "")
			if tc.damaged {
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
				body(t, s, "plan")
				corruptIndex(t, s, 4096)
			}
			failed := errors.New("release failed")
			releases := 0
			s.release = func(l *filelock.Lock) error {
				releases++
				err := l.Release()
				if releases == tc.fails {
					err = join(err, failed)
				}
				return err
			}
			got, err := s.Forget(t.Context(), "scratch")
			if !errors.Is(err, failed) {
				t.Fatalf("error = %v, want the failed release", err)
			}
			if v, _, ok := fault.Result(err); !ok || v != any(got) || got.Store != st {
				t.Errorf("result = %+v, %v; returned %+v", v, ok, got)
			}
			if exists(t, s.layout.repoDir(st.repoKey)) || len(registered(t, s)) != 0 {
				t.Error("the store was not removed")
			}
			if releases != tc.releases {
				t.Errorf("%d releases, want %d", releases, tc.releases)
			}
		})
	}
}

func TestInitAndAliasReportAnUnsyncedRegistry(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	initStore(t, s, "first", "f")
	unsyncedConfig(t, s)

	created, err := s.InitLocal(t.Context(), NewLocalStore{Name: "second"})
	wantResult(t, err, created)
	if created.Store.Name != "second" || created.Commit == "" || !exists(t, created.Path) {
		t.Errorf("InitLocal = %+v, want the registered store", created)
	}
	for _, change := range []struct {
		alias string
		run   func() (Store, error)
	}{
		{"g", func() (Store, error) { return s.SetAlias(t.Context(), "f", "g") }},
		{"", func() (Store, error) { return s.ClearAlias(t.Context(), "g") }},
	} {
		st, err := change.run()
		wantResult(t, err, st)
		if st.Name != "first" || st.Alias != change.alias {
			t.Errorf("store = %+v, want the alias %q", st, change.alias)
		}
	}
	if got := registered(t, s); len(got) != 2 || got[0].Alias != "" {
		t.Errorf("registered = %+v", got)
	}
}

func TestRegistryFile(t *testing.T) {
	t.Parallel()
	gittest.Hermetic(t)
	s := openStores(t, testLayout(t), Settings{})
	key := "kb-" + idA
	valid := `// A user's comment.
repositories: {
	"kb-` + idB + `": {
		backend: "github"
		repo: {host: "github.com", owner: "p3bot", name: "kb"}
		stores: "` + key + `": {
			name: "kb", alias: "k", directory: ".docstore"
			settings: {readonly: false, sync_ttl: "1h30m", author: email: "ann@example.com"}
		}
	}
}
`
	writeFile(t, s.layout.registryFile(), valid)
	want := Store{
		Key: key, Name: "kb", Alias: "k", Directory: ".docstore", Backend: BackendGitHub, AddressName: "kb",
		Repo: Repo{Host: "github.com", Owner: "p3bot", Name: "kb"}, repoKey: "kb-" + idB,
	}
	if got := registered(t, s); !slices.Equal(got, []Store{want}) {
		t.Fatalf("registered = %+v, want %+v", got, want)
	}
	if _, err := s.SetAlias(t.Context(), "kb", "kk"); err != nil {
		t.Fatal(err)
	}
	want.Alias = "kk"
	if got := registered(t, s); !slices.Equal(got, []Store{want}) {
		t.Errorf("after a rewrite, registered = %+v, want %+v", got, want)
	}

	set, err := s.ReadSettings(t.Context(), "kk")
	if err != nil || set.ReadOnly == nil || *set.ReadOnly || set.SyncTTL == nil || *set.SyncTTL != 90*time.Minute ||
		set.Identity != (gitcli.Identity{Email: "ann@example.com"}) {
		t.Errorf("after a rewrite, settings = %+v, %v", set, err)
	}

	// store is a store in its own repository, and repo one that holds stores.
	store := func(id, name, extra string) string {
		return `"` + name + "-" + id + `": {name: "` + name + `", directory: ".docstore"` + extra + "}\n"
	}
	repo := func(id, fields string, stores ...string) string {
		return `"r-` + id + `": {` + fields + ", stores: {" + strings.Join(stores, "") + "}}\n"
	}
	const isLocal = `backend: "local"`
	file := func(repos ...string) string { return "repositories: {" + strings.Join(repos, "") + "}" }
	local := func(id, name, extra string) string { return repo(id, isLocal, store(id, name, extra)) }
	isHosted := `backend: "github", repo: {host: "h", owner: "o", name: "n"}`
	for name, src := range map[string]string{
		"one local store":             file(local(idA, "a", "")),
		"a hosted repository of two":  file(repo(idA, isHosted, store(idA, "a", ""), store(idB, "b", ""))),
		"a local and a hosted one":    file(local(idA, "a", ""), repo(idB, isHosted, store(idB, "b", ""))),
		"another directory":           file(repo(idA, isLocal, `"a-`+idA+`": {name: "a", directory: "My Docs"}`)),
		"two in one directory":        file(repo(idA, isHosted, store(idA, "a", ""), store(idB, "b", ""))),
		"settings with nothing in it": file(local(idA, "a", ", settings: {author: {}}")),
	} {
		writeFile(t, s.layout.registryFile(), src)
		if _, err := s.loadRegistry(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, src := range map[string]string{
		"syntax":                     `repositories: {`,
		"no repositories":            ``,
		"the former registry":        `stores: {}`,
		"unknown top field":          "repositories: {}\nversion: 1",
		"expression":                 `repositories: {} & {}`,
		"unknown field":              file(local(idA, "a", `, mode: "x"`)),
		"unknown repository field":   file(repo(idA, isLocal+`, mode: "x"`, store(idA, "a", ""))),
		"bad backend":                strings.Replace(valid, `"github"`, `"svn"`, 1),
		"hosted, no repo":            file(repo(idA, `backend: "github"`, store(idA, "a", ""))),
		"local with a repo":          file(repo(idA, isLocal+`, repo: {host: "h", owner: "o", name: "n"}`, store(idA, "a", ""))),
		"local with two stores":      file(repo(idA, isLocal, store(idA, "a", ""), store(idB, "b", ""))),
		"no stores":                  file(repo(idA, isHosted)),
		"one repository twice":       file(repo(idA, isHosted, store(idA, "a", "")), repo(idB, isHosted, store(idB, "b", ""))),
		"a store in two":             file(local(idA, "a", ""), repo(idB, isLocal, store(idA, "a", ""))),
		"bad name":                   file(local(idA, "A", "")),
		"key escapes":                file(repo(idA, isLocal, `"../../x": {name: "a", directory: ".docstore"}`)),
		"key without id":             file(repo(idA, isLocal, `"a-b": {name: "a", directory: ".docstore"}`)),
		"repository key escapes":     `repositories: {"../../x": {` + isLocal + ", stores: {" + store(idA, "a", "") + "}}}",
		"repository key without id":  `repositories: {"a-b": {` + isLocal + ", stores: {" + store(idA, "a", "") + "}}}",
		"repository key of an id":    `repositories: {"` + idA + `": {` + isLocal + ", stores: {" + store(idA, "a", "") + "}}}",
		"no directory":               file(repo(idA, isLocal, `"a-`+idA+`": {name: "a"}`)),
		"directory below another":    file(repo(idA, isLocal, `"a-`+idA+`": {name: "a", directory: "docs/a"}`)),
		"directory escapes":          file(repo(idA, isLocal, `"a-`+idA+`": {name: "a", directory: ".."}`)),
		"directory is the root":      file(repo(idA, isLocal, `"a-`+idA+`": {name: "a", directory: "."}`)),
		"name twice in a repository": file(repo(idA, isHosted, store(idA, "a", ""), store(idB, "a", `, alias: "x"`))),
		"name twice":                 file(local(idA, "a", ""), local(idB, "a", "")),
		"alias twice":                file(local(idA, "a", `, alias: "x"`), local(idB, "b", `, alias: "x"`)),
		"alias is a name":            file(local(idA, "a", `, alias: "b"`), local(idB, "b", "")),
		"not a string":               file(local(idA, "a", `, alias: 3`)),
		"read-only is text":          file(local(idA, "a", `, settings: {readonly: "true"}`)),
		"unknown setting":            file(local(idA, "a", `, settings: {mode: "x"}`)),
		"unknown author field":       file(local(idA, "a", `, settings: {author: {id: "x"}}`)),
		"sync age is no duration":    file(local(idA, "a", `, settings: {sync_ttl: "soon"}`)),
		"author that git would drop": file(local(idA, "a", `, settings: {author: {name: "a <b>"}}`)),
	} {
		writeFile(t, s.layout.registryFile(), src)
		_, err := s.ListStores(t.Context())
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if p := wantCode(t, err, "CONFIG_INVALID", 78); strings.Contains(p.Message, "\n") {
			t.Errorf("%s: message holds a line feed: %q", name, p.Message)
		}
	}
}
