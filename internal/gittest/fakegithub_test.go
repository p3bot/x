package gittest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/git/githost"
)

// recorder captures what a fake reports as a failed test, so a test can
// assert that a forbidden call is reported.
type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Errorf(format string, _ ...any) {
	r.errors = append(r.errors, strings.TrimSpace(format))
}

type client struct {
	t     *testing.T
	fake  *FakeGitHub
	token string
}

func (c client) do(method, path string, body any) (int, http.Header, []byte) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(c.t.Context(), method, c.fake.APIURL()+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data
}

func newClient(t *testing.T, opts FakeGitHubOptions) client {
	t.Helper()
	fake := NewFakeGitHub(t, opts)
	return client{t: t, fake: fake, token: fake.Token()}
}

func TestFakeGitHubRequiresTheToken(t *testing.T) {
	c := newClient(t, FakeGitHubOptions{Files: ContractFiles})
	c.token = "wrong"
	if status, _, _ := c.do("GET", c.fake.RepoPath(), nil); status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", status)
	}
}

func TestFakeGitHubDatesResponsesWithItsClock(t *testing.T) {
	now := time.Date(2026, 12, 12, 1, 2, 3, 0, time.UTC)
	c := newClient(t, FakeGitHubOptions{Files: ContractFiles, Now: func() time.Time { return now }})
	_, h, _ := c.do("GET", c.fake.RepoPath(), nil)
	if got := h.Get("Date"); got != "Sat, 12 Dec 2026 01:02:03 GMT" {
		t.Errorf("Date = %q", got)
	}
	c.fake.SetClock(func() time.Time { return now.Add(time.Hour) })
	_, h, _ = c.do("GET", c.fake.RepoPath(), nil)
	if got := h.Get("Date"); got != "Sat, 12 Dec 2026 02:02:03 GMT" {
		t.Errorf("Date after SetClock = %q", got)
	}
}

func TestFakeGitHubEmptyRepository(t *testing.T) {
	c := newClient(t, FakeGitHubOptions{})
	for name, req := range map[string]struct {
		method, path string
		body         any
	}{
		"a ref read":    {"GET", c.fake.RepoPath("git", "matching-refs", "heads", "main"), nil},
		"a blob create": {"POST", c.fake.RepoPath("git", "blobs"), map[string]string{"content": "x", "encoding": "utf-8"}},
		"a tree create": {"POST", c.fake.RepoPath("git", "trees"), map[string]any{"tree": []any{}}},
		"a commit":      {"POST", c.fake.RepoPath("git", "commits"), map[string]any{"message": "m", "tree": "4b825dc642cb6eb9a060e54bf8d69288fbee4904", "author": map[string]string{"name": "a", "email": "a@example.com"}}},
	} {
		if status, _, body := c.do(req.method, req.path, req.body); status != http.StatusConflict {
			t.Errorf("%s = %d %s, want 409", name, status, body)
		}
	}
}

func TestFakeGitHubObjects(t *testing.T) {
	c := newClient(t, FakeGitHubOptions{Files: ContractFiles})
	status, _, body := c.do("POST", c.fake.RepoPath("git", "trees"), map[string]any{"tree": []any{}})
	if status != http.StatusUnprocessableEntity {
		t.Errorf("an empty tree create = %d %s, want 422", status, body)
	}
	status, _, body = c.do("POST", c.fake.RepoPath("git", "blobs"), map[string]string{"content": "hello\n", "encoding": "utf-8"})
	var blob struct{ SHA string }
	if err := json.Unmarshal(body, &blob); err != nil || status != http.StatusCreated || blob.SHA != RunInput(t, c.fake.Dir(), "hello\n", "hash-object", "--stdin") {
		t.Errorf("blob create = %d %s; want git's id", status, body)
	}
	// A commit on the empty tree with no committer: GitHub dates it, and
	// takes the author as the committer.
	status, _, body = c.do("POST", c.fake.RepoPath("git", "commits"), map[string]any{
		"message": "lock\n", "tree": "4b825dc642cb6eb9a060e54bf8d69288fbee4904", "parents": []string{},
		"author": map[string]string{"name": "a", "email": "a@example.com"},
	})
	var commit struct {
		SHA       string
		Committer struct{ Name string }
	}
	if err := json.Unmarshal(body, &commit); err != nil || status != http.StatusCreated || commit.Committer.Name != "a" {
		t.Errorf("commit create = %d %s", status, body)
	}
	if got := Run(t, c.fake.Dir(), "rev-parse", commit.SHA+"^{tree}"); got != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		t.Errorf("tree = %s", got)
	}
}

