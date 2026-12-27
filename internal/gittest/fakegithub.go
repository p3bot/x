package gittest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p3bot/x/git/githost"
)

// FakeGitHub is a repository served the way GitHub serves one: its REST and
// GraphQL APIs and git over smart HTTP, all backed by a local bare
// repository with real compare-and-swap semantics. It reproduces the host
// behaviour the research measured, so the GitHub driver is tested against it
// without the network:
//
//   - object ids equal git's own (F15), unless ReturnDifferentCommitID asks
//   - a ref update the client saw fail may have applied (F6), and an
//     untyped GraphQL failure is how a lost compare-and-swap looks (F7)
//   - a permission refusal is a typed GraphQL FORBIDDEN (F14)
//   - a branch rule a test sets refuses a push as GitHub does, and is read
//     through refUpdateRule, the branch protection, and the rulesets, each
//     showing only what GitHub's does (measured on a live repository)
//   - GraphQL cannot read refs outside refs/heads and refs/tags (F3), and
//     REST ref PATCH and DELETE are unconditional (F4): the fake fails the
//     test that uses either, since the driver never should
//   - 409 on an empty repository, for ref reads and object writes alike,
//     and 422 for an empty tree create; a commit on the empty tree is
//     accepted, with a committer GitHub dates
//   - 404 for a repository its token cannot see
//   - a clone or fetch may filter, and may ask for any object by its id
//   - the contents API serves the file a symlink names, not the link's text
//     (measured on a public repository)
//   - a repository keeps its id and node id when Move renames or transfers
//     it, and its former address answers a REST request with a 301 to
//     /repositories/<id>, and git as the repository, until another fake
//     answers there (measured on private repositories); a GraphQL query by
//     its former owner and name finds nothing, which is assumed, not
//     measured, so that code relying on GitHub following a rename fails
//
// Rate limits and the other failure replies that need no repository state
// are canned with ReplyNext. It is safe for concurrent use.
type FakeGitHub struct {
	t      testing.TB
	nodeID string
	token  string
	dir    string
	srv    *httptest.Server
	env    []string
	// backend is git's smart HTTP CGI, or "" when git lacks it.
	backend string

	mu sync.Mutex
	// owner and repo are where the repository is, and formerly where it was.
	owner, repo string
	formerly    [][2]string
	id          string
	now         func() time.Time
	faults      []githost.Fault
	replies     []cannedReply
	delays      []delay
	differing   int
	corrupt     map[string]int
	pageSize    int
	hidden      bool
	rules       branchRules
	log         []string
}

type cannedReply struct {
	route string
	reply Reply
}

type delay struct {
	route string
	d     time.Duration
}

// Reply is a canned HTTP response of the fake.
type Reply struct {
	Status int
	Header http.Header
	Body   string
}

// FakeGitHubOptions configures NewFakeGitHub.
type FakeGitHubOptions struct {
	// Files seeds the default branch with one commit of these files, keyed by
	// slash-separated path. Nil leaves the repository empty, which GitHub
	// answers with 409.
	Files map[string]string
	// SeedBranch is the branch Files are committed to, when it is not the
	// default branch: the repository then holds a commit, and so is not
	// empty, but its default branch is yet to be created.
	SeedBranch string
	// Owner and Repo name the repository; empty are "owner" and "repo".
	Owner, Repo string
	// Token is the credential the fake accepts; empty is "fake-token".
	Token string
	// Now is the host clock, which dates commits and every response's Date
	// header; nil is time.Now. SetClock changes it.
	Now func() time.Time
}

