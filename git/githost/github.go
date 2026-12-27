package githost

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
)

// Defaults of the GitHub driver's base URLs.
const (
	DefaultGitHubAPIURL = "https://api.github.com"
	DefaultGitHubGitURL = "https://github.com"
)

const (
	// uploadBytesPerSecond is the body an object upload may add to its
	// timeout, one second for each.
	uploadBytesPerSecond = 256 << 10
	// maxReplyBody caps a response the driver reads into memory.
	maxReplyBody = 128 << 20
	// maxDateAge is how long the Date of a response stays the host's clock
	// reading before Clock asks again. A caller reads a lock and then the
	// clock, so the Date in hand is that of the read it just made.
	maxDateAge = 2 * time.Second
	// emptyTreeID is the empty tree, which GitHub accepts a commit on
	// without the tree being created.
	emptyTreeID = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	apiVersion  = "2022-11-28"
	// listPageSize is the page size asked of a listing.
	listPageSize = 100
	// maxListPages bounds a listing that never ends.
	maxListPages = 1000
	// maxConcurrentRefReads bounds the requests of one ReadRefs: GitHub
	// limits a burst of concurrent requests.
	maxConcurrentRefReads = 8
)

var gitHubName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidateGitHubName reports whether name can be a GitHub owner or repository
// name. GitHub compares both without case.
func ValidateGitHubName(name string) error {
	if !gitHubName.MatchString(name) || name == "." || name == ".." {
		return fmt.Errorf("githost: %q is not a GitHub owner or repository name", name)
	}
	return nil
}

// GitHub is a repository on GitHub, reached through its REST and GraphQL
// APIs: REST for objects and ref reads, GraphQL updateRefs for atomic
// compare-and-swap ref updates, and git for clones, fetches, and the first
// push to an empty repository. It never uses REST ref PATCH or DELETE, which
// do not check the current value, or GraphQL to read a ref's value, as it cannot
// see refs outside refs/heads and refs/tags.
type GitHub struct {
	owner, repo string
	api, gitURL string
	token       string
	client      *http.Client
	trace       Trace
	// local reads the repository a Send comes from, with no credential;
	// remote pushes, clones, and fetches.
	local, remote  *gitcli.Git
	requestTimeout time.Duration

	mu     sync.Mutex
	nodeID string
	// date is the last Date header, taken at received on the local clock.
	date     time.Time
	received time.Time
	// held is what the host has confirmed it holds: each blob and tree id to
	// itself, and each sent commit's id to the one the host holds it under. A
	// retried or repeated send skips those, so it goes on from where a rate
	// limit or a dropped reply stopped it.
	held map[string]string
}

// GitHubOptions configures a GitHub driver.
type GitHubOptions struct {
	// Env is the process state: the token, the proxy, and the CA bundle.
	// The zero Env has no token, and NewGitHub fails with UNAUTHENTICATED.
	Env   Env
	Trace Trace
	// APIURL is the REST and GraphQL base, without a trailing slash. Empty
	// is DefaultGitHubAPIURL. Only a test host sets it.
	APIURL string
	// GitURL is the base of git's HTTPS URLs. Empty is DefaultGitHubGitURL.
	// Only a test host sets it.
	GitURL string
}

// URLs returns each URL that a driver over the repository owner/repo sends
// requests to: git's remote, the repository's REST resource, and the GraphQL
// endpoint. It reaches no host and reads no token.
func (o GitHubOptions) URLs(owner, repo string) ([]string, error) {
	api, gitURL, err := o.bases(owner, repo)
	if err != nil {
		return nil, err
	}
	return []string{gitHubRemote(gitURL, owner, repo), api + gitHubRepoPath(owner, repo), api + graphQLPath}, nil
}

