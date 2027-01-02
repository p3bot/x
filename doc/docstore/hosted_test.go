package docstore

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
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

const (
	hostedAddress = "github.com/owner/repo"
	teamConfig    = declared + "name: \"team\"\nfields: {}\n"
)

// hostedStores returns a fake GitHub repository of files, or an empty one for
// nil, and the Stores of a new Layout that reach it. The Layout holds one local
// store, named other.
func hostedStores(t *testing.T, files map[string]string) (*gittest.FakeGitHub, *Stores) {
	t.Helper()
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: files})
	s := storesOn(t, fake, testLayout(t), nil)
	initStore(t, s, "other", "")
	return fake, s
}

// storesOn opens a Layout with the fake as github.com.
func storesOn(t *testing.T, fake *gittest.FakeGitHub, l Layout, trace githost.Trace) *Stores {
	t.Helper()
	s, err := New(Options{
		Kind:   testKind,
		Layout: l, Settings: Settings{Identity: testIdentity, CommitPrefix: "kb: ", Vocabulary: kbVocabulary},
		Git: gitcli.ProcessEnv(), GitHost: fake.Env(), Trace: trace, Host: "laptop", PID: 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.gitHub.APIURL, s.gitHub.GitURL = fake.APIURL(), fake.GitURL()
	s.sleep = func(context.Context, time.Duration) error { return nil }
	hostDirs.Store(fake.GitURL(), func(string) string { return fake.Dir() })
	t.Cleanup(func() { hostDirs.Delete(fake.GitURL()) })
	return s
}

// aliased reads aliases written as <store>=<alias>.
func aliased(aliases ...string) map[string]string {
	out := map[string]string{}
	for _, a := range aliases {
		name, alias, _ := strings.Cut(a, "=")
		out[name] = alias
	}
	return out
}

// register registers a repository, and returns what became of the first store that
// was not registered before, or else of the first. An alias is <store>=<alias>.
func register(t *testing.T, s *Stores, address string, aliases ...string) registeredStore {
	t.Helper()
	got, err := s.Register(t.Context(), address, aliased(aliases...))
	if err != nil {
		t.Fatalf("Register(%s, %v): %v", address, aliases, err)
	}
	out := firstNew(got)
	if out.Err != nil {
		t.Fatalf("Register(%s, %v): %v", address, aliases, out.Err)
	}
	return registeredStore{out, got.Path, got.MovedFrom}
}

// registerAll registers a repository whose every store can be added, and returns each
// by its name.
func registerAll(t *testing.T, s *Stores, address string, aliases ...string) map[string]Store {
	t.Helper()
	got, err := s.Register(t.Context(), address, aliased(aliases...))
	if err != nil {
		t.Fatalf("Register(%s, %v): %v", address, aliases, err)
	}
	stores := map[string]Store{}
	for _, out := range got.Stores {
		if out.Err != nil {
			t.Fatalf("Register(%s, %v): store %s: %v", address, aliases, out.Name, out.Err)
		}
		stores[out.Name] = out.Store
	}
	return stores
}

// registerErr is the error of a registration, or that of its first store with one.
func registerErr(t *testing.T, s *Stores, address string, aliases ...string) error {
	t.Helper()
	got, err := s.Register(t.Context(), address, aliased(aliases...))
	for _, out := range got.Stores {
		if err == nil {
			err = out.Err
		}
	}
	return err
}

type registeredStore struct {
	RegisterOutcome
	Path      string
	MovedFrom Repo
}

func firstNew(got Registration) RegisterOutcome {
	for _, out := range got.Stores {
		if !out.Existing {
			return out
		}
	}
	return got.Stores[0]
}

func hostHead(t *testing.T, fake *gittest.FakeGitHub) string {
	t.Helper()
	return gittest.Run(t, fake.Dir(), "for-each-ref", "--format=%(refname) %(objectname)")
}

// takeName registers another local store with the name or alias, as another
// process would.
func takeName(t *testing.T, s *Stores, name, alias string) {
	t.Helper()
	other := Store{Key: name + "-" + idA, Name: name, Alias: alias, Directory: name, Backend: BackendLocal, repoKey: repoKey(name + "-" + idA)}
	if _, err := s.updateRegistry(t.Context(), func(reg registry) (registry, error) { return reg.with(other), nil }); err != nil {
		t.Error(err)
	}
}

// afterPush runs f once a first push has landed.
func afterPush(s *Stores, f func()) {
	s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
		usage, err := call()
		if err == nil {
			f()
		}
		return usage, err
	}})
}

// hostedSnapshot is snapshot without the directories that hold the records of
// every store and every repository, which an init makes and leaves.
func hostedSnapshot(t *testing.T, l Layout) map[string]string {
	t.Helper()
	files := snapshot(t, l)
	delete(files, filepath.Dir(l.recordsDir("any")))
	delete(files, filepath.Dir(l.repoStateDir("any")))
	return files
}

// wantOnly asserts the names of the registered stores, in order.
func wantOnly(t *testing.T, s *Stores, names ...string) {
	t.Helper()
	var got []string
	for _, st := range registered(t, s) {
		got = append(got, st.Name)
	}
	if !slices.Equal(got, names) {
		t.Errorf("registered %v, want %v", got, names)
	}
}

func TestParseRepo(t *testing.T) {
	t.Parallel()
	for address, want := range map[string]Repo{
		"github.com/Owner/repo.js":            {Host: gitHubHost, Owner: "Owner", Name: "repo.js"},
		"GitHub.com/o/r":                      {Host: gitHubHost, Owner: "o", Name: "r"},
		"https://github.com/owner/repo":       {Host: gitHubHost, Owner: "owner", Name: "repo"},
		"https://github.com/owner/repo.git":   {Host: gitHubHost, Owner: "owner", Name: "repo"},
		"HTTPS://GITHUB.COM/owner/repo.git/":  {Host: gitHubHost, Owner: "owner", Name: "repo"},
		"https://github.com:443/owner/repo":   {Host: gitHubHost, Owner: "owner", Name: "repo"},
		"https://github.com/a-b/.github":      {Host: gitHubHost, Owner: "a-b", Name: ".github"},
		"https://github.com/a_b/under_score/": {Host: gitHubHost, Owner: "a_b", Name: "under_score"},
	} {
		if got, err := parseRepo(address); err != nil || got != want {
			t.Errorf("parseRepo(%s) = %+v, %v; want %+v", address, got, err, want)
		}
	}
	for address, message := range map[string]string{
		"gitlab.com/o/r":                       "not supported yet",
		"https://gitlab.com/group/sub/r.git":   "not supported yet",
		"https://www.github.com/o/r":           "not supported yet",
		"http://gitlab.com/o/r":                "not supported yet",
		"https://gitlab.com:8443/o/r":          "not supported yet",
		"/o/r":                                 "not host/owner/repo",
		"file:///o/r":                          "not host/owner/repo",
		"https://github.com:8443/o/r":          "not host/owner/repo",
		"https://github.com/o%2Fr":             "not host/owner/repo",
		"localhost/o/r":                        "not supported yet",
		"":                                     "not host/owner/repo",
		"owner/repo":                           "not host/owner/repo",
		"github.com":                           "not host/owner/repo",
		"github.com/owner":                     "not host/owner/repo",
		"github.com/o/..":                      "not host/owner/repo",
		"github.com/o/.git":                    "not host/owner/repo",
		"github.com/o/r/issues":                "not host/owner/repo",
		"github.com/o/r s":                     "not host/owner/repo",
		"http://github.com/o/r":                "not host/owner/repo",
		"ssh://git@github.com/o/r":             "not host/owner/repo",
		"git@github.com:o/r.git":               "not host/owner/repo",
		"https://ghp_secret@github.com/o/r":    "not host/owner/repo",
		"https://u:ghp_secret@gitlab.com/o/r":  "not host/owner/repo",
		"https://github.com/o/r?t=ghp_secret":  "not host/owner/repo",
		"https://github.com/o/r/tree/main#top": "not host/owner/repo",
	} {
		_, err := parseRepo(address)
		p := wantCode(t, err, "INVALID_ARGUMENT", 2)
		if !strings.Contains(p.Message, message) || strings.Contains(p.Message+p.Fix, "secret") {
			t.Errorf("parseRepo(%q) = %+v", address, p)
		}
	}
}