func TestFakeGitHubGraphQLCompareAndSwap(t *testing.T) {
	c := newClient(t, FakeGitHubOptions{Files: ContractFiles})
	head := Run(t, c.fake.Dir(), "rev-parse", "refs/heads/main")
	zero := strings.Repeat("0", 40)
	mutate := func(updates ...map[string]any) (int, string) {
		status, _, body := c.do("POST", "/graphql", map[string]any{
			"query":     `mutation($rid:ID!,$u:[RefUpdate!]!){updateRefs(input:{repositoryId:$rid,refUpdates:$u}){clientMutationId}}`,
			"variables": map[string]any{"rid": c.fake.NodeID(), "u": updates},
		})
		return status, string(body)
	}
	create := map[string]any{"name": "refs/locks/doc", "beforeOid": zero, "afterOid": head, "force": true}
	if status, body := mutate(create); status != 200 || !strings.Contains(body, `"updateRefs"`) {
		t.Fatalf("create = %d %s", status, body)
	}
	// Creating it again is a lost compare-and-swap, and reads as an untyped
	// failure (F7).
	status, body := mutate(create)
	if status != 200 || !strings.Contains(body, "Something went wrong") || strings.Contains(body, `"type"`) {
		t.Errorf("create of an existing ref = %d %s; want the untyped failure", status, body)
	}
	if status, body := mutate(map[string]any{"name": "refs/locks/doc", "beforeOid": head, "afterOid": strings.Repeat("1", 40), "force": true}); status != 200 || !strings.Contains(body, "UNPROCESSABLE") {
		t.Errorf("update to a missing object = %d %s; want a typed refusal", status, body)
	}
	// All or none: one wrong old value changes the other ref too.
	status, body = mutate(
		map[string]any{"name": "refs/heads/other", "beforeOid": zero, "afterOid": head, "force": true},
		map[string]any{"name": "refs/locks/doc", "beforeOid": zero, "afterOid": head, "force": true},
	)
	if !strings.Contains(body, "Something went wrong") {
		t.Errorf("mixed update = %d %s", status, body)
	}
	if _, err := RunErr(t, c.fake.Dir(), "rev-parse", "--verify", "--quiet", "refs/heads/other"); err == nil {
		t.Error("a failed multi-ref update applied one ref")
	}
	if status, body := mutate(map[string]any{"name": "refs/locks/doc", "beforeOid": head, "afterOid": zero, "force": true}); status != 200 || !strings.Contains(body, `"updateRefs"`) {
		t.Errorf("delete = %d %s", status, body)
	}
}

func TestFakeGitHubFaults(t *testing.T) {
	cases := []struct {
		fault  githost.Fault
		status int
		body   string
	}{
		{githost.RateLimit(90 * time.Second), 429, ""},
		{githost.Refuse(permissionDenied{}), 200, "FORBIDDEN"},
	}
	for _, tc := range cases {
		c := newClient(t, FakeGitHubOptions{Files: ContractFiles})
		c.fake.Inject(tc.fault)
		status, h, body := c.do("POST", "/graphql", map[string]any{
			"query":     `mutation($rid:ID!,$u:[RefUpdate!]!){updateRefs(input:{repositoryId:$rid,refUpdates:$u}){clientMutationId}}`,
			"variables": map[string]any{"rid": c.fake.NodeID(), "u": []any{}},
		})
		if status != tc.status || !strings.Contains(string(body), tc.body) {
			t.Errorf("fault %v = %d %s", tc.fault.Kind(), status, body)
		}
		if tc.status == 429 && h.Get("Retry-After") != "90" {
			t.Errorf("Retry-After = %q, want 90", h.Get("Retry-After"))
		}
	}
}