// bases checks the repository's names and returns the API and git base URLs.
func (o GitHubOptions) bases(owner, repo string) (api, gitURL string, err error) {
	for _, n := range []string{owner, repo} {
		if err := ValidateGitHubName(n); err != nil {
			return "", "", err
		}
	}
	if api, err = baseURL(o.APIURL, DefaultGitHubAPIURL); err != nil {
		return "", "", err
	}
	if gitURL, err = baseURL(o.GitURL, DefaultGitHubGitURL); err != nil {
		return "", "", err
	}
	return api, gitURL, nil
}

// graphQLPath is the GraphQL endpoint below the API base.
const graphQLPath = "/graphql"

// NewGitHub returns a driver over the repository owner/repo. It resolves the
// token, which is UNAUTHENTICATED when there is none, before any request.
// It reaches no host.
func NewGitHub(ctx context.Context, owner, repo string, opts GitHubOptions) (*GitHub, error) {
	api, gitURL, err := opts.bases(owner, repo)
	if err != nil {
		return nil, err
	}
	token, err := opts.Env.GitHubToken(ctx)
	if err != nil {
		return nil, err
	}
	client, err := opts.Env.HTTPClient()
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = checkRedirect
	local, err := gitcli.New(gitcli.Options{Env: opts.Env.GitEnv(), Trace: opts.Trace.Git()})
	if err != nil {
		return nil, err
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	remote, err := gitcli.New(gitcli.Options{
		Env:     opts.Env.GitEnv(),
		Network: opts.Env.GitNetwork(),
		Config: []gitcli.ConfigEntry{
			{Key: "http." + gitURL + "/.extraHeader", Value: "Authorization: Basic " + basic},
		},
		Trace: opts.Trace.Git(),
	})
	if err != nil {
		return nil, err
	}
	return &GitHub{
		owner: owner, repo: repo, api: api, gitURL: gitURL,
		token: token, client: client, trace: opts.Trace,
		local: local, remote: remote, requestTimeout: RequestTimeout,
	}, nil
}

// maxRedirects is net/http's own limit, which a CheckRedirect replaces.
const maxRedirects = 10

// checkRedirect refuses a redirect that would change the method: a 301, 302,
// or 303 turns a POST into a GET with no body, whose reply would then be read
// as the reply to the write. The refusal is final, since the write never ran
// and a retry meets the same redirect. A redirect that keeps the method, as
// 307 and 308 do, is followed.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if first := via[0].Method; req.Method != first {
		return &RefusedError{Err: fault.CodeUpstreamRejected.New(
			fmt.Sprintf("GitHub redirected a %s to %s, where it would arrive as a %s, so it was not followed", first, req.URL.Redacted(), req.Method),
			"Check whether the repository was renamed or transferred, and use its current owner and name")}
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

func baseURL(raw, def string) (string, error) {
	if raw == "" {
		raw = def
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("githost: %q is not an http or https base URL", raw)
	}
	return strings.TrimSuffix(raw, "/"), nil
}

// repoPath is the REST path of the repository's resource.
func (g *GitHub) repoPath(parts ...string) string {
	return gitHubRepoPath(g.owner, g.repo, parts...)
}

func gitHubRepoPath(owner, repo string, parts ...string) string {
	return strings.Join(append([]string{"/repos", owner, repo}, parts...), "/")
}

// refPath is the escaped path of a ref name below prefix, such as
// "heads/main", which refs/heads/main becomes.
func refPath(name string) string {
	segs := strings.Split(strings.TrimPrefix(name, "refs/"), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// uploadBudget is the timeout of an object upload with a body of n bytes:
// RequestTimeout, and a second for each whole 256 KiB.
func (g *GitHub) uploadBudget(n int) time.Duration {
	return g.requestTimeout + time.Duration(n/uploadBytesPerSecond)*time.Second
}

// do makes one request, bounded by budget and by ctx, and traces it. A
// transport failure is an error; any HTTP status is a reply.
func (g *GitHub) do(ctx context.Context, method, path string, body []byte, budget time.Duration, accept string) (apiReply, error) {
	var open func() io.Reader
	if body != nil {
		open = func() io.Reader { return bytes.NewReader(body) }
	}
	return g.doStream(ctx, method, path, open, len(body), budget, accept)
}

// doStream is do with a body read as it is sent, size bytes long. body opens a
// new reader of the same bytes each time, as following a redirect sends them
// again; nil is no body.
func (g *GitHub) doStream(ctx context.Context, method, path string, body func() io.Reader, size int, budget time.Duration, accept string) (apiReply, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	start := time.Now()
	reply, err := g.send(ctx, method, g.api+path, body, size, accept)
	route, _, _ := strings.Cut(path, "?")
	g.trace.emit(Event{Name: "github " + method + " " + route, Start: start, Duration: time.Since(start), Status: reply.status})
	return reply, err
}

func (g *GitHub) send(ctx context.Context, method, target string, body func() io.Reader, size int, accept string) (apiReply, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return apiReply{}, fmt.Errorf("github: build request: %w", err)
	}
	if body != nil {
		req.Body = io.NopCloser(body())
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(body()), nil }
		req.ContentLength = int64(size)
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "p3bot-x-githost")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		// A *url.Error holds the URL and no header, so no token.
		return apiReply{}, fmt.Errorf("github: %s %s: %w", method, strings.TrimPrefix(target, g.api), err)
	}
	defer func() { _ = resp.Body.Close() }()
	received := time.Now()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBody+1))
	if err != nil {
		return apiReply{}, fmt.Errorf("github: read the reply to %s %s: %w", method, strings.TrimPrefix(target, g.api), err)
	}
	if len(data) > maxReplyBody {
		return apiReply{}, fmt.Errorf("github: the reply to %s %s is over %d MiB", method, strings.TrimPrefix(target, g.api), maxReplyBody>>20)
	}
	if t, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		g.noteDate(t, received)
	}
	return apiReply{status: resp.StatusCode, header: resp.Header, body: data}, nil
}