func TestRegister(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig, "main.go": "package main\n"})
	got := register(t, s, hostedAddress, "team=t")
	want := Store{
		Key: got.Store.Key, Name: "team", Alias: "t", Directory: testDir, Backend: BackendGitHub, AddressName: "team",
		Repo: Repo{Host: gitHubHost, Owner: "owner", Name: "repo", ID: fake.ID()}, repoKey: got.Store.repoKey,
	}
	if got.Existing || got.Store != want || got.Path != s.layout.repoDir(want.repoKey) {
		t.Errorf("registered %+v, want %+v", got, want)
	}
	wantOnly(t, s, "other", "team")
	if dirs := repoDirs(t, s); len(dirs) != 2 {
		t.Errorf("repositories = %v, want two", dirs)
	}
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"true", []string{"config", "core.bare"}},
		{"blob:none", []string{"config", "remote.origin.partialclonefilter"}},
		{"refs/heads/main", []string{"symbolic-ref", "HEAD"}},
		{hostHead(t, fake), []string{"for-each-ref", "--format=%(refname) %(objectname)"}},
	} {
		if out := gittest.Run(t, got.Path, tc.args...); out != tc.want {
			t.Errorf("git %v = %q, want %q", tc.args, out, tc.want)
		}
	}
	kinds := gittest.Run(t, got.Path, "cat-file", "--batch-all-objects", "--batch-check=%(objecttype)")
	if n := strings.Count(kinds, "blob"); n != 1 {
		t.Errorf("the clone holds %d blobs, want config.cue alone", n)
	}
}

func TestHostedStoreConfigNeedsNoHost(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig})
	st := register(t, s, hostedAddress).Store
	fake.Close()
	src, err := s.ReadConfig(t.Context(), "team")
	if err != nil || string(src.Source) != teamConfig {
		t.Errorf("ReadConfig = %q, %v", src.Source, err)
	}
	details, err := s.Details(t.Context(), "team")
	if err != nil || details.ConfigErr != nil || details.Config == nil || details.Config.DefaultPolicy != docformat.PolicyExclusive || details.Store != st {
		t.Errorf("Details = %+v, %v", details, err)
	}
	if got, err := s.SetAlias(t.Context(), "team", "t"); err != nil || got.Alias != "t" {
		t.Errorf("SetAlias = %+v, %v", got, err)
	}
	if got, err := s.ClearAlias(t.Context(), "t"); err != nil || got != st {
		t.Errorf("ClearAlias = %+v, %v", got, err)
	}
}

func TestForgetHosted(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{configPath: teamConfig})
	st := register(t, s, hostedAddress).Store
	head := hostHead(t, fake)
	fake.Close()
	got, err := s.Forget(t.Context(), "team")
	if want := (ForgottenStore{Store: st, Path: s.layout.repoDir(st.repoKey)}); err != nil || got != want {
		t.Errorf("Forget = %+v, %v; want %+v", got, err, want)
	}
	wantOnly(t, s, "other")
	if exists(t, s.layout.repoDir(st.repoKey)) || hostHead(t, fake) != head {
		t.Error("the clone is still there, or the host's repository changed")
	}
}

func TestHostedStoreWithABrokenClone(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{configPath: teamConfig})
	st := register(t, s, hostedAddress, "team=t").Store
	if err := os.RemoveAll(s.layout.repoDir(st.repoKey)); err != nil {
		t.Fatal(err)
	}
	fix := func() string {
		t.Helper()
		_, err := s.ReadConfig(t.Context(), "team")
		return wantCode(t, err, "STORE_UNREADABLE", 78).Fix
	}
	if got := fix(); !strings.HasSuffix(got, "replace the clone: run kb store reclone team, which keeps the settings, aliases, and checkouts of its stores on this machine") {
		t.Errorf("fix = %q", got)
	}
	s.settings.Vocabulary = Vocabulary{}
	if got := fix(); !strings.HasSuffix(got, "replace the clone: clone "+hostedAddress+" again in its place, which keeps the settings, aliases, and checkouts of its stores on this machine") {
		t.Errorf("neutral fix = %q", got)
	}

	// The fix works.
	if got, err := s.ReplaceClone(t.Context(), "t"); err != nil || got.Store != st {
		t.Errorf("ReplaceClone = %+v, %v; want %+v", got, err, st)
	}
	if _, err := s.ReadConfig(t.Context(), "team"); err != nil {
		t.Error(err)
	}
}

// A machine set read-only refuses every write with no checkout to a hosted
// store, before it asks the host anything.
func TestHostedWritesOnAReadOnlyMachine(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{
		configPath:                      declared + "name: \"team\"\nfields: {status: {type: \"text\"}}\n",
		".docstore/" + idA + "-plan.md": "plan\n", ".docstore/" + rowPath(t, idA): "order: \"a0\"\naliases: [\"old-1\"]\nstatus: \"draft\"\n",
		".docstore/loose.md": "loose\n",
	})
	st := register(t, s, hostedAddress).Store
	setReadOnly(t, s, "team", true)
	head := headOf(t, s, st)
	asked := 0
	s.hook(hooks{repoInfo: func() error { asked++; return nil }})
	ctx, doc := t.Context(), Input{Text: "team:plan"}
	for name, op := range map[string]func() error{
		"set":              func() error { _, err := s.MetaSet(ctx, doc, "status", "done"); return err },
		"set unchanged":    func() error { _, err := s.MetaSet(ctx, doc, "status", "draft"); return err },
		"set no field":     func() error { _, err := s.MetaSet(ctx, doc, "none", "x"); return err },
		"set unregistered": func() error { _, err := s.MetaSet(ctx, Input{Text: "team:loose"}, "status", "x"); return err },
		"order":            func() error { _, err := s.Order(ctx, doc, Place{Rank: RankFirst}); return err },
		"alias":            func() error { _, err := s.AddAliases(ctx, doc, "old-2"); return err },
		"move":             func() error { _, err := s.Move(ctx, doc, "team:notes/plan", nil); return err },
		"delete":           func() error { _, err := s.Delete(ctx, doc); return err },
	} {
		if p := wantCode(t, op(), "READONLY", 4); !strings.Contains(p.Message, "read-only on this machine") {
			t.Errorf("%s: payload = %+v", name, p)
		}
	}
	if asked != 0 {
		t.Errorf("the host was asked for its head %d times", asked)
	}
	wantNothingLeft(t, s, st)
	if headOf(t, s, st) != head {
		t.Error("the clone's head moved")
	}
}

