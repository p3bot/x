package docstore

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
type backend struct{ host *fakeHost }

// onEachBackend runs test over local stores, and over blobless clones of hosted
// ones.
func onEachBackend(t *testing.T, test func(t *testing.T, b *backend)) {
	t.Helper()
	t.Run("local", func(t *testing.T) { test(t, &backend{}) })
	t.Run("github", func(t *testing.T) { test(t, newHostedBackend(t)) })
}

// fakeHost is github.com with a repository for each owner.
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
		// A git URL starts with the owner, a REST one with /repos/ and then it, and
		// a GraphQL request names it in its variables.
		owner, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/"), "/")
		if r.URL.Path == "/graphql" {
			var err error
			if owner, err = graphQLOwner(r); err != nil {
				t.Error(err)
				return
			}
		}
		repo := h.repo(owner)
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
		return s.layout.repoDir(st.Key)
	}
	dir, ok := hostDirs.Load(s.gitHub.GitURL)
	if !ok {
		t.Fatalf("store %s has no fake host", st.AddressName)
	}
	return dir.(func(string) string)(st.Repo.Owner)
}

// graphQLOwner reads the owner that a GraphQL request names, by the node id of
// its repository or by name, and leaves the body to be read again.
func graphQLOwner(r *http.Request) (string, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return "", err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var req struct {
		Variables struct {
			RID   string `json:"rid"`
			Owner string `json:"owner"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", err
	}
	if owner, _, ok := strings.Cut(strings.TrimPrefix(req.Variables.RID, "R_fake_"), "/"); ok {
		return owner, nil
	}
	return req.Variables.Owner, nil
}

func (h *fakeHost) repo(owner string) *gittest.FakeGitHub {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.repos[owner]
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
	opts := Options{Layout: l, Settings: set, Git: gitcli.ProcessEnv(), Trace: trace, Host: "laptop", PID: 42}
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
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{
		Owner: name, Files: map[string]string{configPath: "name: \"" + name + "\"\nfields: {}\n"},
	})
	b.host.mu.Lock()
	b.host.repos[name] = fake
	b.host.mu.Unlock()
	return register(t, s, gitHubHost+"/"+name+"/repo", alias).Store
}

// repoDir is the repository that other writers of the store push to.
func (b *backend) repoDir(s *Stores, st Store) string {
	if b.host == nil {
		return s.layout.repoDir(st.Key)
	}
	return b.host.repo(st.Repo.Owner).Dir()
}

// commit is commitDocs, but a hosted store's clone then has the commit as its
// head and none of its new blobs, not even config.cue, which a sync fetches.
func (b *backend) commit(t *testing.T, s *Stores, st Store, files map[string]string) string {
	t.Helper()
	full := map[string]string{}
	for p, content := range files {
		full[docformat.StoreDir+"/"+p] = content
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
	host, err := s.gitHubRepo(t.Context(), st.Repo)
	if err != nil {
		t.Fatal(err)
	}
	dir := s.layout.repoDir(st.Key)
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
	host, err := s.gitHubRepo(t.Context(), st.Repo)
	if err != nil {
		t.Fatal(err)
	}
	dir := s.layout.repoDir(st.Key)
	if err := host.FetchCommits(t.Context(), dir, []string{head}); err != nil {
		t.Fatal(err)
	}
	if config, err := gittest.RunErr(t, hostDir(t, s, st), "rev-parse", "--verify", "--quiet", head+":"+configPath); err == nil {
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
		ids[i] = gittest.Run(t, b.repoDir(s, st), "rev-parse", "main:"+docformat.StoreDir+"/"+p)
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