type permissionDenied struct{}

func (permissionDenied) Error() string { return "denied" }
func (permissionDenied) Code() string  { return "PERMISSION_DENIED" }

func TestFakeGitHubFailsATestThatUsesWhatTheDriverNeverShould(t *testing.T) {
	rec := &recorder{TB: t}
	fake := NewFakeGitHub(rec, FakeGitHubOptions{Files: ContractFiles})
	c := client{t: t, fake: fake, token: fake.Token()}
	head := Run(t, fake.Dir(), "rev-parse", "refs/heads/main")
	for name, call := range map[string]func() int{
		"REST ref PATCH (F4)": func() int {
			s, _, _ := c.do("PATCH", fake.RepoPath("git", "refs", "heads", "main"), map[string]any{"sha": head})
			return s
		},
		"REST ref DELETE (F4)": func() int { s, _, _ := c.do("DELETE", fake.RepoPath("git", "refs", "heads", "main"), nil); return s },
		"a GraphQL read (F3)": func() int {
			s, _, _ := c.do("POST", "/graphql", map[string]any{"query": `query{repository(owner:"o",name:"r"){ref(qualifiedName:"refs/locks/x"){id}}}`})
			return s
		},
	} {
		before := len(rec.errors)
		if status := call(); status != http.StatusInternalServerError || len(rec.errors) != before+1 {
			t.Errorf("%s = %d with %d reports; want a 500 and one failure", name, status, len(rec.errors)-before)
		}
	}
	if got := Run(t, fake.Dir(), "rev-parse", "refs/heads/main"); got != head {
		t.Errorf("a forbidden call moved main to %s", got)
	}
}

// A test that pushes where GitHub's answer is not known fails, rather than
// passing on a guess.
func TestFakeGitHubFailsAPushThatIsNotMeasured(t *testing.T) {
	zero := strings.Repeat("0", 40)
	classic := func(r ClassicRule) func(*FakeGitHub) {
		return func(f *FakeGitHub) { f.SetClassicRule(Branch, r) }
	}
	blocked := classic(ClassicRule{Locked: true, EnforceAdmins: true})
	for name, tc := range map[string]struct {
		rules          func(*FakeGitHub)
		create, remove bool
	}{
		"create": {rules: blocked, create: true},
		"delete": {rules: blocked, remove: true},
		"a user who is not an admin": {rules: func(f *FakeGitHub) {
			f.SetPermissions(nil)
			classic(ClassicRule{Locked: true})(f)
		}},
		"a bypass allowance": {rules: classic(ClassicRule{PullRequest: &ClassicPullRequest{Bypass: []string{"u"}}, EnforceAdmins: true})},
		"push restrictions":  {rules: classic(ClassicRule{Restricted: true, EnforceAdmins: true})},
		"another ruleset rule": {rules: func(f *FakeGitHub) {
			f.AddRuleset(Branch, Ruleset{ID: 1, Rules: []string{"merge_queue"}, Bypass: "never"})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{TB: t}
			fake := NewFakeGitHub(rec, FakeGitHubOptions{Files: ContractFiles})
			c := client{t: t, fake: fake, token: fake.Token()}
			head := Run(t, fake.Dir(), "rev-parse", "refs/heads/"+Branch)
			tc.rules(fake)
			before, after := head, head
			if tc.create {
				before = zero
			}
			if tc.remove {
				after = zero
			}
			status, _, body := c.do("POST", "/graphql", map[string]any{
				"query": `mutation($rid:ID!,$u:[RefUpdate!]!){updateRefs(input:{repositoryId:$rid,refUpdates:$u}){clientMutationId}}`,
				"variables": map[string]any{"rid": c.fake.NodeID(), "u": []map[string]any{
					{"name": "refs/heads/" + Branch, "beforeOid": before, "afterOid": after, "force": true},
				}},
			})
			if status != http.StatusInternalServerError || len(rec.errors) != 1 || !strings.Contains(string(body), "not measured") {
				t.Errorf("push = %d %s with %d reports; want a 500 and one failure", status, body, len(rec.errors))
			}
		})
	}
}