// documentedStores is hostedStores with a document and its row in the hosted
// store, which is registered as team.
func documentedStores(t *testing.T) *Stores {
	t.Helper()
	_, s := hostedStores(t, map[string]string{
		configPath: teamConfig, ".docstore/" + idA + "-plan.md": "plan\n", ".docstore/" + rowPath(t, idA): "order: \"a0\"\naliases: [\"team-1\"]\n",
	})
	register(t, s, hostedAddress)
	return s
}

func TestReadsBesideAHostedStore(t *testing.T) {
	t.Parallel()
	s := documentedStores(t)
	ctx := t.Context()
	commitDocs(t, s, registered(t, s)[0], map[string]string{
		idB + "-plan.md": "local plan\n", rowPath(t, idB): "order: \"a0\"\n",
	})
	found, err := s.Search(ctx, SearchRequest{Terms: "plan"})
	if err != nil || found.Total != 2 {
		t.Errorf("Search = %+v, %v; want the document of each store", found, err)
	}
	listed, err := s.List(ctx, ListRequest{})
	if err != nil || listed.Total != 2 {
		t.Errorf("List = %+v, %v; want the document of each store", listed, err)
	}
	for text, want := range map[string]string{idB: "local plan\n", idA: "plan\n"} {
		if got := body(t, s, text); got != want {
			t.Errorf("Get(%s) = %q, want %q", text, got, want)
		}
	}
	_, err = s.Get(ctx, Input{Text: "plan"})
	if p := wantCode(t, err, "AMBIGUOUS", 2); !slices.Equal(p.ValidValues, []string{"other:plan", "team:plan"}) {
		t.Errorf("valid values = %v", p.ValidValues)
	}
	_, err = s.AddAliases(ctx, Input{Text: idB}, "team-1")
	if p := wantCode(t, err, "CONFLICT", 5); !strings.Contains(p.Message, "team:plan") {
		t.Errorf("message = %q", p.Message)
	}
	if _, err := s.AddAliases(ctx, Input{Text: idB}, "old-1"); err != nil {
		t.Errorf("AddAliases: %v", err)
	}
	outcomes, err := s.Reindex(ctx)
	if err != nil || len(outcomes) != 2 || outcomes[0].Err != nil || outcomes[1].Err != nil || outcomes[1].Store.Name != "team" {
		t.Errorf("Reindex = %+v, %v; want both stores", outcomes, err)
	}
	_, err = s.GetLock(ctx, Input{Text: idC})
	wantCode(t, err, "NOT_FOUND", 3)
}

func TestReadsThatNameAHostedStore(t *testing.T) {
	t.Parallel()
	s := documentedStores(t)
	ctx := t.Context()
	if got := body(t, s, "team:plan"); got != "plan\n" {
		t.Errorf("body = %q", got)
	}
	if page, err := s.List(ctx, ListRequest{Filter: "team:"}); err != nil || page.Total != 1 {
		t.Errorf("List = %+v, %v", page, err)
	}
	if page, err := s.Search(ctx, SearchRequest{Terms: "plan", Stores: []string{"other", "team"}}); err != nil || page.Total != 1 {
		t.Errorf("Search = %+v, %v", page, err)
	}
	if outcomes, err := s.Reindex(ctx, "team"); err != nil || len(outcomes) != 1 || outcomes[0].Err != nil {
		t.Errorf("Reindex = %+v, %v", outcomes, err)
	}
	if res, err := s.ResolveIDPrefix(ctx, "team:", idA[:6]); err != nil || res.Document.ID != idA {
		t.Errorf("ResolveIDPrefix = %+v, %v", res, err)
	}
}

func TestReadsWithOnlyAHostedStore(t *testing.T) {
	t.Parallel()
	s := documentedStores(t)
	ctx := t.Context()
	if _, err := s.Forget(ctx, "other"); err != nil {
		t.Fatal(err)
	}
	if found, err := s.Search(ctx, SearchRequest{Terms: "plan"}); err != nil || found.Total != 1 {
		t.Errorf("Search = %+v, %v; want the document", found, err)
	}
	if listed, err := s.List(ctx, ListRequest{}); err != nil || listed.Total != 1 {
		t.Errorf("List = %+v, %v; want the document", listed, err)
	}
	// An id that names no document is looked for among the locks of local stores.
	_, err := s.GetLock(ctx, Input{Text: idC})
	wantCode(t, err, "NOT_FOUND", 3)
}

// storeless is repositories whose head holds no store, and with room for one in
// testDir only where nothing is there.
var storeless = map[string]struct {
	files map[string]string
	link  string
	room  bool
}{
	"empty":                    {nil, "", true},
	"no entry":                 {map[string]string{"main.go": "x"}, "", true},
	"entry is a file":          {map[string]string{testDir: "x"}, "", false},
	"entry is a link":          {map[string]string{"main.go": "x"}, testDir, false},
	"no config":                {map[string]string{".docstore/a.md": "x"}, "", false},
	"config is a dir":          {map[string]string{configPath + "/x": "x"}, "", false},
	"config is a symlink":      {map[string]string{".docstore/real.cue": teamConfig}, configPath, false},
	"another program's":        {map[string]string{configPath: "name: \"team\"\nport: 80\n"}, "", false},
	"a store in deeper":        {map[string]string{"examples/docs/config.cue": teamConfig}, "", true},
	"a store at the top":       {map[string]string{"config.cue": teamConfig}, "", true},
	"entry in another case":    {map[string]string{".DocStore/a.md": "x"}, "", false},
	"definitions, not a store": {map[string]string{testDir + "/config.cue": "package x\n\n#A: {format: \"docstore\"}\n"}, "", false},
}

func storelessRepo(t *testing.T, files map[string]string, link string) (*gittest.FakeGitHub, *Stores) {
	t.Helper()
	fake, s := hostedStores(t, files)
	if link != "" {
		gittest.RunInput(t, fake.Dir(), "commit refs/heads/main\ncommitter a <a@example.com> 1800000000 +0000\ndata 4\nlink\n"+
			"from refs/heads/main^0\nM 120000 inline "+link+"\ndata 8\nreal.cue\n", "fast-import", "--quiet")
	}
	return fake, s
}