// NewFakeGitHub starts a fake GitHub host that stops when t ends.
func NewFakeGitHub(t testing.TB, opts FakeGitHubOptions) *FakeGitHub {
	t.Helper()
	Hermetic(t)
	f := &FakeGitHub{t: t, owner: opts.Owner, repo: opts.Repo, token: opts.Token, now: opts.Now, rules: branchRules{
		classic: map[string]ClassicRule{}, rulesets: map[string][]Ruleset{}, permissions: map[string]bool{"admin": true},
	}}
	if f.owner == "" {
		f.owner = "owner"
	}
	if f.repo == "" {
		f.repo = "repo"
	}
	if f.token == "" {
		f.token = "fake-token"
	}
	if f.now == nil {
		f.now = time.Now
	}
	if opts.Files != nil {
		f.dir, _ = BareWithTree(t, opts.Files)
		if opts.SeedBranch != "" {
			Run(t, f.dir, "branch", "--move", Branch, opts.SeedBranch)
			// The move takes HEAD with it, where the host still names its default.
			Run(t, f.dir, "symbolic-ref", "HEAD", "refs/heads/"+Branch)
		}
	} else {
		f.dir = EmptyBare(t)
	}
	Run(t, f.dir, "config", "uploadpack.allowFilter", "true")
	f.env = helperEnv(t)
	if out, err := exec.Command("git", "--exec-path").Output(); err == nil {
		backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
		if _, err := os.Stat(backend); err == nil {
			f.backend = backend
		}
	}
	f.id = strconv.FormatInt(fakeRepoIDs.Add(1), 10)
	f.nodeID = "R_fake_" + f.id
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// APIURL is the base of the REST and GraphQL APIs.
func (f *FakeGitHub) APIURL() string { return f.srv.URL }

// Close stops the host early, so every later request finds it down.
func (f *FakeGitHub) Close() { f.srv.Close() }

// GitURL is the base of git's HTTPS URLs.
func (f *FakeGitHub) GitURL() string { return f.srv.URL }

// fakeRepoIDs numbers the repositories of every fake, so that no two share an id.
var fakeRepoIDs atomic.Int64

// Owner names the repository's owner.
func (f *FakeGitHub) Owner() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.owner
}

// Repo names the repository.
func (f *FakeGitHub) Repo() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.repo
}

// ID is the repository's numeric id, as a string.
func (f *FakeGitHub) ID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.id
}

// SetID gives the repository another id, as when another repository takes its
// address.
func (f *FakeGitHub) SetID(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.id = id
}

// Move renames or transfers the repository to owner/repo. It keeps its id and
// node id, and its former address still answers, as GitHub's does.
func (f *FakeGitHub) Move(owner, repo string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.formerly = append(f.formerly, [2]string{f.owner, f.repo})
	f.owner, f.repo = owner, repo
}

// Token is the credential the fake accepts.
func (f *FakeGitHub) Token() string { return f.token }

// Dir is the bare repository behind the fake, for a test to inspect.
func (f *FakeGitHub) Dir() string { return f.dir }

// Env is a githost.Env that holds the fake's token and the process's git.
func (f *FakeGitHub) Env() githost.Env { return FakeGitHubEnv(f.token) }

// FakeGitHubEnv is a githost.Env with token as GITHUB_TOKEN, the process's
// git, and nothing else: no proxy, no helper.
func FakeGitHubEnv(token string) githost.Env {
	return githost.Env{Environ: []string{"GITHUB_TOKEN=" + token}, LookPath: exec.LookPath}
}

// Driver returns a GitHub driver over the fake, with trace.
func (f *FakeGitHub) Driver(trace githost.Trace) *githost.GitHub {
	f.t.Helper()
	g, err := githost.NewGitHub(context.Background(), f.Owner(), f.Repo(), githost.GitHubOptions{
		Env: f.Env(), Trace: trace, APIURL: f.APIURL(), GitURL: f.GitURL(),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return g
}

// SetClock sets the host clock.
func (f *FakeGitHub) SetClock(now func() time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = now
}

// Inject queues a fault for the next GraphQL updateRefs that has none; each
// takes one, in the order injected. An apply-only fault deliberately breaks
// GitHub's atomicity (F5), to test the read-back.
func (f *FakeGitHub) Inject(fault githost.Fault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = append(f.faults, fault)
}

// ReplyNext answers the next request whose method and path start with route,
// such as "POST /graphql", with reply, and does nothing else for it. Replies
// to one route are used in the order given.
func (f *FakeGitHub) ReplyNext(route string, reply Reply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, cannedReply{route, reply})
}

// Delay holds every request whose method and path start with route for d
// before handling it, until the client gives up.
func (f *FakeGitHub) Delay(route string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delays = append(f.delays, delay{route, d})
}

// ReturnDifferentCommitID makes the next n commit creates store the commit
// under another id than git computes for it, as GitHub may.
func (f *FakeGitHub) ReturnDifferentCommitID(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.differing = n
}

// CorruptNext makes the next n creates of kind, "blobs" or "trees", answer
// an id other than the stored object's, as a host that altered the content
// would.
func (f *FakeGitHub) CorruptNext(kind string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.corrupt == nil {
		f.corrupt = map[string]int{}
	}
	f.corrupt[kind] = n
}

// answerID is the id a create of kind answers for the object stored under id.
func (f *FakeGitHub) answerID(kind, id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.corrupt[kind] == 0 {
		return id
	}
	f.corrupt[kind]--
	if strings.HasSuffix(id, "0") {
		return id[:len(id)-1] + "1"
	}
	return id[:len(id)-1] + "0"
}

// PageSize splits ref and rule listings into pages of n, with a Link header; zero
// answers in one page.
func (f *FakeGitHub) PageSize(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pageSize = n
}

// Hide makes the repository one the token cannot see: 404 for everything.
func (f *FakeGitHub) Hide() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hidden = true
}

