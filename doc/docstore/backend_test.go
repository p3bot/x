package docstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// backend makes the stores of a test: local ones, or with a host, ones on it.
type backend struct {
	host *fakeHost
	// shared has each repository on the host hold a neighbour too, a registered store
	// of another kind, which must be as it was when the test ends.
	shared bool
}

// onEachBackend runs test over local stores, over blobless clones of hosted ones,
// and over ones that share their repository with a store of another kind, in
// parallel, and returns before any has run.
func onEachBackend(t *testing.T, test func(t *testing.T, b *backend)) {
	t.Helper()
	t.Run("local", func(t *testing.T) {
		t.Parallel()
		test(t, &backend{})
	})
	t.Run("github", func(t *testing.T) {
		t.Parallel()
		test(t, newHostedBackend(t))
	})
	t.Run("shared", func(t *testing.T) {
		t.Parallel()
		b := newHostedBackend(t)
		b.shared = true
		test(t, b)
	})
}

// neighbourKind is the kind of a neighbour, which no test's tool has.
var neighbourKind = docformat.StoreKind{Name: "neighbour", Extension: ".md", Syntax: docformat.SyntaxPlain}

// neighbour is the name of the store that shares the repository of the store name.
// It is sorted after every other.
func neighbour(name string) string { return "zz-" + name }

// neighbourFiles is the files of a neighbour, whose directory is not its name. Its
// document has the path and the name that a test gives its own.
func neighbourFiles(t *testing.T, name, id string) map[string]string {
	t.Helper()
	const dir = ".beside/"
	return map[string]string{
		dir + "config.cue":                 declare(neighbourKind) + "name: \"" + neighbour(name) + "\"\nfields: {}\n",
		dir + "notes/" + id + "-plan.md":   "# Not yours\n",
		dir + rowPath(t, id):               "order: \"a0\"\n",
		dir + "notes/" + id + "-att-x.png": "x",
	}
}

// total is how many stores a machine has with n that a test made.
func (b *backend) total(n int) int {
	if b.shared {
		return 2 * n
	}
	return n
}

// guardNeighbour fails the test if, when it ends, the neighbour of st is not as it
// is now: its files on the host, its registry entry, and its having no lock.
func (b *backend) guardNeighbour(t *testing.T, s *Stores, st Store) {
	t.Helper()
	name := neighbour(st.Name)
	fake := b.host.repo(st.Repo.Owner)
	state := func() string {
		out := gittest.Run(t, fake.Dir(), "rev-parse", "HEAD:.beside") + "\n" + gittest.Run(t, fake.Dir(), "for-each-ref", lockRef(Store{Name: name}, ""))
		reg, err := s.readRegistry()
		if err != nil {
			return out
		}
		for _, e := range reg.stores {
			if e.Name == name {
				out += "\n" + e.Key + " " + e.Alias + " " + e.Directory
			}
		}
		return out
	}
	before := state()
	t.Cleanup(func() {
		if after := state(); after != before {
			t.Errorf("the other store of the repository changed from\n%s\nto\n%s", before, after)
		}
	})
}

// fakeHost is github.com with a repository for each owner. A moved repository
// answers at its former owner too, until another takes that owner.
type fakeHost struct {
	url string
	// down drops every request, as a host that cannot be reached.
	down atomic.Bool
	// blobUploads counts the blobs sent to the host through its API.
	blobUploads atomic.Int64

	mu    sync.Mutex
	repos map[string]*gittest.FakeGitHub
}