func TestRegisterWithoutAStore(t *testing.T) {
	t.Parallel()
	for name, tc := range storeless {
		t.Run(name, func(t *testing.T) {
			_, s := storelessRepo(t, tc.files, tc.link)
			before := snapshot(t, s.layout)
			err := registerErr(t, s, hostedAddress)
			p := wantCode(t, err, "NO_STORE", 3)
			if !strings.Contains(p.Fix, "ask the user") || !strings.HasSuffix(p.Fix, "run kb store init <name> "+hostedAddress+" <directory>") {
				t.Errorf("fix = %q", p.Fix)
			}
			if !reflect.DeepEqual(before, snapshot(t, s.layout)) {
				t.Error("a refused register changed the Layout")
			}
		})
	}
}

func TestRegisterRefusals(t *testing.T) {
	t.Parallel()
	store := map[string]string{configPath: teamConfig}
	for name, tc := range map[string]struct {
		files          map[string]string
		address, alias string
		change         func(*testing.T, *gittest.FakeGitHub, *Stores)
		code           string
		exit           int
		fix            string
	}{
		"other host":     {store, "gitlab.com/o/r", "", nil, "INVALID_ARGUMENT", 2, "github.com"},
		"bad alias":      {store, hostedAddress, "team=No", nil, "INVALID_ARGUMENT", 2, "lowercase"},
		"no token":       {store, hostedAddress, "", func(_ *testing.T, _ *gittest.FakeGitHub, s *Stores) { s.gitHub.Env = githost.Env{} }, "UNAUTHENTICATED", 4, "GITHUB_TOKEN"},
		"cannot be seen": {store, hostedAddress, "", func(_ *testing.T, f *gittest.FakeGitHub, _ *Stores) { f.Hide() }, "NOT_FOUND", 3, "check the address " + hostedAddress},
		"invalid config": {map[string]string{configPath: "format: \"docstore\"\nname: 3\n"}, hostedAddress, "", nil, "STORE_CONFIG_INVALID", 78, "ask the user to correct " + configPath},
		"name taken":     {map[string]string{configPath: declared + "name: \"other\"\nfields: {}\n"}, hostedAddress, "", nil, "CONFLICT", 5, "run kb store register " + hostedAddress + " --alias other=<alias>"},
		"alias taken":    {store, hostedAddress, "team=other", nil, "CONFLICT", 5, "run kb store register " + hostedAddress + " --alias team=<alias>"},
		"alias is name":  {store, hostedAddress, "team=team", nil, "CONFLICT", 5, "run kb store register " + hostedAddress + " --alias team=<alias>"},
		"alias of none":  {store, hostedAddress, "crew=c", nil, "INVALID_ARGUMENT", 2, "the store's own name"},
		"name is an alias": {store, hostedAddress, "", func(t *testing.T, _ *gittest.FakeGitHub, s *Stores) {
			if _, err := s.SetAlias(t.Context(), "other", "team"); err != nil {
				t.Fatal(err)
			}
		}, "CONFLICT", 5, "run kb store alias team <alias>"},
	} {
		t.Run(name, func(t *testing.T) {
			fake, s := hostedStores(t, tc.files)
			if tc.change != nil {
				tc.change(t, fake, s)
			}
			before := snapshot(t, s.layout)
			var aliases []string
			if tc.alias != "" {
				aliases = []string{tc.alias}
			}
			err := registerErr(t, s, tc.address, aliases...)
			if p := wantCode(t, err, tc.code, tc.exit); !strings.Contains(p.Fix, tc.fix) {
				t.Errorf("fix = %q, want %q in it", p.Fix, tc.fix)
			}
			if !reflect.DeepEqual(before, snapshot(t, s.layout)) {
				t.Error("a refused register changed the Layout")
			}
		})
	}
}

func TestRegisterWithAnAliasForATakenName(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{configPath: declared + "name: \"other\"\nfields: {}\n"})
	if got := register(t, s, hostedAddress, "other=theirs"); got.Store.AddressName != "theirs" {
		t.Errorf("registered %+v", got)
	}
	wantOnly(t, s, "other", "other")
}

func TestRegisterTwice(t *testing.T) {
	t.Parallel()
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Owner: "Owner", Repo: "Repo", Files: map[string]string{configPath: teamConfig}})
	s := storesOn(t, fake, testLayout(t), nil)
	first := register(t, s, "github.com/Owner/Repo")
	before := snapshot(t, s.layout)[s.layout.registryFile()]
	second := register(t, s, "https://github.com/Owner/Repo.git", "team=t")
	if !second.Existing || second.Store != first.Store || second.Path != first.Path || second.MovedFrom != (Repo{}) || second.FormerDirectory != "" {
		t.Errorf("second = %+v, want %+v as existing", second, first)
	}
	if got := snapshot(t, s.layout)[s.layout.registryFile()]; got != before {
		t.Errorf("the second register changed the registry to %s", got)
	}
	wantNoLeftovers(t, s, 1)
}

func TestConcurrentRegisters(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{configPath: teamConfig})
	// Each is held after its clone until both have one.
	var cloned, done sync.WaitGroup
	cloned.Add(2)
	s.wrapDriver = func(d githost.Driver) githost.Driver { return meetAfterClone{d, &cloned} }
	var got [2]Registration
	var errs [2]error
	for i := range got {
		done.Go(func() { got[i], errs[i] = s.Register(t.Context(), hostedAddress, nil) })
	}
	done.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("registers = %+v, %v", got, errs)
	}
	if a, b := got[0].Stores[0], got[1].Stores[0]; a.Err != nil || b.Err != nil || a.Store != b.Store || a.Existing == b.Existing {
		t.Errorf("registers = %+v", got)
	}
	wantOnly(t, s, "other", "team")
	if dirs := repoDirs(t, s); len(dirs) != 2 {
		t.Errorf("repositories = %v, want the loser's removed", dirs)
	}
}

type meetAfterClone struct {
	githost.Driver
	cloned *sync.WaitGroup
}

func (m meetAfterClone) Clone(ctx context.Context, dir string) error {
	err := m.Driver.Clone(ctx, dir)
	m.cloned.Done()
	m.cloned.Wait()
	return err
}

func TestRegisterWithARepeatingRandomSource(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{configPath: teamConfig})
	s.rand = constantReader{}
	reserved, err := s.makeRepoDir(registry{}, Store{Name: "team"})
	if err != nil {
		t.Fatal(err)
	}
	if err := registerErr(t, s, hostedAddress); err == nil || !strings.Contains(err.Error(), "random source") {
		t.Errorf("Register = %v, want the repeated key reported", err)
	}
	if dirs := repoDirs(t, s); len(dirs) != 2 || !exists(t, s.layout.repoDir(reserved.repoKey)) {
		t.Errorf("repositories = %v, want what was there", dirs)
	}
}