// Requests returns every request received, as "METHOD /path", in order.
func (f *FakeGitHub) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

// Count returns how many requests start with route.
func (f *FakeGitHub) Count(route string) int {
	n := 0
	for _, r := range f.Requests() {
		if strings.HasPrefix(r, route) {
			n++
		}
	}
	return n
}

// RepoPath is the path of the repository's REST resource.
func (f *FakeGitHub) RepoPath(parts ...string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return restPath(f.owner, f.repo, parts...)
}

func restPath(owner, repo string, parts ...string) string {
	return strings.Join(append([]string{"/repos", owner, repo}, parts...), "/")
}

// GitPath is the path of the repository's git URL.
func (f *FakeGitHub) GitPath() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return gitPath(f.owner, f.repo)
}

func gitPath(owner, repo string) string { return "/" + owner + "/" + repo + ".git" }

// IDPath is the path that GitHub redirects a former address's REST requests to.
func (f *FakeGitHub) IDPath() string { return "/repositories/" + f.ID() }

// NodeID is the repository's GraphQL node id, which no other fake has and a
// move keeps, so that a proxy in front of several fakes can route a mutation by
// it.
func (f *FakeGitHub) NodeID() string { return f.nodeID }

func (f *FakeGitHub) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now()
}

// failf reports a defect of the fake or a forbidden call, which fails the
// test, and answers 500.
func (f *FakeGitHub) failf(w http.ResponseWriter, format string, args ...any) {
	f.t.Errorf("fake GitHub: "+format, args...)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"message": fmt.Sprintf(format, args...)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

func (f *FakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	route := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.log = append(f.log, route)
	var wait time.Duration
	for _, d := range f.delays {
		if strings.HasPrefix(route, d.route) {
			wait = d.d
		}
	}
	var canned *Reply
	for i, c := range f.replies {
		if strings.HasPrefix(route, c.route) {
			canned = &c.reply
			f.replies = slices.Delete(f.replies, i, i+1)
			break
		}
	}
	hidden, now := f.hidden, f.now()
	rest, git := restPath(f.owner, f.repo), gitPath(f.owner, f.repo)
	idPath := "/repositories/" + f.id
	var former, formerGit []string
	for _, a := range f.formerly {
		former, formerGit = append(former, restPath(a[0], a[1])), append(formerGit, gitPath(a[0], a[1]))
	}
	f.mu.Unlock()

	w.Header().Set("Date", now.UTC().Format(http.TimeFormat))
	if wait > 0 {
		select {
		case <-time.After(wait):
		case <-r.Context().Done():
			return
		}
	}
	if canned != nil {
		for k, v := range canned.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(canned.Status)
		_, _ = io.WriteString(w, canned.Body)
		return
	}
	under := func(path, prefix string) bool { return path == prefix || strings.HasPrefix(path, prefix+"/") }
	switch {
	case strings.HasPrefix(r.URL.Path, git+"/"):
		f.serveGit(w, r, git, hidden)
	case r.URL.Path == "/graphql":
		f.serveGraphQL(w, r)
	case under(r.URL.Path, rest) || under(r.URL.Path, idPath):
		if hidden {
			notFound(w)
			return
		}
		at := rest
		if under(r.URL.Path, idPath) {
			at = idPath
		}
		f.serveREST(w, r, strings.TrimPrefix(r.URL.Path, at))
	default:
		for i, p := range former {
			switch {
			case strings.HasPrefix(r.URL.Path, formerGit[i]+"/"):
				f.serveGit(w, r, formerGit[i], hidden)
				return
			case under(r.URL.Path, p) && !hidden:
				status := http.StatusMovedPermanently
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					status = http.StatusTemporaryRedirect
				}
				to := idPath + strings.TrimPrefix(r.URL.Path, p)
				if r.URL.RawQuery != "" {
					to += "?" + r.URL.RawQuery
				}
				http.Redirect(w, r, to, status)
				return
			}
		}
		notFound(w)
	}
}

func (f *FakeGitHub) authorised(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") == "Bearer "+f.token {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
	return false
}