// call makes a request that reads or writes no ref and classifies its reply.
// It returns the reply on a 2xx; any other failure is the driver's error.
func (g *GitHub) call(ctx context.Context, method, path string, body []byte, budget time.Duration, what string) (apiReply, error) {
	reply, err := g.do(ctx, method, path, body, budget, "")
	if err != nil {
		return apiReply{}, err
	}
	return reply, classify(reply, what, time.Now())
}

// postBlob uploads raw as a base64 blob. The body is encoded as it is sent,
// so the upload holds raw once, not three times.
func (g *GitHub) postBlob(ctx context.Context, raw []byte) (string, Usage, error) {
	const prefix, suffix = `{"encoding":"base64","content":"`, `"}`
	size := len(prefix) + base64.StdEncoding.EncodedLen(len(raw)) + len(suffix)
	body := func() io.Reader {
		return io.MultiReader(strings.NewReader(prefix), &base64Reader{src: raw}, strings.NewReader(suffix))
	}
	reply, err := g.doStream(ctx, http.MethodPost, g.repoPath("git", "blobs"), body, size, g.uploadBudget(size), "")
	if err == nil {
		err = classify(reply, "blobs create", time.Now())
	}
	return createdID("blobs", reply, err)
}

// base64Reader reads src as standard base64, encoding a chunk at a time.
type base64Reader struct {
	src []byte
	// buf is refilled for every chunk; unread is what of it is left.
	buf, unread []byte
}

func (r *base64Reader) Read(p []byte) (int, error) {
	const chunk = 48 << 10 // a multiple of 3, so no chunk but the last pads
	if len(r.unread) == 0 {
		if len(r.src) == 0 {
			return 0, io.EOF
		}
		n := min(chunk, len(r.src))
		r.buf = base64.StdEncoding.AppendEncode(r.buf[:0], r.src[:n])
		r.unread, r.src = r.buf, r.src[n:]
	}
	n := copy(p, r.unread)
	r.unread = r.unread[n:]
	return n, nil
}