func TestHostedTrace(t *testing.T) {
	t.Parallel()
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: map[string]string{"main.go": "x"}})
	// git carries the token as basic credentials.
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + fake.Token()))
	var mu sync.Mutex
	names := map[string]int{}
	s := storesOn(t, fake, testLayout(t), func(e githost.Event) {
		mu.Lock()
		defer mu.Unlock()
		names[e.Name]++
		text := fmt.Sprintf("%+v %+v", e, e.Git)
		if strings.Contains(text, fake.Token()) || strings.Contains(text, basic) {
			t.Errorf("event holds the token: %s", text)
		}
	})
	if _, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Forget(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	register(t, s, hostedAddress)
	if names["git clone"] != 2 || names["git push"] != 1 || names["git fetch"] != 1 || names["github GET "+fake.RepoPath()] == 0 {
		t.Errorf("events = %v", names)
	}
}

func TestInitHosted(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.FixedZone("", 10*3600))
	schema := docformat.Schema{{Name: "summary", Type: docformat.FieldText}}
	for name, files := range map[string]map[string]string{
		"empty": nil,
		"code":  {"main.go": "package main\n", "docs/a.md": "a\n"},
	} {
		t.Run(name, func(t *testing.T) {
			fake, s := hostedStores(t, files)
			s.now = func() time.Time { return now }
			before := ""
			fetches := 0
			afterPush(s, func() { fetches = fake.Count("POST " + fake.GitPath() + "/git-upload-pack") })
			if files != nil {
				before = gittest.Run(t, fake.Dir(), "ls-tree", "-r", "main") + "\n"
			}
			created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: "https://github.com/owner/repo", Name: "owner", Schema: schema})
			if err != nil {
				t.Fatal(err)
			}
			if got := created.Store; got.Name != "owner" || got.Backend != BackendGitHub || got.Repo.String() != hostedAddress ||
				created.Path != s.layout.repoDir(got.repoKey) || created.Visibility != githost.VisibilityPrivate || created.Cost.BranchAttempts != 1 || created.Cost.HostWrites != 1 {
				t.Errorf("created = %+v", created)
			}
			// A clone of commits and trees is one listing and one fetch. Any more is
			// git fetching a blob by itself.
			if fetches > 2 {
				t.Errorf("the init made %d fetch requests, want only the clone's", fetches)
			}
			want := "refs/heads/main " + created.Commit
			if hostHead(t, fake) != want || gittest.Run(t, created.Path, "for-each-ref", "--format=%(refname) %(objectname)") != want {
				t.Errorf("the host is at %s, want %s there and in the clone", hostHead(t, fake), want)
			}
			if got := gittest.Run(t, fake.Dir(), "log", "-1", "--format=%an|%ae|%cn|%cI|%s", "main"); got !=
				"Ann Author|ann@example.com|Ann Author|2026-12-01T09:00:00+10:00|kb: store init owner" {
				t.Errorf("commit = %s", got)
			}
			after := gittest.Run(t, fake.Dir(), "ls-tree", "-r", "main") + "\n"
			config, rest, _ := strings.Cut(after, "\n")
			if !strings.HasPrefix(config, "100644 blob") || !strings.HasSuffix(config, "\t"+configPath) || rest != before {
				t.Errorf("tree = %s, want config.cue added to %s", after, before)
			}
			src, err := s.ReadConfig(t.Context(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := docformat.DecodeConfig(src.Source)
			if want := (docformat.Config{Name: "owner", Kind: testKind.StoreKind, SizeCap: docformat.DefaultSizeCap, Schema: schema}); err != nil || !reflect.DeepEqual(cfg, want) {
				t.Errorf("config = %+v, %v; want %+v", cfg, err, want)
			}
			wantOnly(t, s, "other", "owner")
		})
	}
}

func TestInitHostedReportsAPublicRepository(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, nil)
	fake.ReplyNext("GET "+fake.RepoPath(), gittest.Reply{
		Status: 200, Body: `{"id":7,"node_id":"R_fake","name":"repo","owner":{"login":"owner"},"default_branch":"main","visibility":"public","private":false}`,
	})
	created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	if err != nil || created.Visibility != githost.VisibilityPublic {
		t.Errorf("created = %+v, %v; want a public store", created, err)
	}
}

// A repository can hold commits on other branches alone.
func TestHostedRepositoryWithoutItsDefaultBranch(t *testing.T) {
	t.Parallel()
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: map[string]string{configPath: teamConfig}, SeedBranch: "dev"})
	s := storesOn(t, fake, testLayout(t), nil)
	dev := hostHead(t, fake)
	err := registerErr(t, s, hostedAddress)
	wantCode(t, err, "NO_STORE", 3)
	created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hostHead(t, fake), dev+"\nrefs/heads/main "+created.Commit; got != want {
		t.Errorf("host refs = %s, want %s", got, want)
	}
}

func TestInitHostedWhoseBranchIsDeletedMeanwhile(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"main.go": "x"})
	deleted := false
	s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
		if !deleted {
			deleted = true
			gittest.Run(t, fake.Dir(), "update-ref", "-d", "refs/heads/main")
		}
		return call()
	}})
	created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if n := gittest.Run(t, fake.Dir(), "rev-list", "--count", "main"); n != "1" || hostHead(t, fake) != "refs/heads/main "+created.Commit {
		t.Errorf("the branch holds %s commits at %s, want %s alone", n, hostHead(t, fake), created.Commit)
	}
}

func TestInitHostedWhereThereIsAnEntry(t *testing.T) {
	t.Parallel()
	for name, tc := range storeless {
		t.Run(name, func(t *testing.T) {
			fake, s := storelessRepo(t, tc.files, tc.link)
			head, before := hostHead(t, fake), snapshot(t, s.layout)
			_, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
			if tc.room {
				if err != nil || hostHead(t, fake) == head {
					t.Errorf("InitHosted = %v, want a store", err)
				}
				return
			}
			p := wantCode(t, err, "CONFLICT", 5)
			wantInOrder(t, p.Fix, "choose another directory", "run kb store init owner "+hostedAddress+" <directory>")
			if hostHead(t, fake) != head || !reflect.DeepEqual(before, snapshot(t, s.layout)) {
				t.Error("a refused init pushed or changed the Layout")
			}
		})
	}
}