// git runs git in the repository, in the isolated environment, with extra
// environment entries after it.
func (f *FakeGitHub) git(stdin []byte, extra []string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = f.dir
	cmd.Env = append(slices.Clone(f.env), extra...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

type fakeRef struct{ name, id string }

func (f *FakeGitHub) refs() ([]fakeRef, error) {
	out, err := f.git(nil, nil, "for-each-ref", "--sort=refname", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, err
	}
	var refs []fakeRef
	for line := range strings.Lines(string(out)) {
		id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		refs = append(refs, fakeRef{name, id})
	}
	return refs, nil
}

// empty reports whether the repository holds no ref: GitHub's empty
// repository, where the Git Data API answers 409.
func (f *FakeGitHub) empty() (bool, error) {
	refs, err := f.refs()
	return len(refs) == 0, err
}

// serveREST serves a request for rest, the part of the path after the
// repository's.
func (f *FakeGitHub) serveREST(w http.ResponseWriter, r *http.Request, rest string) {
	if !f.authorised(w, r) {
		return
	}
	switch {
	case rest == "" && r.Method == http.MethodGet:
		// The default branch is the one HEAD names, so a test renames it there.
		head, err := f.git(nil, nil, "symbolic-ref", "--short", "HEAD")
		if err != nil {
			f.failf(w, "read the default branch: %v", err)
			return
		}
		f.mu.Lock()
		id, _ := strconv.ParseInt(f.id, 10, 64)
		repo := map[string]any{
			"id": id, "node_id": f.nodeID, "name": f.repo, "owner": map[string]any{"login": f.owner},
			"default_branch": strings.TrimSpace(string(head)), "visibility": "private", "private": true,
			"full_name": f.owner + "/" + f.repo,
		}
		if p := f.rules.permissions; p != nil {
			repo["permissions"] = p
		}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, repo)
	case strings.HasPrefix(rest, "/branches/") && strings.HasSuffix(rest, "/protection") && r.Method == http.MethodGet:
		f.getProtection(w, strings.TrimSuffix(strings.TrimPrefix(rest, "/branches/"), "/protection"))
	case strings.HasPrefix(rest, "/rules/branches/") && r.Method == http.MethodGet:
		f.getBranchRules(w, r, strings.TrimPrefix(rest, "/rules/branches/"))
	case strings.HasPrefix(rest, "/rulesets/") && r.Method == http.MethodGet:
		f.getRuleset(w, strings.TrimPrefix(rest, "/rulesets/"))
	case strings.HasPrefix(rest, "/git/matching-refs/") && r.Method == http.MethodGet:
		f.matchingRefs(w, r, "refs/"+strings.TrimPrefix(rest, "/git/matching-refs/"))
	case strings.HasPrefix(rest, "/git/refs/") && (r.Method == http.MethodPatch || r.Method == http.MethodDelete):
		f.failf(w, "REST ref %s is unconditional (F4) and must never be used", r.Method)
	case strings.HasPrefix(rest, "/git/commits/") && r.Method == http.MethodGet:
		f.getCommit(w, strings.TrimPrefix(rest, "/git/commits/"))
	case rest == "/git/blobs" && r.Method == http.MethodPost:
		f.createBlob(w, r)
	case rest == "/git/trees" && r.Method == http.MethodPost:
		f.createTree(w, r)
	case rest == "/git/commits" && r.Method == http.MethodPost:
		f.createCommit(w, r)
	case strings.HasPrefix(rest, "/contents/") && r.Method == http.MethodGet:
		f.getContents(w, r, strings.TrimPrefix(rest, "/contents/"))
	default:
		f.failf(w, "unsupported request %s %s", r.Method, r.URL.Path)
	}
}

func (f *FakeGitHub) matchingRefs(w http.ResponseWriter, r *http.Request, prefix string) {
	refs, err := f.refs()
	if err != nil {
		f.failf(w, "%v", err)
		return
	}
	if len(refs) == 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"message": "Git Repository is empty."})
		return
	}
	type item struct {
		Ref    string            `json:"ref"`
		Object map[string]string `json:"object"`
	}
	all := []item{}
	for _, ref := range refs {
		if strings.HasPrefix(ref.name, prefix) {
			all = append(all, item{ref.name, map[string]string{"sha": ref.id, "type": "commit"}})
		}
	}
	writeJSON(w, http.StatusOK, paged(f, w, r, all))
}

// paged is the page of all that r asks for, with a Link header to the next.
func paged[T any](f *FakeGitHub, w http.ResponseWriter, r *http.Request, all []T) []T {
	f.mu.Lock()
	size := f.pageSize
	f.mu.Unlock()
	if size <= 0 {
		return all
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("page"))
	n = max(n, 1)
	lo := min((n-1)*size, len(all))
	hi := min(lo+size, len(all))
	if hi < len(all) {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(n+1))
		next := "http://" + r.Host + r.URL.EscapedPath() + "?" + q.Encode()
		w.Header().Set("Link", `<`+next+`>; rel="next"`)
	}
	return all[lo:hi]
}