// usageOf is the usage of one write request that ended in err: a refused or
// rate-limited request is no write.
func usageOf(err error) Usage { return Usage{Requests: 1, Writes: writes(err)} }

// repoReply is the part of GET /repos/{owner}/{repo} the driver reads.
type repoReply struct {
	ID     int64  `json:"id"`
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	Owner  struct {
		Login string `json:"login"`
	} `json:"owner"`
	DefaultBranch string `json:"default_branch"`
	Visibility    string `json:"visibility"`
	Private       bool   `json:"private"`
	// Permissions is what the token's user can do, when GitHub says.
	Permissions struct {
		Admin bool `json:"admin"`
	} `json:"permissions"`
}

func (g *GitHub) fetchRepo(ctx context.Context) (repoReply, error) {
	reply, err := g.call(ctx, http.MethodGet, g.repoPath(), nil, g.requestTimeout, "repository read")
	if err != nil {
		return repoReply{}, err
	}
	var r repoReply
	if err := json.Unmarshal(reply.body, &r); err != nil || r.ID <= 0 || r.NodeID == "" || r.DefaultBranch == "" ||
		r.Owner.Login == "" || r.Name == "" {
		return repoReply{}, fmt.Errorf("github: the repository reply is not a repository: %w", errors.Join(err, errors.New(reply.message())))
	}
	g.mu.Lock()
	g.nodeID = r.NodeID
	g.mu.Unlock()
	return r, nil
}

// RepoInfo implements Driver.
func (g *GitHub) RepoInfo(ctx context.Context) (RepoInfo, error) {
	r, err := g.fetchRepo(ctx)
	if err != nil {
		return RepoInfo{}, err
	}
	// The owner and name come from the reply, never from the URL, which is the
	// one asked for when GitHub followed a rename to the repository.
	info := RepoInfo{ID: strconv.FormatInt(r.ID, 10), Owner: r.Owner.Login, Name: r.Name, DefaultBranch: r.DefaultBranch}
	// A known visibility string wins, then the private flag, which covers a
	// reply that omits the string. Anything else is public, so a caller warns
	// of exposure rather than hiding it. It is not an error: the default
	// branch in this reply is still good.
	switch {
	case r.Visibility == "public":
		info.Visibility = VisibilityPublic
	case r.Visibility == "internal":
		info.Visibility = VisibilityInternal
	case r.Visibility == "private" || r.Private:
		info.Visibility = VisibilityPrivate
	default:
		info.Visibility = VisibilityPublic
	}
	return info, nil
}

// Clock implements Driver: the Date of the last response, as the host sent
// it, when that is recent; else a repository read, whose response carries
// one. A Date is whole seconds, and is never extrapolated, so a clock reading
// is never ahead of the host's.
func (g *GitHub) Clock(ctx context.Context) (time.Time, error) {
	if t, ok := g.dateInHand(); ok {
		return t, nil
	}
	if _, err := g.fetchRepo(ctx); err != nil {
		return time.Time{}, err
	}
	if t, ok := g.dateInHand(); ok {
		return t, nil
	}
	return time.Time{}, errors.New("github: the response carries no Date header")
}

func (g *GitHub) dateInHand() (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.date.IsZero() {
		return time.Time{}, false
	}
	if time.Since(g.received) > maxDateAge {
		return time.Time{}, false
	}
	return g.date, true
}

// noteDate keeps the Date of a response. Concurrent responses arrive in any
// order, so an earlier Date does not replace a later one, unless that one is
// too old to be read: a host clock set back is then followed.
func (g *GitHub) noteDate(date, received time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !date.Before(g.date) || received.Sub(g.received) > maxDateAge {
		g.date, g.received = date, received
	}
}

// repoID returns the repository's GraphQL node id, read once.
func (g *GitHub) repoID(ctx context.Context) (string, Usage, error) {
	g.mu.Lock()
	id := g.nodeID
	g.mu.Unlock()
	if id != "" {
		return id, Usage{}, nil
	}
	r, err := g.fetchRepo(ctx)
	return r.NodeID, Usage{Requests: 1}, err
}