func TestInitHostedRefusals(t *testing.T) {
	t.Parallel()
	code := map[string]string{"main.go": "x"}
	noIdentity := func(_ *testing.T, _ *gittest.FakeGitHub, s *Stores) { s.settings.Identity = gitcli.Identity{} }
	for name, tc := range map[string]struct {
		files  map[string]string
		n      NewHostedStore
		change func(*testing.T, *gittest.FakeGitHub, *Stores)
		code   string
		exit   int
		fix    string
	}{
		"other host":      {code, NewHostedStore{Directory: testDir, Repo: "gitlab.com/o/r", Name: "owner"}, nil, "INVALID_ARGUMENT", 2, "github.com"},
		"bad name":        {code, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "No"}, nil, "INVALID_ARGUMENT", 2, "lowercase"},
		"no name":         {code, NewHostedStore{Directory: testDir, Repo: hostedAddress}, nil, "INVALID_ARGUMENT", 2, "lowercase"},
		"bad alias":       {code, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner", Alias: "No"}, nil, "INVALID_ARGUMENT", 2, "lowercase"},
		"bad schema":      {code, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner", Schema: docformat.Schema{{Name: "title", Type: "text"}}}, nil, "INVALID_ARGUMENT", 2, "schema"},
		"no identity":     {code, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"}, noIdentity, "CONFIG_INVALID", 78, "run kb config set author.name <name> and kb config set author.email <email>"},
		"no token":        {code, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"}, func(_ *testing.T, _ *gittest.FakeGitHub, s *Stores) { s.gitHub.Env = githost.Env{} }, "UNAUTHENTICATED", 4, "GITHUB_TOKEN"},
		"cannot be seen":  {code, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"}, func(_ *testing.T, f *gittest.FakeGitHub, _ *Stores) { f.Hide() }, "NOT_FOUND", 3, "check the address " + hostedAddress},
		"name taken":      {code, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "other"}, nil, "CONFLICT", 5, "run kb store init other " + hostedAddress + " .docstore --alias <alias>"},
		"a store there":   {map[string]string{configPath: "junk"}, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"}, nil, "CONFLICT", 5, "choose another directory"},
		"the store there": {map[string]string{configPath: declared + "name: \"owner\"\nfields: {}\n"}, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"}, nil, "CONFLICT", 5, "run kb store register " + hostedAddress},
		"its name there":  {map[string]string{"docs/config.cue": declared + "name: \"owner\"\nfields: {}\n"}, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"}, nil, "CONFLICT", 5, "choose another name for the new store"},
		"no directory":    {code, NewHostedStore{Repo: hostedAddress, Name: "owner"}, nil, "INVALID_ARGUMENT", 2, "name the directory"},
	} {
		t.Run(name, func(t *testing.T) {
			fake, s := hostedStores(t, tc.files)
			if tc.change != nil {
				tc.change(t, fake, s)
			}
			head, before := hostHead(t, fake), snapshot(t, s.layout)
			_, err := s.InitHosted(t.Context(), tc.n)
			if p := wantCode(t, err, tc.code, tc.exit); !strings.Contains(p.Fix, tc.fix) {
				t.Errorf("fix = %q, want %q in it", p.Fix, tc.fix)
			}
			if hostHead(t, fake) != head || !reflect.DeepEqual(before, snapshot(t, s.layout)) {
				t.Error("a refused init pushed or changed the Layout")
			}
		})
	}
}

func TestInitHostedThatLosesItsLease(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{"empty": nil, "code": {"main.go": "1"}} {
		t.Run(name, func(t *testing.T) {
			fake, s := hostedStores(t, files)
			var theirs string
			s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
				if theirs == "" {
					if files == nil {
						gittest.RunInput(t, fake.Dir(), "commit refs/heads/main\ncommitter a <a@example.com> 1800000000 +0000\ndata 1\nx\nM 100644 inline late.go\ndata 1\n2\n", "fast-import", "--quiet")
						theirs = gittest.Run(t, fake.Dir(), "rev-parse", "main")
					} else {
						theirs = commitTo(t, fake.Dir(), map[string]string{"late.go": "2"})
					}
				}
				return call()
			}})
			created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
			if err != nil {
				t.Fatal(err)
			}
			if got := gittest.Run(t, fake.Dir(), "rev-parse", "main", "main^"); got != created.Commit+"\n"+theirs {
				t.Errorf("head and parent = %s, want %s on %s", got, created.Commit, theirs)
			}
			if gittest.Run(t, fake.Dir(), "show", "main:late.go") != "2" || created.Cost.BranchAttempts != 2 {
				t.Errorf("cost = %+v, or the other writer's file is gone", created.Cost)
			}
		})
	}
}

// The reply to the push is lost, and another writer builds on the commit, or
// replaces config.cue, before the branch is read back.
func TestInitHostedWhoseCommitIsBuiltOn(t *testing.T) {
	t.Parallel()
	for name, theirs := range map[string]map[string]string{
		"another file": {"late.go": "2"},
		"its config":   {configPath: declared + "name: \"owner\"\nfields: {}\nsize_cap: \"1MiB\"\n"},
	} {
		t.Run(name, func(t *testing.T) {
			fake, s := hostedStores(t, map[string]string{"main.go": "1"})
			pushes := 0
			s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
				pushes++
				usage, err := call()
				commitTo(t, fake.Dir(), theirs)
				return usage, errors.Join(err, errors.New("connection lost"))
			}})
			created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
			if err != nil {
				t.Fatal(err)
			}
			if pushes != 1 || gittest.Run(t, fake.Dir(), "rev-parse", "main^") != created.Commit ||
				gittest.Run(t, created.Path, "rev-parse", "main") != created.Commit {
				t.Errorf("%d pushes, created = %+v; want the one commit, below the host's head", pushes, created)
			}
			fake.Close()
			if _, err := s.ReadConfig(t.Context(), "owner"); err != nil {
				t.Error(err)
			}
			wantOnly(t, s, "other", "owner")
		})
	}
}

func TestInitHostedBeatenToTheStore(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"main.go": "1"})
	s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
		commitTo(t, fake.Dir(), map[string]string{configPath: teamConfig})
		return call()
	}})
	before := hostedSnapshot(t, s.layout)
	_, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	if p := wantCode(t, err, "CONFLICT", 5); !strings.Contains(p.Fix, "choose another directory") {
		t.Errorf("fix = %q", p.Fix)
	}
	if !reflect.DeepEqual(before, hostedSnapshot(t, s.layout)) {
		t.Error("the refused init changed the Layout")
	}
}

func TestInitHostedContended(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"main.go": "0"})
	pushes := 0
	s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
		pushes++
		commitTo(t, fake.Dir(), map[string]string{"main.go": fmt.Sprint(pushes)})
		return call()
	}})
	_, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	if p := wantCode(t, err, "CONTENDED", 75); pushes != branchAttempts || !strings.Contains(p.Message, "store owner") {
		t.Errorf("%d pushes, message = %q", pushes, p.Message)
	}
	wantOnly(t, s, "other")
}

func TestInitHostedUnresolved(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{"main.go": "x"})
	lost := errors.New("connection lost")
	s.hook(hooks{
		push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
			usage, err := call()
			return usage, errors.Join(err, lost)
		},
		readRefs: func() error { return lost },
	})
	before := hostedSnapshot(t, s.layout)
	_, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	p := wantCode(t, err, "UPSTREAM_ERROR", 75)
	if !strings.Contains(p.Message, "may have") ||
		p.Fix != "run kb store register "+hostedAddress+", or if that does not find store owner, run kb store init owner "+hostedAddress+" .docstore again" {
		t.Errorf("payload = %+v", p)
	}
	if !reflect.DeepEqual(before, hostedSnapshot(t, s.layout)) {
		t.Error("the init changed the Layout")
	}
}