type sigJSON struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Date  string `json:"date"`
}

func (f *FakeGitHub) getCommit(w http.ResponseWriter, id string) {
	raw, err := f.git(nil, nil, "cat-file", "commit", id)
	if err != nil {
		notFound(w)
		return
	}
	headers, message, _ := bytes.Cut(raw, []byte("\n\n"))
	// The API drops the message's trailing whitespace, whatever the commit holds.
	out := map[string]any{"sha": id, "message": strings.TrimRight(string(message), " \t\r\n"), "parents": []map[string]string{}}
	parents := []map[string]string{}
	for line := range strings.Lines(string(headers)) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		switch key {
		case "tree":
			out["tree"] = map[string]string{"sha": value}
		case "parent":
			parents = append(parents, map[string]string{"sha": value})
		case "author", "committer":
			sig, err := signatureOf(value)
			if err != nil {
				f.failf(w, "%v", err)
				return
			}
			out[key] = sig
		}
	}
	out["parents"] = parents
	writeJSON(w, http.StatusOK, out)
}

// signatureOf reads "Name <email> seconds +hhmm" as GitHub reports it: the
// date in UTC.
func signatureOf(s string) (sigJSON, error) {
	open, closing := strings.IndexByte(s, '<'), strings.LastIndexByte(s, '>')
	if open < 0 || closing < open {
		return sigJSON{}, fmt.Errorf("signature %q has no <email>", s)
	}
	fields := strings.Fields(s[closing+1:])
	if len(fields) != 2 {
		return sigJSON{}, fmt.Errorf("signature %q has no date", s)
	}
	secs, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return sigJSON{}, err
	}
	return sigJSON{
		Name:  strings.TrimSpace(s[:open]),
		Email: s[open+1 : closing],
		Date:  time.Unix(secs, 0).UTC().Format(time.RFC3339),
	}, nil
}

// objectWrite reports false, after answering, when an object write cannot
// proceed: the Git Data API answers 409 for an empty repository.
func (f *FakeGitHub) objectWrite(w http.ResponseWriter) bool {
	empty, err := f.empty()
	if err != nil {
		f.failf(w, "%v", err)
		return false
	}
	if empty {
		writeJSON(w, http.StatusConflict, map[string]string{"message": "Git Repository is empty."})
	}
	return !empty
}

func (f *FakeGitHub) createBlob(w http.ResponseWriter, r *http.Request) {
	if !f.objectWrite(w) {
		return
	}
	var in struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Problems parsing JSON"})
		return
	}
	data := []byte(in.Content)
	if in.Encoding == "base64" {
		var err error
		if data, err = base64.StdEncoding.DecodeString(in.Content); err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Invalid base64 content"})
			return
		}
	}
	out, err := f.git(data, nil, "hash-object", "-w", "--stdin")
	if err != nil {
		f.failf(w, "%v", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"sha": f.answerID("blobs", strings.TrimSpace(string(out)))})
}