func newHostedBackend(t *testing.T) *backend {
	t.Helper()
	gittest.Hermetic(t)
	h := &fakeHost{repos: map[string]*gittest.FakeGitHub{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.down.Load() {
			panic(http.ErrAbortHandler)
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/blobs") {
			h.blobUploads.Add(1)
		}
		// A git URL starts with the owner, a REST one with /repos/ and then it, or
		// with /repositories/ and the repository's id, and a GraphQL request names
		// the repository's node id or its owner in its variables.
		owner, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/"), "/")
		repo := h.repo(owner)
		if id, ok := strings.CutPrefix(r.URL.Path, "/repositories/"); ok {
			id, _, _ = strings.Cut(id, "/")
			repo = h.find(func(f *gittest.FakeGitHub) bool { return f.ID() == id })
		}
		if r.URL.Path == "/graphql" {
			rid, owner, err := graphQLRepo(r)
			if err != nil {
				t.Error(err)
				return
			}
			repo = h.repo(owner)
			if rid != "" {
				repo = h.find(func(f *gittest.FakeGitHub) bool { return f.NodeID() == rid })
			}
		}
		if repo == nil {
			http.NotFound(w, r)
			return
		}
		target, err := url.Parse(repo.GitURL())
		if err != nil {
			t.Error(err)
			return
		}
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	hostDirs.Store(srv.URL, func(owner string) string { return h.repo(owner).Dir() })
	t.Cleanup(func() { hostDirs.Delete(srv.URL) })
	return &backend{host: h}
}

// hostDirs is the repository of each owner on each fake host, by the host's
// URL, so that a helper given only the Stores finds the host of a hosted store.
var hostDirs sync.Map

// hostDir is the repository that holds a store's branch and locks: the local
// store's own, or a hosted store's on its fake host.
func hostDir(t *testing.T, s *Stores, st Store) string {
	t.Helper()
	if !st.hosted() {
		return s.layout.repoDir(st.repoKey)
	}
	dir, ok := hostDirs.Load(s.gitHub.GitURL)
	if !ok {
		t.Fatalf("store %s has no fake host", st.AddressName)
	}
	return dir.(func(string) string)(st.Repo.Owner)
}

// graphQLRepo reads the repository that a GraphQL request names, by its node id
// or by its owner, and leaves the body to be read again.
func graphQLRepo(r *http.Request) (rid, owner string, err error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return "", "", err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var req struct {
		Variables struct {
			RID   string `json:"rid"`
			Owner string `json:"owner"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", "", err
	}
	return req.Variables.RID, req.Variables.Owner, nil
}

func (h *fakeHost) repo(owner string) *gittest.FakeGitHub {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.repos[owner]
}

// find returns the repository that match picks, or nil.
func (h *fakeHost) find(match func(*gittest.FakeGitHub) bool) *gittest.FakeGitHub {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, f := range h.repos {
		if match(f) {
			return f
		}
	}
	return nil
}

// move renames or transfers the repository of st to the address of to. Its
// former owner still reaches it.
func (h *fakeHost) move(st Store, to Repo) *gittest.FakeGitHub {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.repos[st.Repo.Owner]
	f.Move(to.Owner, to.Name)
	h.repos[to.Owner] = f
	return f
}

// add makes another repository of files, named repo, the one of owner.
func (h *fakeHost) add(t *testing.T, owner, repo string, files map[string]string) {
	t.Helper()
	f := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Owner: owner, Repo: repo, Files: files})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.repos[owner] = f
}

// stores is newStores on the backend.
func (b *backend) stores(t *testing.T) *Stores {
	t.Helper()
	gittest.Hermetic(t)
	return b.open(t, testLayout(t), Settings{Identity: testIdentity}, nil)
}

// open opens a Layout as another process does.
func (b *backend) open(t *testing.T, l Layout, set Settings, trace githost.Trace) *Stores {
	t.Helper()
	opts := Options{Kind: testKind, Layout: l, Settings: set, Git: gitcli.ProcessEnv(), Trace: trace, Host: "laptop", PID: 42}
	if b.host != nil {
		opts.GitHost = gittest.FakeGitHubEnv("fake-token")
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if b.host != nil {
		s.gitHub.APIURL, s.gitHub.GitURL = b.host.url, b.host.url
		s.sleep = func(context.Context, time.Duration) error { return nil }
	}
	return s
}

// init makes a store. On a host its repository's owner has its name.
func (b *backend) init(t *testing.T, s *Stores, name, alias string) Store {
	t.Helper()
	if b.host == nil {
		return initStore(t, s, name, alias)
	}
	files := map[string]string{name + "/config.cue": declare(s.kind.StoreKind) + "name: \"" + name + "\"\nfields: {}\n"}
	if b.shared {
		b.host.mu.Lock()
		id := fmt.Sprintf("nnnnnnnnn%d", len(b.host.repos)+2)
		b.host.mu.Unlock()
		maps.Copy(files, neighbourFiles(t, name, id))
	}
	b.host.add(t, name, "repo", files)
	var aliases []string
	if alias != "" {
		aliases = []string{name + "=" + alias}
	}
	st := registerAll(t, s, gitHubHost+"/"+name+"/repo", aliases...)[name]
	if b.shared {
		b.guardNeighbour(t, s, st)
	}
	return st
}

// repoDir is the repository that other writers of the store push to.
func (b *backend) repoDir(s *Stores, st Store) string {
	if b.host == nil {
		return s.layout.repoDir(st.repoKey)
	}
	return b.host.repo(st.Repo.Owner).Dir()
}

// commit is commitDocs, but a hosted store's clone then has the commit as its
// head and none of its new blobs, not even config.cue, which a sync fetches.
func (b *backend) commit(t *testing.T, s *Stores, st Store, files map[string]string) string {
	t.Helper()
	full := map[string]string{}
	for p, content := range files {
		full[st.at("").path(p)] = content
	}
	head := commitTo(t, b.repoDir(s, st), full)
	b.follow(t, s, st, head)
	return head
}

// follow moves the head of a hosted store's clone to a commit of the host, and
// fetches none of its blobs.
func (b *backend) follow(t *testing.T, s *Stores, st Store, head string) {
	t.Helper()
	if b.host == nil {
		return
	}
	host, err := s.gitHubRepo(t.Context(), nil, st.Repo)
	if err != nil {
		t.Fatal(err)
	}
	dir := s.layout.repoDir(st.repoKey)
	if err := host.FetchCommits(t.Context(), dir, []string{head}); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "update-ref", "refs/heads/main", head)
}

// followAsSync moves the head of a hosted store's clone to a commit of the
// host, as a sync that found it there would: with the commit's config.cue, and
// no other blob.
func followAsSync(t *testing.T, s *Stores, st Store, head string) {
	t.Helper()
	if !st.hosted() {
		return
	}
	host, err := s.gitHubRepo(t.Context(), nil, st.Repo)
	if err != nil {
		t.Fatal(err)
	}
	dir := s.layout.repoDir(st.repoKey)
	if err := host.FetchCommits(t.Context(), dir, []string{head}); err != nil {
		t.Fatal(err)
	}
	if config, err := gittest.RunErr(t, hostDir(t, s, st), "rev-parse", "--verify", "--quiet", head+":"+st.configPath()); err == nil {
		if err := host.FetchObjects(t.Context(), dir, []string{config}); err != nil {
			t.Fatal(err)
		}
	}
	ref := gittest.Run(t, dir, "symbolic-ref", "HEAD")
	gittest.Run(t, dir, "update-ref", ref, head)
}

// policyStore makes a store whose documents all have one policy.
func (b *backend) policyStore(t *testing.T, s *Stores, name string, policy docformat.Policy) Store {
	t.Helper()
	st := b.init(t, s, name, "")
	commitDocs(t, s, st, map[string]string{"config.cue": configWith(name, policy, "")})
	return st
}

// blobs returns the ids of files at the store's head, sorted.
func (b *backend) blobs(t *testing.T, s *Stores, st Store, files ...string) []string {
	t.Helper()
	ids := make([]string, len(files))
	for i, p := range files {
		ids[i] = gittest.Run(t, b.repoDir(s, st), "rev-parse", "main:"+st.at("").path(p))
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// batches records the ids of each fetch of blobs.
type batches struct {
	mu  sync.Mutex
	all [][]string
}

// recordFetches records the fetches of blobs that s runs from now on, with during
// called before each, when it is not nil.
func recordFetches(s *Stores, during func()) *batches {
	b := &batches{}
	s.hook(hooks{fetch: func(ids []string, call func() error) error {
		b.mu.Lock()
		b.all = append(b.all, slices.Sorted(slices.Values(ids)))
		b.mu.Unlock()
		if during != nil {
			during()
		}
		return call()
	}})
	return b
}

// want asserts the batches since the last call of it.
func (b *batches) want(t *testing.T, what string, want ...[]string) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !slices.EqualFunc(b.all, want, slices.Equal[[]string]) {
		t.Errorf("%s fetched %v, want %v", what, b.all, want)
	}
	b.all = nil
}