func TestInitHostedThatClashesAfterItsPush(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		name, alias string
		fix         string
	}{
		"name": {"owner", "", "run kb store register " + hostedAddress + " --alias owner=<alias>"},
		"name is an alias": {"third", "owner",
			"run kb store alias owner <alias>, then run kb store register " + hostedAddress},
	} {
		t.Run(name, func(t *testing.T) {
			fake, s := hostedStores(t, map[string]string{"main.go": "x"})
			afterPush(s, func() { takeName(t, s, tc.name, tc.alias) })
			_, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
			p := wantCode(t, err, "CONFLICT", 5)
			if !strings.Contains(p.Message, "the store now exists in "+hostedAddress) ||
				!strings.HasSuffix(p.Fix, tc.fix) || strings.Contains(p.Fix, "kb store init") {
				t.Errorf("payload = %+v", p)
			}
			wantOnly(t, s, slices.Sorted(slices.Values([]string{"other", tc.name}))...)
			if dirs := repoDirs(t, s); len(dirs) != 1 {
				t.Errorf("repositories = %v, want the failed init's removed", dirs)
			}
			gittest.Run(t, fake.Dir(), "rev-parse", "main:"+configPath)

			// The fix works.
			s.unhook()
			if tc.alias != "" {
				if _, err := s.SetAlias(t.Context(), tc.alias, "changed"); err != nil {
					t.Fatal(err)
				}
				register(t, s, hostedAddress)
			} else {
				register(t, s, hostedAddress, "owner=mine")
			}
		})
	}
}

func TestInitHostedWhoseAliasIsTakenAfterItsPush(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{"main.go": "x"})
	afterPush(s, func() { takeName(t, s, "third", "mine") })
	_, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner", Alias: "mine"})
	if p := wantCode(t, err, "CONFLICT", 5); !strings.HasSuffix(p.Fix, "run kb store register "+hostedAddress+" --alias owner=<alias>") {
		t.Errorf("fix = %q", p.Fix)
	}
}

func TestInitHostedRegisteredByAnotherProcess(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"main.go": "x"})
	theirs := storesOn(t, fake, s.layout, nil)
	var other registeredStore
	afterPush(s, func() { other = register(t, theirs, hostedAddress) })
	created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if created.Store != other.Store || created.Path != other.Path || hostHead(t, fake) != "refs/heads/main "+created.Commit ||
		created.Cost.HostWrites != 1 || created.Visibility != githost.VisibilityPrivate {
		t.Errorf("created = %+v, want the store of %+v", created, other)
	}
	wantOnly(t, s, "other", "owner")
	if dirs := repoDirs(t, s); len(dirs) != 2 {
		t.Errorf("repositories = %v, want one clone", dirs)
	}
}

func TestInitHostedInterruptedAfterItsPush(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"main.go": "x"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	afterPush(s, cancel)
	created, err := s.InitHosted(ctx, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	if err != nil || ctx.Err() == nil {
		t.Fatalf("InitHosted = %v, with the context at %v; want the init finished after the cancellation", err, ctx.Err())
	}
	if want := "refs/heads/main " + created.Commit; hostHead(t, fake) != want ||
		gittest.Run(t, created.Path, "for-each-ref", "--format=%(refname) %(objectname)") != want {
		t.Errorf("the host is at %s, want %s there and in the clone", hostHead(t, fake), want)
	}
	wantOnly(t, s, "other", "owner")
}

func TestInitHostedInterruptedBeforeItsPush(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"main.go": "x"})
	head, before := hostHead(t, fake), hostedSnapshot(t, s.layout)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.hook(hooks{push: func(call func() (githost.Usage, error)) (githost.Usage, error) {
		cancel()
		return call()
	}})
	if _, err := s.InitHosted(ctx, NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"}); !errors.Is(err, context.Canceled) {
		t.Errorf("InitHosted = %v, want the cancellation", err)
	}
	if hostHead(t, fake) != head || !reflect.DeepEqual(before, hostedSnapshot(t, s.layout)) {
		t.Error("the interrupted init pushed or changed the Layout")
	}
}

func TestInitHostedThatCannotReadTheRegistryAfterItsPush(t *testing.T) {
	t.Parallel()
	register := "run kb store register " + hostedAddress
	for code, tc := range map[string]struct {
		exit    int
		fix     string
		breakIt func(Layout)
	}{
		"UPGRADE_REQUIRED": {78, "; then " + register, func(l Layout) { writeFile(t, l.versionFile(), "99\n") }},
		"CONFIG_INVALID":   {78, "; then " + register, func(l Layout) { writeFile(t, l.registryFile(), "stores: {") }},
		"UNKNOWN": {1, register, func(l Layout) {
			if err := errors.Join(os.Remove(l.registryFile()), os.Mkdir(l.registryFile(), 0o700)); err != nil {
				t.Error(err)
			}
		}},
	} {
		_, s := hostedStores(t, map[string]string{"main.go": "x"})
		afterPush(s, func() { tc.breakIt(s.layout) })
		_, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
		if p := wantCode(t, err, code, tc.exit); !strings.HasSuffix(p.Fix, tc.fix) || !strings.Contains(p.Message, "the store now exists in") {
			t.Errorf("%s: fix = %q", code, p.Fix)
		}
		if dirs := repoDirs(t, s); len(dirs) != 1 {
			t.Errorf("%s: repositories = %v, want the failed init's removed", code, dirs)
		}
	}
}

func TestHostedStoresReportAnUnsyncedRegistry(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{"main.go": "x"})
	unsyncedConfig(t, s)
	created, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	wantResult(t, err, created)
	if created.Store.Name != "owner" || !exists(t, created.Path) {
		t.Errorf("InitHosted = %+v, want the registered store", created)
	}
	if _, err := s.Forget(t.Context(), "owner"); err == nil {
		t.Fatal("the registry synced")
	}
	got, err := s.Register(t.Context(), hostedAddress, nil)
	if err == nil {
		t.Fatal("the registry synced")
	}
	if carried, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(carried, got) {
		t.Errorf("the error carries %+v, want %+v", carried, got)
	}
	if got.Stores[0].Store.Name != "owner" || got.Stores[0].Existing || !exists(t, got.Path) {
		t.Errorf("Register = %+v, want the registered store", got)
	}
}

func TestRegisterLeavesNoTemporaryClone(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{configPath: teamConfig})
	s.wrapDriver = func(d githost.Driver) githost.Driver { return failingClone{d} }
	if err := registerErr(t, s, hostedAddress); err == nil {
		t.Fatal("the register succeeded")
	}
	if dirs := repoDirs(t, s); len(dirs) != 1 {
		t.Errorf("repositories = %v", dirs)
	}
}

type failingClone struct{ githost.Driver }

func (failingClone) Clone(_ context.Context, dir string) error {
	return errors.Join(errors.New("cut off"), os.WriteFile(filepath.Join(dir, "partial"), nil, 0o600))
}