func (f *FakeGitHub) createTree(w http.ResponseWriter, r *http.Request) {
	if !f.objectWrite(w) {
		return
	}
	var in struct {
		BaseTree string `json:"base_tree"`
		Tree     []struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			Type string `json:"type"`
			// SHA is null for a delete.
			SHA *string `json:"sha"`
		} `json:"tree"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Problems parsing JSON"})
		return
	}
	if len(in.Tree) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Invalid tree info"})
		return
	}
	reject := func(message string) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": message})
	}
	index, err := os.CreateTemp("", "fake-github-index-")
	if err != nil {
		f.failf(w, "%v", err)
		return
	}
	_ = index.Close()
	defer func() { _ = os.Remove(index.Name()) }()
	env := []string{"GIT_INDEX_FILE=" + index.Name()}
	read := []string{"read-tree", "--empty"}
	if in.BaseTree != "" {
		read = []string{"read-tree", in.BaseTree}
	}
	if _, err := f.git(nil, env, read...); err != nil {
		reject("base_tree is not a valid tree oid")
		return
	}
	// Deletes go first, so that a file can take the place of a directory.
	var deletes, writes bytes.Buffer
	for _, e := range in.Tree {
		if e.SHA == nil {
			fmt.Fprintf(&deletes, "0 %s\t%s\x00", strings.Repeat("0", 40), e.Path)
			continue
		}
		if e.Type != "commit" {
			if kind, err := f.git(nil, nil, "cat-file", "-t", *e.SHA); err != nil || strings.TrimSpace(string(kind)) != e.Type {
				reject("GitRPC::BadObjectState")
				return
			}
		}
		if e.Type == "tree" {
			f.failf(w, "a tree entry of type tree is not supported by the fake")
			return
		}
		fmt.Fprintf(&writes, "%s %s\t%s\x00", e.Mode, *e.SHA, e.Path)
	}
	if _, err := f.git(append(deletes.Bytes(), writes.Bytes()...), env, "update-index", "-z", "--add", "--replace", "--index-info"); err != nil {
		reject("GitRPC::BadObjectState")
		return
	}
	out, err := f.git(nil, env, "write-tree")
	if err != nil {
		reject("GitRPC::BadObjectState")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"sha": f.answerID("trees", strings.TrimSpace(string(out)))})
}

func (f *FakeGitHub) createCommit(w http.ResponseWriter, r *http.Request) {
	if !f.objectWrite(w) {
		return
	}
	var in struct {
		Message   string   `json:"message"`
		Tree      string   `json:"tree"`
		Parents   []string `json:"parents"`
		Author    *sigJSON `json:"author"`
		Committer *sigJSON `json:"committer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Author == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Problems parsing JSON"})
		return
	}
	now := f.clock()
	author, err := in.Author.at(now)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Invalid author date"})
		return
	}
	committer := author
	if in.Committer != nil {
		if committer, err = in.Committer.at(now); err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Invalid committer date"})
			return
		}
	}
	f.mu.Lock()
	differ := f.differing > 0
	if differ {
		f.differing--
	}
	f.mu.Unlock()
	if differ {
		committer.when = committer.when.Add(time.Second)
	}
	args := []string{"commit-tree", in.Tree}
	for _, p := range in.Parents {
		args = append(args, "-p", p)
	}
	out, err := f.git([]byte(in.Message), []string{
		"GIT_AUTHOR_NAME=" + author.name, "GIT_AUTHOR_EMAIL=" + author.email, "GIT_AUTHOR_DATE=" + gitDate(author.when),
		"GIT_COMMITTER_NAME=" + committer.name, "GIT_COMMITTER_EMAIL=" + committer.email, "GIT_COMMITTER_DATE=" + gitDate(committer.when),
	}, args...)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Invalid commit: " + err.Error()})
		return
	}
	f.getCommitWithStatus(w, strings.TrimSpace(string(out)), http.StatusCreated)
}

func (f *FakeGitHub) getCommitWithStatus(w http.ResponseWriter, id string, status int) {
	rec := httptest.NewRecorder()
	f.getCommit(rec, id)
	w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
	if rec.Code == http.StatusOK {
		w.WriteHeader(status)
	} else {
		w.WriteHeader(rec.Code)
	}
	_, _ = w.Write(rec.Body.Bytes())
}

type signature struct {
	name, email string
	when        time.Time
}

// at resolves a signature body: a missing date is now.
func (s sigJSON) at(now time.Time) (signature, error) {
	out := signature{name: s.Name, email: s.Email, when: now}
	if s.Date != "" {
		t, err := time.Parse(time.RFC3339, s.Date)
		if err != nil {
			return signature{}, err
		}
		out.when = t
	}
	return out, nil
}

func gitDate(t time.Time) string {
	return "@" + strconv.FormatInt(t.Unix(), 10) + " " + t.Format("-0700")
}

// symlinkMode is the tree entry mode of a symlink.
const symlinkMode = "120000"

// mode is the tree entry mode of the blob at path in ref, or "" when there is
// none.
func (f *FakeGitHub) mode(ref, path string) string {
	out, err := f.git(nil, nil, "--literal-pathspecs", "ls-tree", "-z", ref, "--", path)
	if err != nil {
		return ""
	}
	mode, rest, _ := strings.Cut(string(out), " ")
	if !strings.HasPrefix(rest, "blob ") {
		return ""
	}
	return mode
}