// matching reads every ref whose name starts with prefix, which is a full
// ref name or the start of one. The host matches by string prefix and pages
// its answer. matching-refs answers 200 and an empty list for an absent ref,
// and 404 for a repository the token cannot see.
//
// A 409 is an empty repository only on the first page, and only when its
// message says empty. A later page follows a list the host has shown, so a 409
// there leaves that list incomplete, whatever it says. GitHub's wording is not
// measured: were it to lack the word, reading an empty repository would fail
// with an error naming the 409, not pass as a repository with no refs.
func (g *GitHub) matching(ctx context.Context, prefix string) ([]Ref, int, error) {
	path := g.repoPath("git", "matching-refs", refPath(prefix)) + fmt.Sprintf("?per_page=%d", listPageSize)
	list := "the ref list under " + prefix
	var refs []Ref
	pages, err := g.eachPage(ctx, path, list, func(n int, reply apiReply) error {
		if reply.status == http.StatusConflict {
			if n > 1 {
				return fmt.Errorf("github: %s is incomplete: page %d: HTTP %d: %s", list, n, reply.status, reply.message())
			}
			if containsFold(reply.message(), "empty") {
				return nil
			}
		}
		if err := classify(reply, "ref read", time.Now()); err != nil {
			return err
		}
		var page []struct {
			Ref    string `json:"ref"`
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if err := json.Unmarshal(reply.body, &page); err != nil {
			return fmt.Errorf("github: the ref list is not a list of refs: %w", err)
		}
		for _, r := range page {
			if strings.HasPrefix(r.Ref, prefix) {
				refs = append(refs, Ref{Name: r.Ref, ID: r.Object.SHA})
			}
		}
		return nil
	})
	if err != nil {
		return nil, pages, err
	}
	return refs, pages, nil
}

// eachPage reads the listing at path page by page, giving read each reply,
// whatever its status, with its number from 1. It returns the requests it
// made. list names the listing in an error.
func (g *GitHub) eachPage(ctx context.Context, path, list string, read func(n int, reply apiReply) error) (int, error) {
	for n := 1; ; n++ {
		reply, err := g.do(ctx, http.MethodGet, path, nil, g.requestTimeout, "")
		if err != nil {
			return n, err
		}
		if err := read(n, reply); err != nil {
			return n, err
		}
		next, err := g.nextPage(reply.header.Get("Link"))
		if err != nil {
			return n, fmt.Errorf("github: %s is incomplete: %w", list, err)
		}
		if next == "" {
			return n, nil
		}
		if n >= maxListPages {
			return n, fmt.Errorf("github: %s has more than %d pages", list, maxListPages)
		}
		path = next
	}
}

// nextPage returns the path and query of a Link header's next page, or "" when
// it names none. A next page that is not under the API's base URL is an error:
// following it would send the token elsewhere, and stopping there would pass
// off part of a list as all of it.
func (g *GitHub) nextPage(link string) (string, error) {
	for part := range strings.SplitSeq(link, ",") {
		target, params, _ := strings.Cut(part, ";")
		if !strings.Contains(params, `rel="next"`) {
			continue
		}
		target = strings.Trim(strings.TrimSpace(target), "<>")
		rest, ok := strings.CutPrefix(target, g.api)
		if !ok || !strings.HasPrefix(rest, "/") {
			where := "an unreadable address"
			if u, err := url.Parse(target); err == nil && u.Host != "" {
				where = u.Scheme + "://" + u.Host
			}
			return "", fmt.Errorf("its next page is at %s, not under %s, so it was not followed", where, g.api)
		}
		return rest, nil
	}
	return "", nil
}

// ReadRefs implements Driver, reading the names concurrently.
func (g *GitHub) ReadRefs(ctx context.Context, names []string) (map[string]RefValue, Usage, error) {
	type result struct {
		value    RefValue
		requests int
		err      error
	}
	results := make([]result, len(names))
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxConcurrentRefReads)
	for i, name := range names {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			refs, requests, err := g.matching(ctx, name)
			value := Absent()
			for _, r := range refs {
				if r.Name == name {
					value = At(r.ID)
				}
			}
			results[i] = result{value, requests, err}
		})
	}
	wg.Wait()
	var usage Usage
	got := make(map[string]RefValue, len(names))
	var errs []error
	for i, r := range results {
		usage.Requests += r.requests
		got[names[i]] = r.value
		if r.err != nil {
			errs = append(errs, r.err)
		}
	}
	if err := firstDriverError(errs); err != nil {
		return nil, usage, err
	}
	return got, usage, nil
}