// A clone that git could not write names the directory of the stores' clones,
// as its own is gone once the command fails, and the init pushes nothing.
func TestRegisterAndInitOfACloneThatCannotBeWritten(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*Stores) error{
		"register": func(s *Stores) error { err := registerErr(t, s, hostedAddress); return err },
		"init": func(s *Stores) error {
			_, err := s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"main.go": "x"}
			if name == "register" {
				files = map[string]string{configPath: teamConfig}
			}
			fake, s := hostedStores(t, files)
			head, before := hostHead(t, fake), hostedSnapshot(t, s.layout)
			s.wrapDriver = func(d githost.Driver) githost.Driver { return unwritableClone{d} }
			p := wantCode(t, run(s), "CLONE_UNWRITABLE", 78)
			wantHolds(t, "fix", p.Fix, s.layout.reposDir(), "sandbox", "free space")
			if hostHead(t, fake) != head || !reflect.DeepEqual(before, hostedSnapshot(t, s.layout)) {
				t.Error("the failed command pushed or changed the Layout")
			}
		})
	}
}

type unwritableClone struct{ githost.Driver }

func (unwritableClone) Clone(context.Context, string) error {
	return githost.CodeCloneUnwritable.New("git could not write the repository on this machine: No space left on device", "")
}

func TestHostedFixesWithoutAVocabulary(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, map[string]string{"main.go": "x"})
	s.settings.Vocabulary = Vocabulary{}
	err := registerErr(t, s, hostedAddress)
	if p := wantCode(t, err, "NO_STORE", 3); !strings.HasSuffix(p.Fix, "only then initialise a store in "+hostedAddress) {
		t.Errorf("fix = %q", p.Fix)
	}
	afterPush(s, func() { takeName(t, s, "owner", "") })
	_, err = s.InitHosted(t.Context(), NewHostedStore{Directory: testDir, Repo: hostedAddress, Name: "owner"})
	if p := wantCode(t, err, "CONFLICT", 5); p.Fix != "register "+hostedAddress+" with an alias for store owner on this machine that no store uses" {
		t.Errorf("fix = %q", p.Fix)
	}
	if fake.Count("POST /graphql") != 0 {
		t.Error("an init wrote through the API")
	}
}

func TestDoctorJudgesTheDocumentsOfAHostedStore(t *testing.T) {
	t.Parallel()
	row, err := docformat.RowPath(idA)
	if err != nil {
		t.Fatal(err)
	}
	for name, age := range map[string]time.Duration{"no lock age": 0, "lock age": time.Hour} {
		t.Run(name, func(t *testing.T) {
			_, s := hostedStores(t, map[string]string{
				configPath:                          teamConfig,
				".docstore/" + idA + "-plan.md":     "plan\n",
				".docstore/" + row:                  "order: \"a0\"\n",
				".docstore/" + idB + "-rowless.md":  "rowless\n",
				".docstore/" + idC + "-Bad Name.md": "bad\n",
			})
			s.settings.LockAgeWarning = &age
			register(t, s, hostedAddress)
			h := doctorOf(t, s)
			wantCodes(t, h, "INVALID_FILENAME", "ROW_MISSING")
			if got := resultOf(t, h, "ROW_MISSING").Subject; got != "team:rowless" {
				t.Errorf("subject = %s", got)
			}
		})
	}
}

// The documents of a hosted store and of a local one are judged together.
func TestDoctorOfLocalDocumentsBesideAHostedStore(t *testing.T) {
	t.Parallel()
	rowA, rowB, rowC := rowPath(t, idA), rowPath(t, idB), rowPath(t, idC)
	_, s := hostedStores(t, map[string]string{
		configPath:                       teamConfig,
		".docstore/" + idA + "-plan.md":  "plan\n",
		".docstore/" + rowA:              "order: \"a0\"\n",
		".docstore/" + idB + "-other.md": "other\n",
		".docstore/" + rowB:              "order: \"a1\"\n",
	})
	register(t, s, hostedAddress)
	other := registered(t, s)[0]
	commitDocs(t, s, other, map[string]string{
		docformat.ConfigFile: declared + "name: \"other\"\nfields: {\n\tneeds: {type: \"relation\"}\n}\n",
		idC + "-local.md":    "local\n",
		rowC:                 "order: \"a0\"\nneeds: [\"" + idB + "\"]\n",
	})
	wantCodes(t, doctorOf(t, s))

	commitDocs(t, s, other, map[string]string{idA + "-plan.md": "plan\n", rowA: "order: \"a1\"\n"})
	wantHolds(t, "problem", resultOf(t, doctorOf(t, s), CheckInterruptedMove).Problem, "other:plan", "team:plan")
}

func TestDoctorOfAHostedStoreItCannotUse(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change, code string
	}{
		"no config":      {"D " + configPath + "\n", "STORE_CONFIG_MISSING"},
		"invalid config": {"M 100644 inline " + configPath + "\ndata 8\nname: 3\n\n", "STORE_CONFIG_INVALID"},
		"another name":   {"M 100644 inline " + configPath + "\ndata 13\nname: \"crew\"\n\n", "STORE_CONFIG_MISSING"},
	} {
		t.Run(name, func(t *testing.T) {
			_, s := hostedStores(t, map[string]string{configPath: teamConfig})
			st := register(t, s, hostedAddress, "team=t").Store
			// Register refuses both states, so the host is changed afterwards.
			gittest.RunInput(t, hostDir(t, s, st), "commit refs/heads/main\ncommitter a <a@example.com> 1800000000 +0000\n"+
				"data 6\nchange\nfrom refs/heads/main^0\n"+tc.change, "fast-import", "--quiet")
			for _, readOnly := range []bool{false, true} {
				setReadOnly(t, s, "team", readOnly)
				fix := resultOf(t, doctorOf(t, s), tc.code).Fix
				// Only a config that is there can be checked out and corrected.
				if tc.code == "STORE_CONFIG_INVALID" {
					wantHolds(t, "fix", fix, "run kb store config checkout team")
					if readOnly != strings.Contains(fix, "readonly") {
						t.Errorf("read-only %v: fix = %q", readOnly, fix)
					}
				} else {
					wantHolds(t, "fix", fix, "run kb store register "+hostedAddress+" again")
				}
				if (tc.code == "STORE_CONFIG_MISSING") != strings.Contains(fix, "register") || (tc.code == "STORE_CONFIG_MISSING" && strings.Contains(fix, "config checkout")) {
					t.Errorf("fix = %q", fix)
				}
			}
		})
	}
}

func TestDoctorOfAHostedStoreWithoutItsClone(t *testing.T) {
	t.Parallel()
	_, s := hostedStores(t, map[string]string{configPath: teamConfig})
	st := register(t, s, hostedAddress).Store
	if err := os.RemoveAll(s.layout.repoDir(st.repoKey)); err != nil {
		t.Fatal(err)
	}
	wantHolds(t, "fix", resultOf(t, doctorOf(t, s), "STORE_UNREADABLE").Fix, "replace the clone", "run kb store reclone team")
}