func (f *FakeGitHub) getContents(w http.ResponseWriter, r *http.Request, path string) {
	ref := r.URL.Query().Get("ref")
	spec := ref + ":" + path
	kind, err := f.git(nil, nil, "cat-file", "-t", spec)
	if err != nil {
		notFound(w)
		return
	}
	if strings.TrimSpace(string(kind)) != "blob" {
		writeJSON(w, http.StatusOK, []map[string]string{{"path": path, "type": "dir"}})
		return
	}
	data, err := f.git(nil, nil, "cat-file", "blob", spec)
	if err != nil {
		f.failf(w, "%v", err)
		return
	}
	if f.mode(ref, path) == symlinkMode {
		target := pathpkg.Join(pathpkg.Dir(path), string(data))
		if mode := f.mode(ref, target); pathpkg.IsAbs(string(data)) || mode == "" || mode == symlinkMode {
			f.failf(w, "%s links to %q, which is not a regular file in the repository: what GitHub answers is not measured", path, data)
			return
		}
		if data, err = f.git(nil, nil, "cat-file", "blob", ref+":"+target); err != nil {
			f.failf(w, "%v", err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/vnd.github.raw+json; charset=utf-8")
	_, _ = w.Write(data)
}

// graphQLRequest is a GraphQL request, its variables yet to be read.
type graphQLRequest struct {
	Query     string          `json:"query"`
	Variables json.RawMessage `json:"variables"`
}

// updateRefsVariables are the variables of the updateRefs mutation.
type updateRefsVariables struct {
	RepositoryID string `json:"rid"`
	Updates      []struct {
		Name      string `json:"name"`
		BeforeOid string `json:"beforeOid"`
		AfterOid  string `json:"afterOid"`
		Force     bool   `json:"force"`
	} `json:"u"`
}

// gqlErrors answers a GraphQL failure: HTTP 200 and a list of errors.
func gqlErrors(w http.ResponseWriter, errs ...map[string]any) {
	writeJSON(w, http.StatusOK, map[string]any{"errors": errs})
}

// somethingWentWrong is the untyped error of both a lost compare-and-swap
// and a server fault (F7).
func somethingWentWrong(w http.ResponseWriter) {
	gqlErrors(w, map[string]any{"message": "Something went wrong while executing your query. Please include `0000:0000:000000:000000:00000000` when reporting this issue."})
}

func (f *FakeGitHub) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	if !f.authorised(w, r) {
		return
	}
	var req graphQLRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Problems parsing JSON"})
		return
	}
	if strings.HasPrefix(req.Query, "query") && strings.Contains(req.Query, "refUpdateRule{") {
		f.mu.Lock()
		hidden := f.hidden
		f.mu.Unlock()
		f.refUpdateRule(w, req.Variables, hidden)
		return
	}
	if !strings.Contains(req.Query, "mutation") || !strings.Contains(req.Query, "updateRefs(") {
		f.failf(w, "GraphQL reads of refs are unsupported (F3): %q", req.Query)
		return
	}
	var vars updateRefsVariables
	if err := json.Unmarshal(req.Variables, &vars); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Problems parsing JSON"})
		return
	}
	f.mu.Lock()
	hidden := f.hidden
	var fault githost.Fault
	if len(f.faults) > 0 {
		fault, f.faults = f.faults[0], f.faults[1:]
	}
	f.mu.Unlock()
	if hidden || vars.RepositoryID != f.NodeID() {
		gqlErrors(w, map[string]any{"type": "NOT_FOUND", "message": "Could not resolve to a Repository."})
		return
	}
	switch fault.Kind() {
	case githost.FaultRateLimit:
		w.Header().Set("Retry-After", strconv.Itoa(int((fault.RetryAfter()+time.Second-1)/time.Second)))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"message": "Too Many Requests"})
		return
	case githost.FaultRefuse:
		f.refuse(w, fault.Err())
		return
	case githost.FaultDropBeforeApply, githost.FaultDropAfterApply, githost.FaultApplyOnly:
		// Acted on once the update is checked.
	}
	type update struct{ name, before, after string }
	updates := make([]update, len(vars.Updates))
	for i, u := range vars.Updates {
		updates[i] = update{u.Name, u.BeforeOid, u.AfterOid}
	}
	for _, u := range updates {
		if err := validRefName(u.name); err != nil {
			gqlErrors(w, map[string]any{"type": "UNPROCESSABLE", "message": "Could not coerce value \"" + u.name + "\" to GitRefname"})
			return
		}
		if !isZero(u.after) {
			if _, err := f.git(nil, nil, "cat-file", "-e", u.after); err != nil {
				gqlErrors(w, map[string]any{"type": "UNPROCESSABLE", "path": []string{"updateRefs"}, "message": "twirp error not_found: missing"})
				return
			}
		}
	}
	for _, u := range updates {
		branch, ok := strings.CutPrefix(u.name, "refs/heads/")
		if !ok {
			continue
		}
		reason, err := f.pushRefusal(branch, !isZero(u.before) && !isZero(u.after))
		if err != nil {
			f.failf(w, "%v", err)
			return
		}
		if reason != "" {
			refusePush(w, u.name, reason)
			return
		}
	}
	current, err := f.refs()
	if err != nil {
		f.failf(w, "%v", err)
		return
	}
	value := func(name string) string {
		for _, c := range current {
			if c.name == name {
				return c.id
			}
		}
		return ""
	}
	matches := true
	for _, u := range updates {
		want := u.before
		if isZero(want) {
			want = ""
		}
		matches = matches && value(u.name) == want
	}
	apply := func(only []string) error {
		var script strings.Builder
		script.WriteString("start\n")
		for _, u := range updates {
			if only != nil && !slices.Contains(only, u.name) {
				continue
			}
			switch {
			case isZero(u.before):
				fmt.Fprintf(&script, "create %s %s\n", u.name, u.after)
			case isZero(u.after):
				fmt.Fprintf(&script, "delete %s %s\n", u.name, u.before)
			default:
				fmt.Fprintf(&script, "update %s %s %s\n", u.name, u.after, u.before)
			}
		}
		script.WriteString("prepare\ncommit\n")
		_, err := f.git([]byte(script.String()), nil, "update-ref", "--stdin")
		return err
	}
	drop := func() {
		hj, ok := w.(http.Hijacker)
		if !ok {
			f.failf(w, "cannot drop the connection")
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	switch fault.Kind() {
	case githost.FaultDropBeforeApply:
		drop()
		return
	case githost.FaultDropAfterApply:
		if matches {
			if err := apply(nil); err != nil {
				f.failf(w, "%v", err)
				return
			}
		}
		drop()
		return
	case githost.FaultApplyOnly:
		if matches {
			if err := apply(fault.Refs()); err != nil {
				f.failf(w, "%v", err)
				return
			}
		}
		drop()
		return
	case githost.FaultRefuse, githost.FaultRateLimit:
		// Answered above.
	}
	if !matches {
		somethingWentWrong(w)
		return
	}
	if err := apply(nil); err != nil {
		f.failf(w, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": map[string]any{"clientMutationId": nil}}})
}

func isZero(id string) bool { return strings.Trim(id, "0") == "" }

func validRefName(name string) error {
	if !strings.HasPrefix(name, "refs/") || strings.Contains(name, "..") || strings.ContainsAny(name, " ~^:?*[\\") {
		return errors.New("bad ref name")
	}
	return nil
}

// refuse answers a fault that refuses the update with the GitHub reply that
// matches the error's code.
func (f *FakeGitHub) refuse(w http.ResponseWriter, err error) {
	coded, ok := errors.AsType[interface {
		error
		Code() string
	}](err)
	if !ok {
		f.failf(w, "a refusal fault needs a coded error, got %v", err)
		return
	}
	switch coded.Code() {
	case "PERMISSION_DENIED":
		gqlErrors(w, map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible by personal access token"})
	case "AUTH_EXPIRED":
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
	case "NOT_FOUND":
		gqlErrors(w, map[string]any{"type": "NOT_FOUND", "message": "Could not resolve to a Repository."})
	case "UPSTREAM_REJECTED", "BAD_REQUEST":
		gqlErrors(w, map[string]any{"type": "UNPROCESSABLE", "message": err.Error()})
	default:
		f.failf(w, "the fake has no GitHub reply for code %s", coded.Code())
	}
}

// serveGit serves the repository over smart HTTP through git http-backend, at
// root, the git path of one of its addresses.
func (f *FakeGitHub) serveGit(w http.ResponseWriter, r *http.Request, root string, hidden bool) {
	if hidden {
		notFound(w)
		return
	}
	user, pass, ok := r.BasicAuth()
	if !ok || user != "x-access-token" || pass != f.token {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "Authentication failed", http.StatusUnauthorized)
		return
	}
	if f.backend == "" {
		f.failf(w, "git http-backend is not installed")
		return
	}
	// git sends a request over http.postBuffer in chunks, which net/http/cgi refuses.
	if r.ContentLength < 0 {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	}
	h := &cgi.Handler{
		Path: f.backend,
		Root: root,
		Dir:  f.dir,
		Env: []string{
			"GIT_PROJECT_ROOT=" + f.dir,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=" + user,
			"GIT_CONFIG_GLOBAL=" + os.DevNull,
			"GIT_CONFIG_NOSYSTEM=1",
		},
		InheritEnv: []string{"PATH"},
		Stderr:     io.Discard,
	}
	h.ServeHTTP(w, r)
}