// firstDriverError picks the error that decides a call that made several
// requests: a rate limit, whose wait the caller needs, then a refusal, then
// any other.
func firstDriverError(errs []error) error {
	for _, pick := range []func(error) bool{
		func(e error) bool { _, ok := errors.AsType[*RateLimitedError](e); return ok },
		func(e error) bool { _, ok := errors.AsType[*RefusedError](e); return ok },
		func(error) bool { return true },
	} {
		if i := slices.IndexFunc(errs, pick); i >= 0 {
			return errs[i]
		}
	}
	return nil
}

// ListRefs implements Driver.
func (g *GitHub) ListRefs(ctx context.Context, prefix string) ([]Ref, error) {
	refs, _, err := g.matching(ctx, strings.TrimSuffix(prefix, "/"))
	if err != nil {
		return nil, err
	}
	refs = slices.DeleteFunc(refs, func(r Ref) bool { return !strings.HasPrefix(r.Name, prefix) })
	slices.SortFunc(refs, func(a, b Ref) int { return strings.Compare(a.Name, b.Name) })
	return refs, nil
}

// commitReply is GET /git/commits/{sha}.
type commitReply struct {
	SHA  string `json:"sha"`
	Tree struct {
		SHA string `json:"sha"`
	} `json:"tree"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Author    signatureJSON `json:"author"`
	Committer signatureJSON `json:"committer"`
	Message   string        `json:"message"`
}

type signatureJSON struct {
	Name  string    `json:"name"`
	Email string    `json:"email"`
	Date  time.Time `json:"date"`
}

func (s signatureJSON) signature() Signature {
	return Signature{Name: s.Name, Email: s.Email, When: s.Date}
}

// ReadRefCommit implements Driver: one request finds the ref, one reads its
// commit.
func (g *GitHub) ReadRefCommit(ctx context.Context, name string) (Commit, bool, error) {
	refs, _, err := g.matching(ctx, name)
	if err != nil {
		return Commit{}, false, err
	}
	i := slices.IndexFunc(refs, func(r Ref) bool { return r.Name == name })
	if i < 0 {
		return Commit{}, false, nil
	}
	reply, err := g.call(ctx, http.MethodGet, g.repoPath("git", "commits", refs[i].ID), nil, g.requestTimeout, "commit read")
	if err != nil {
		return Commit{}, false, err
	}
	var c commitReply
	if err := json.Unmarshal(reply.body, &c); err != nil || c.SHA == "" {
		return Commit{}, false, fmt.Errorf("github: ref %s is at %s, which is not a commit", name, refs[i].ID)
	}
	out := Commit{
		ID: c.SHA, Tree: c.Tree.SHA, Message: c.Message,
		Author: c.Author.signature(), Committer: c.Committer.signature(),
	}
	for _, p := range c.Parents {
		out.Parents = append(out.Parents, p.SHA)
	}
	return out, true, nil
}

// ReadBlob implements Driver through the contents API, which serves a file
// raw in one request. A 404 is a commit or a path that does not exist, or a
// repository the token cannot see; a repository read tells them apart. GitHub
// follows a symlink to a file in the repository and serves that file, where
// git holds the link's text.
func (g *GitHub) ReadBlob(ctx context.Context, commit, path string) ([]byte, bool, error) {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	target := g.repoPath("contents", strings.Join(segs, "/")) + "?ref=" + url.QueryEscape(commit)
	reply, err := g.do(ctx, http.MethodGet, target, nil, g.requestTimeout, "application/vnd.github.raw+json")
	if err != nil {
		return nil, false, err
	}
	if reply.status == http.StatusNotFound {
		if _, err := g.fetchRepo(ctx); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	if err := classify(reply, "blob read", time.Now()); err != nil {
		return nil, false, err
	}
	if strings.HasPrefix(reply.header.Get("Content-Type"), "application/json") {
		return nil, false, fmt.Errorf("githost: %s at %s is not a file", path, commit)
	}
	return reply.body, true, nil
}

// signatureBody is a commit author or committer as the API takes it. A zero
// date is left out, so GitHub dates it.
func signatureBody(s Signature) map[string]string {
	m := map[string]string{"name": s.Name, "email": s.Email}
	if !s.When.IsZero() {
		m["date"] = s.When.Format(time.RFC3339)
	}
	return m
}

// commitBody is the JSON body of POST /git/commits.
func commitBody(tree string, parents []string, message string, author Signature, committer *Signature) ([]byte, error) {
	if parents == nil {
		parents = []string{}
	}
	body := map[string]any{
		"message": message, "tree": tree, "parents": parents, "author": signatureBody(author),
	}
	if committer != nil {
		body["committer"] = signatureBody(*committer)
	}
	return json.Marshal(body)
}

// postObject creates one object and returns its id. A request is bounded by
// RequestTimeout plus its body's size budget.
func (g *GitHub) postObject(ctx context.Context, kind string, body []byte) (string, Usage, error) {
	reply, err := g.call(ctx, http.MethodPost, g.repoPath("git", kind), body, g.uploadBudget(len(body)), kind+" create")
	return createdID(kind, reply, err)
}

// createdID reads the id an object create answered, with the usage of the
// request that made it.
func createdID(kind string, reply apiReply, err error) (string, Usage, error) {
	usage := usageOf(err)
	if err != nil {
		return "", usage, err
	}
	var r struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(reply.body, &r); err != nil || validateID(r.SHA) != nil {
		return "", usage, fmt.Errorf("github: the %s create answered no object id: %s", kind, reply.message())
	}
	return r.SHA, usage, nil
}

// CreateCommit implements Driver. A blank tree is the empty tree, which
// GitHub takes a commit on without a tree create. A nil committer is left
// out, and so is a zero date, so GitHub dates the commit.
func (g *GitHub) CreateCommit(ctx context.Context, spec CommitSpec) (string, Usage, error) {
	tree := spec.Tree
	if tree == "" {
		tree = emptyTreeID
	}
	body, err := commitBody(tree, spec.Parents, spec.Message, spec.Author, spec.Committer)
	if err != nil {
		return "", Usage{}, err
	}
	return g.postObject(ctx, "commits", body)
}

// ProbeWrite implements Driver.
func (g *GitHub) ProbeWrite(ctx context.Context) (Usage, error) {
	body, err := json.Marshal(map[string]string{"content": probeContent(), "encoding": "utf-8"})
	if err != nil {
		return Usage{}, err
	}
	_, usage, err := g.postObject(ctx, "blobs", body)
	return usage, err
}

const zeroID = "0000000000000000000000000000000000000000"

// updateRefsQuery moves refs atomically, each from its expected value.
const updateRefsQuery = `mutation($rid:ID!,$u:[RefUpdate!]!){updateRefs(input:{repositoryId:$rid,refUpdates:$u}){clientMutationId}}`

// updateRefs applies every update or none through GraphQL updateRefs. The
// before value is the compare-and-swap; force lets a lock ref move to a
// commit that does not descend from it.
func (g *GitHub) updateRefs(ctx context.Context, updates []RefUpdate) (Usage, error) {
	rid, usage, err := g.repoID(ctx)
	if err != nil {
		return usage, notSent(err, false)
	}
	type refUpdate struct {
		Name      string `json:"name"`
		BeforeOid string `json:"beforeOid"`
		AfterOid  string `json:"afterOid"`
		Force     bool   `json:"force"`
	}
	oid := func(v RefValue) string {
		if v.IsAbsent() {
			return zeroID
		}
		return v.ID()
	}
	us := make([]refUpdate, len(updates))
	for i, u := range updates {
		us[i] = refUpdate{Name: u.Name, BeforeOid: oid(u.Old), AfterOid: oid(u.New), Force: true}
	}
	body, err := json.Marshal(map[string]any{
		"query": updateRefsQuery, "variables": map[string]any{"rid": rid, "u": us},
	})
	if err != nil {
		return usage, notSent(err, true)
	}
	reply, err := g.do(ctx, http.MethodPost, graphQLPath, body, g.requestTimeout, "")
	usage.Requests++
	if err == nil {
		err = classifyGraphQL(reply, "updateRefs", "GraphQL updateRefs", time.Now())
	}
	usage.Writes += writes(err)
	return usage, err
}

// Transact implements Driver. A Send uploads the objects the host lacks
// first, each returned id checked against the local one, then the ref update
// starts, under the same context.
//
// GitHub may store the commit under another id than the one sent; the
// updates whose new value is the sent id then move to the returned id, which
// Transact returns even when the ref update fails. A failure before the ref
// update is sent is a *NotSentError.
func (g *GitHub) Transact(ctx context.Context, tx Transaction) (string, Usage, error) {
	var usage Usage
	var written string
	updates := tx.Updates
	if tx.Send != nil {
		id, u, err := g.upload(ctx, *tx.Send, tx.Updates)
		usage.Requests += u.Requests
		usage.Writes += u.Writes
		if err != nil {
			return "", usage, notSent(err, false)
		}
		written = id
		updates = reconcile(updates, tx.Send.Commit, id)
	}
	u, err := g.updateRefs(ctx, updates)
	g.forgetIfRejected(err)
	usage.Requests += u.Requests
	usage.Writes += u.Writes
	return written, usage, err
}

// PushFirstContent implements Driver with git, as the Git Data API answers
// 409 for an empty repository. It is not bounded by RequestTimeout, as it
// may send a whole history.
func (g *GitHub) PushFirstContent(ctx context.Context, push FirstPush) (Usage, error) {
	_, err := g.remote.Run(ctx, gitcli.Command{
		Dir: push.From,
		Args: []string{
			"push", "--quiet", "--force-with-lease=" + push.Ref + ":" + push.Expected.ID(),
			g.remoteURL(), push.Commit + ":" + push.Ref,
		},
	})
	err = classifyGit(err, gitPush)
	return usageOf(err), err
}

func (g *GitHub) remoteURL() string { return gitHubRemote(g.gitURL, g.owner, g.repo) }

func gitHubRemote(gitURL, owner, repo string) string {
	return gitURL + "/" + owner + "/" + repo + ".git"
}

// Clone implements Driver.
func (g *GitHub) Clone(ctx context.Context, dir string) error {
	return classifyGit(cloneBlobless(ctx, g.remote, dir, g.remoteURL()), gitClone)
}

// FetchCommits implements Driver.
func (g *GitHub) FetchCommits(ctx context.Context, dir string, ids []string) error {
	return classifyGit(fetchCommits(ctx, g.remote, dir, ids), gitFetch)
}

// FetchObjects implements Driver.
func (g *GitHub) FetchObjects(ctx context.Context, dir string, ids []string) error {
	return classifyGit(fetchObjects(ctx, g.remote, dir, ids), gitFetch)
}
