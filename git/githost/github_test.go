package githost_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

var epoch = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

// newFake returns a fake GitHub with a fixed clock and a seeded repository,
// and a driver over it.
func newFake(t *testing.T) (*gittest.FakeGitHub, *githost.GitHub) {
	t.Helper()
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{
		Files: gittest.ContractFiles,
		Now:   func() time.Time { return epoch },
	})
	return fake, fake.Driver(nil)
}

func codeOf(err error) string {
	c, ok := errors.AsType[interface {
		error
		Code() string
	}](err)
	if !ok {
		return ""
	}
	return c.Code()
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if got := codeOf(err); got != code {
		t.Errorf("code of %v = %q, want %s", err, got, code)
	}
}

func header(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func someUpdate() githost.Transaction {
	return githost.Transaction{Updates: []githost.RefUpdate{{
		Name: "refs/locks/x", Old: githost.Absent(), New: githost.At("1111111111111111111111111111111111111111"),
	}}}
}

func TestGitHubClassifiesFailures(t *testing.T) {
	reset := strconv.FormatInt(epoch.Add(37*time.Second).Unix(), 10)
	const graphql = "POST /graphql"
	graphQLErrors := func(errs string) gittest.Reply {
		return gittest.Reply{Status: 200, Body: `{"errors":[` + errs + `]}`}
	}
	cases := []struct {
		name  string
		route string
		reply gittest.Reply
		wait  time.Duration // 0 for a refusal
		code  string
	}{
		{"primary limit 403", graphql, gittest.Reply{Status: 403, Header: header("x-ratelimit-remaining", "0", "x-ratelimit-reset", reset), Body: `{"message":"API rate limit exceeded for user ID 1."}`}, 37 * time.Second, ""},
		{"primary limit in any letter case", graphql, gittest.Reply{Status: 403, Header: header("x-ratelimit-remaining", "0", "x-ratelimit-reset", reset), Body: `{"message":"API Rate Limit exceeded"}`}, 37 * time.Second, ""},
		{"secondary limit 403 with no Retry-After", graphql, gittest.Reply{Status: 403, Header: header("x-ratelimit-remaining", "4999"), Body: `{"message":"You have exceeded a secondary rate limit."}`}, 60 * time.Second, ""},
		{"429 with Retry-After", graphql, gittest.Reply{Status: 429, Header: header("Retry-After", "7"), Body: `{"message":"slow down"}`}, 7 * time.Second, ""},
		{"429 with nothing", graphql, gittest.Reply{Status: 429, Body: `{}`}, 60 * time.Second, ""},
		{"Retry-After wins over the reset", graphql, gittest.Reply{Status: 403, Header: header("Retry-After", "5", "x-ratelimit-remaining", "0", "x-ratelimit-reset", reset), Body: `rate limit`}, 5 * time.Second, ""},
		{"GraphQL RATE_LIMITED", graphql, graphQLErrors(`{"type":"RATE_LIMITED","message":"API rate limit exceeded"}`), 60 * time.Second, ""},
		{"GraphQL RATE_LIMIT with the budget spent", graphql, gittest.Reply{Status: 200, Header: header("x-ratelimit-remaining", "0", "x-ratelimit-reset", reset), Body: `{"errors":[{"type":"RATE_LIMIT","message":"x"}]}`}, 37 * time.Second, ""},
		{"GraphQL untyped secondary limit", graphql, graphQLErrors(`{"message":"You have exceeded a secondary rate limit"}`), 60 * time.Second, ""},
		{"GraphQL limit on a 502", graphql, gittest.Reply{Status: 502, Body: `{"errors":[{"type":"RATE_LIMITED","message":"x"}]}`}, 60 * time.Second, ""},
		{"permission 403 T18", graphql, gittest.Reply{Status: 403, Header: header("x-ratelimit-remaining", "4000"), Body: `{"message":"Resource not accessible by personal access token"}`}, 0, "PERMISSION_DENIED"},
		{"permission 403 spending the last request", graphql, gittest.Reply{Status: 403, Header: header("x-ratelimit-remaining", "0", "x-ratelimit-reset", reset), Body: `{"message":"Resource not accessible by personal access token"}`}, 0, "PERMISSION_DENIED"},
		{"GraphQL FORBIDDEN", graphql, graphQLErrors(`{"type":"FORBIDDEN","message":"denied"}`), 0, "PERMISSION_DENIED"},
		{"401", graphql, gittest.Reply{Status: 401, Body: `{"message":"Bad credentials"}`}, 0, "AUTH_EXPIRED"},
		{"GraphQL unprocessable", graphql, graphQLErrors(`{"type":"UNPROCESSABLE","message":"twirp error not_found: missing"}`), 0, "UPSTREAM_REJECTED"},
		{"GraphQL not found", graphql, graphQLErrors(`{"type":"NOT_FOUND","message":"Could not resolve"}`), 0, "NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, drv := newFake(t)
			// Read the repository once, so the next request on the route is the update.
			if _, err := drv.RepoInfo(t.Context()); err != nil {
				t.Fatal(err)
			}
			fake.ReplyNext(tc.route, tc.reply)
			_, usage, err := drv.Transact(t.Context(), someUpdate())
			if tc.wait > 0 {
				limited, ok := errors.AsType[*githost.RateLimitedError](err)
				if !ok || limited.RetryAfter != tc.wait {
					t.Fatalf("error = %v; want rate limited, retry after %s", err, tc.wait)
				}
			} else {
				refused, ok := errors.AsType[*githost.RefusedError](err)
				if !ok {
					t.Fatalf("error = %v; want a refusal", err)
				}
				wantCode(t, refused.Err, tc.code)
			}
			if usage.Writes != 0 {
				t.Errorf("a failure the host turned away counted %d writes", usage.Writes)
			}
		})
	}
}

func TestGitHubRestFailures(t *testing.T) {
	reset := strconv.FormatInt(epoch.Add(90*time.Second).Unix(), 10)
	fake, drv := newFake(t)
	route := "GET " + fake.RepoPath("git", "matching-refs")
	fake.ReplyNext(route, gittest.Reply{Status: 403, Header: header("x-ratelimit-remaining", "0", "x-ratelimit-reset", reset), Body: `{"message":"API rate limit exceeded"}`})
	_, _, err := drv.ReadRefs(t.Context(), []string{"refs/heads/main"})
	if limited, ok := errors.AsType[*githost.RateLimitedError](err); !ok || limited.RetryAfter != 90*time.Second {
		t.Errorf("read under a primary limit = %v; want rate limited for 90s", err)
	}
	fake.ReplyNext(route, gittest.Reply{Status: 403, Body: `{"message":"Resource not accessible by personal access token"}`})
	_, _, err = drv.ReadRefs(t.Context(), []string{"refs/heads/main"})
	if refused, ok := errors.AsType[*githost.RefusedError](err); !ok {
		t.Errorf("read under a permission 403 = %v; want a refusal", err)
	} else {
		wantCode(t, refused.Err, "PERMISSION_DENIED")
	}
	fake.ReplyNext(route, gittest.Reply{Status: 502, Body: `bad gateway`})
	_, _, err = drv.ReadRefs(t.Context(), []string{"refs/heads/main"})
	if err == nil || codeOf(err) != "" {
		t.Errorf("read under a 502 = %v; want an ambiguous failure", err)
	}
}

func TestGitHubGitFailures(t *testing.T) {
	exit := func(stderr string) error {
		return &gitcli.ExitError{Args: []string{"push"}, ExitCode: 128, Stderr: stderr}
	}
	for name, stderr := range map[string]string{
		"HTTP 429":     "fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: HTTP 429",
		"error: 429":   "fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 429",
		"rate limit":   "remote: You have exceeded a secondary RATE LIMIT.",
		"rate limited": "fatal: API rate limit exceeded",
	} {
		t.Run(name, func(t *testing.T) {
			limited, ok := errors.AsType[*githost.RateLimitedError](githost.ClassifyPush(exit(stderr)))
			if !ok || limited.RetryAfter != time.Minute {
				t.Errorf("classified as %v, want rate limited for 60s", limited)
			}
		})
	}
	for stderr, code := range map[string]string{
		"fatal: unable to access 'x': The requested URL returned error: 403": "PERMISSION_DENIED",
		"remote: Permission to o/r.git denied to someone.":                   "PERMISSION_DENIED",
		"fatal: unable to access 'x': The requested URL returned error: 401": "AUTH_EXPIRED",
		"remote: Repository not found.":                                      "NOT_FOUND",
	} {
		refused, ok := errors.AsType[*githost.RefusedError](githost.ClassifyPush(exit(stderr)))
		if !ok {
			t.Errorf("%q is not a refusal", stderr)
			continue
		}
		wantCode(t, refused.Err, code)
	}
	for _, stderr := range []string{
		"! [rejected] main -> main (stale info)", "fatal: the remote end hung up unexpectedly",
		// A ref lock race, which a retry can win.
		"! [remote rejected] main -> main (cannot lock ref 'refs/heads/main': is at 1 but expected 2)",
	} {
		err := githost.ClassifyPush(exit(stderr))
		if _, ok := errors.AsType[*githost.RefusedError](err); ok || codeOf(err) != "" {
			t.Errorf("%q = %v, want an ambiguous failure", stderr, err)
		}
	}
}

func TestGitHubDeclinedPushKeepsTheReason(t *testing.T) {
	for name, tc := range map[string]struct {
		stderr string
		want   []string
	}{
		"ruleset": {
			"remote: error: GH013: Repository rule violations found for refs/heads/main.\nremote: \nremote: - Commits must have verified signatures.\n" +
				"To https://github.com/o/r.git\n ! [remote rejected] main -> main (push declined due to repository rule violations)\nerror: failed to push some refs",
			[]string{"GH013", "Commits must have verified signatures", "! [remote rejected] main"},
		},
		"large file": {
			"remote: error: Trace: 0123\nremote: error: GH001: Large files detected.\nremote: error: File big.bin is 120.00 MB\n ! [remote rejected] main -> main (pre-receive hook declined)",
			[]string{"GH001", "File big.bin is 120.00 MB", "pre-receive hook declined"},
		},
		"protected branch": {
			"remote: error: GH006: Protected branch update failed for refs/heads/main.\n ! [remote rejected] main -> main (protected branch hook declined)",
			[]string{"GH006", "protected branch hook declined"},
		},
		"long": {
			"remote: first\n" + strings.Repeat("remote: "+strings.Repeat("x", 90)+"\n", 100) + " ! [remote rejected] main -> main (pre-receive hook declined)",
			[]string{"remote: first", "! [remote rejected] main -> main (pre-receive hook declined)"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := githost.ClassifyPush(&gitcli.ExitError{Args: []string{"push"}, ExitCode: 1, Stderr: tc.stderr})
			refused, ok := errors.AsType[*githost.RefusedError](err)
			if !ok {
				t.Fatalf("error = %v, want a refusal", err)
			}
			wantCode(t, refused.Err, "UPSTREAM_REJECTED")
			p := fault.Payload(refused.Err)
			for _, want := range tc.want {
				if !strings.Contains(p.Message, want) {
					t.Errorf("message does not hold %q:\n%s", want, p.Message)
				}
			}
			if strings.Contains(p.Message, "remote: \n") || strings.Contains(p.Message, "remote:\n") || len(p.Message) > 2<<10+100 {
				t.Errorf("message of %d bytes holds a blank line or is too long:\n%s", len(p.Message), p.Message)
			}
		})
	}
}

// A real git push that a hook on the host declines is sent once.
func TestGitHubFirstPushDeclinedByAHook(t *testing.T) {
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{})
	hooks := filepath.Join(fake.Dir(), "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\necho 'error: rule broken' >&2\necho >&2\necho 'the reason is here' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(hooks, "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
	res, err := githost.New(fake.Driver(nil)).PushFirstContent(t.Context(), githost.FirstPush{
		From: dir, Ref: "refs/heads/main", Commit: head, Expected: githost.Absent(),
	})
	wantCode(t, err, "UPSTREAM_REJECTED")
	if p := fault.Payload(err); !strings.Contains(p.Message, "the reason is here") || !strings.Contains(p.Message, "[remote rejected]") {
		t.Errorf("message = %q, want the hook's reason and the ref", p.Message)
	}
	if res.Cost.TransportRetries != 0 || fake.Count("POST "+fake.GitPath()) != 1 {
		t.Errorf("cost %+v after %d pushes, want one push", res.Cost, fake.Count("POST "+fake.GitPath()))
	}
}

func TestGitHubPushFailuresByGit(t *testing.T) {
	for name, tc := range map[string]struct {
		reply gittest.Reply
		code  string
	}{
		"429":     {gittest.Reply{Status: 429, Body: "slow down"}, "RATE_LIMITED"},
		"403":     {gittest.Reply{Status: 403, Body: "denied"}, "PERMISSION_DENIED"},
		"401":     {gittest.Reply{Status: 401, Body: "bad"}, "AUTH_EXPIRED"},
		"missing": {gittest.Reply{Status: 404, Body: "Repository not found."}, "NOT_FOUND"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{})
			drv := fake.Driver(nil)
			dir, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
			fake.ReplyNext("GET "+fake.GitPath(), tc.reply)
			usage, err := drv.PushFirstContent(t.Context(), githost.FirstPush{
				From: dir, Ref: "refs/heads/main", Commit: head, Expected: githost.Absent(),
			})
			if tc.code == "RATE_LIMITED" {
				if limited, ok := errors.AsType[*githost.RateLimitedError](err); !ok || limited.RetryAfter != time.Minute {
					t.Errorf("push = %v, want rate limited for 60s", err)
				}
			} else if refused, ok := errors.AsType[*githost.RefusedError](err); !ok {
				t.Errorf("push = %v, want a refusal", err)
			} else {
				wantCode(t, refused.Err, tc.code)
			}
			if usage.Writes != 0 {
				t.Errorf("a push the host turned away counted %d writes", usage.Writes)
			}
		})
	}
}

func TestGitHubRepositoryTheTokenCannotSee(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	fake.Hide()
	ctx := t.Context()
	lock := "refs/locks/doc"
	_, err := host.ReadRefs(ctx, lock)
	wantCode(t, err, "NOT_FOUND")
	_, _, err = host.ReadRefCommit(ctx, lock)
	wantCode(t, err, "NOT_FOUND")
	_, err = host.ListRefs(ctx, "refs/locks/")
	wantCode(t, err, "NOT_FOUND")
	_, _, err = host.ReadBlob(ctx, "1111111111111111111111111111111111111111", "a.md")
	wantCode(t, err, "NOT_FOUND")
	_, err = host.RepoInfo(ctx)
	wantCode(t, err, "NOT_FOUND")
	res, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{
		{Name: lock, Old: githost.At("1111111111111111111111111111111111111111"), New: githost.Absent()},
	}})
	wantCode(t, err, "NOT_FOUND")
	if res.Outcome != 0 {
		t.Errorf("releasing a lock in a repository the token cannot see = %s, want no outcome", res.Outcome)
	}
}

func TestGitHubPushToARepositoryTheTokenCannotSee(t *testing.T) {
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{})
	fake.Hide()
	dir, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
	_, err := githost.New(fake.Driver(nil)).PushFirstContent(t.Context(), githost.FirstPush{
		From: dir, Ref: "refs/heads/main", Commit: head, Expected: githost.Absent(),
	})
	wantCode(t, err, "NOT_FOUND")
}

// A 409 is an empty repository only when the list is still empty and the
// message says so. Any other 409, including one after a page of refs, is an
// error, so a lock already read is not dropped.
func TestGitHubRefConflictIsNotEmptiness(t *testing.T) {
	conflict := gittest.Reply{Status: http.StatusConflict, Body: `{"message":"Repository update in progress"}`}
	routeOf := func(fake *gittest.FakeGitHub) string {
		return "GET " + fake.RepoPath("git", "matching-refs")
	}

	fake, drv := newFake(t)
	route := routeOf(fake)
	fake.ReplyNext(route, conflict)
	if refs, err := drv.ListRefs(t.Context(), "refs/locks/"); err == nil {
		t.Errorf("list = %v, want an error", refs)
	}
	fake.ReplyNext(route, conflict)
	if got, err := githost.New(drv).ReadRefs(t.Context(), "refs/locks/doc"); err == nil || got["refs/locks/doc"].IsAbsent() {
		t.Errorf("read = %v, %v; want an error, not an absent ref", got, err)
	}

	page := func(fake *gittest.FakeGitHub, body string) gittest.Reply {
		next := fake.APIURL() + fake.RepoPath("git", "matching-refs", "locks") + "?page=2"
		return gittest.Reply{Status: http.StatusOK, Header: header("Link", "<"+next+`>; rel="next"`), Body: body}
	}
	ref := `[{"ref":"refs/locks/doc","object":{"sha":"1111111111111111111111111111111111111111"}}]`

	later, drvLater := newFake(t)
	later.ReplyNext(routeOf(later), page(later, ref))
	later.ReplyNext(routeOf(later), conflict)
	if refs, err := drvLater.ListRefs(t.Context(), "refs/locks/"); err == nil {
		t.Errorf("list after a later 409 = %v, want an error", refs)
	}

	// A host that showed a first page cannot be empty, whether or not that
	// page held a ref, so the list is incomplete and no first push is advised.
	for _, body := range []string{ref, `[]`} {
		emptyLater, drvEmpty := newFake(t)
		emptyLater.ReplyNext(routeOf(emptyLater), page(emptyLater, body))
		emptyLater.ReplyNext(routeOf(emptyLater), gittest.Reply{Status: http.StatusConflict, Body: `{"message":"Git Repository is empty."}`})
		refs, err := drvEmpty.ListRefs(t.Context(), "refs/locks/")
		if err == nil || codeOf(err) != "" {
			t.Errorf("list after first page %s and a later empty-repository 409 = %v, %v; want an uncoded error", body, refs, err)
		}
	}
}

func TestGitHubReportsVisibility(t *testing.T) {
	for _, tc := range []struct {
		name       string
		visibility string
		omit       bool
		private    bool
		want       githost.Visibility
	}{
		{"public", "public", false, false, githost.VisibilityPublic},
		{"internal", "internal", false, false, githost.VisibilityInternal},
		{"private", "private", false, true, githost.VisibilityPrivate},
		{"unknown and not private", "secret", false, false, githost.VisibilityPublic},
		{"unknown and private", "secret", false, true, githost.VisibilityPrivate},
		{"missing string, flag false", "", true, false, githost.VisibilityPublic},
		{"missing string, flag true", "", true, true, githost.VisibilityPrivate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, drv := newFake(t)
			body := map[string]any{
				"id": 7, "node_id": "R", "name": "repo", "owner": map[string]any{"login": "owner"},
				"default_branch": "main", "private": tc.private,
			}
			if !tc.omit {
				body["visibility"] = tc.visibility
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			fake.ReplyNext("GET "+fake.RepoPath(), gittest.Reply{Status: http.StatusOK, Body: string(raw)})
			info, err := drv.RepoInfo(t.Context())
			if err != nil || info.Visibility != tc.want || info.DefaultBranch != "main" {
				t.Errorf("info = %+v, %v; want %s and branch main", info, err, tc.want)
			}
		})
	}
}

func TestGitHubRepoIdentity(t *testing.T) {
	fake, drv := newFake(t)
	info, err := drv.RepoInfo(t.Context())
	if err != nil || info.ID != fake.ID() || info.Owner != "owner" || info.Name != "repo" {
		t.Fatalf("info = %+v, %v; want id %s at owner/repo", info, err, fake.ID())
	}

	// A driver at the former address is redirected to the repository by id, and
	// reads its new address from the reply.
	fake.Move("Team", "notes")
	moved, err := drv.RepoInfo(t.Context())
	if err != nil || moved.ID != info.ID || moved.Owner != "Team" || moved.Name != "notes" {
		t.Errorf("info after a move = %+v, %v; want id %s at Team/notes", moved, err, info.ID)
	}
	if got := fake.Count("GET " + fake.IDPath()); got != 1 {
		t.Errorf("requests by id = %d, want the one the redirect asked for", got)
	}
}

func TestGitHubRepoReplyNotARepository(t *testing.T) {
	whole := map[string]any{
		"id": 7, "node_id": "R", "name": "repo", "owner": map[string]any{"login": "owner"}, "default_branch": "main",
	}
	for _, missing := range []string{"id", "node_id", "name", "owner", "default_branch"} {
		t.Run(missing, func(t *testing.T) {
			fake, drv := newFake(t)
			body := maps.Clone(whole)
			delete(body, missing)
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			fake.ReplyNext("GET "+fake.RepoPath(), gittest.Reply{Status: http.StatusOK, Body: string(raw)})
			if info, err := drv.RepoInfo(t.Context()); err == nil || !strings.Contains(err.Error(), "not a repository") {
				t.Errorf("info of a reply with no %s = %+v, %v; want not a repository", missing, info, err)
			}
		})
	}
}

func TestGitHubEmptyRepository(t *testing.T) {
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{})
	drv := fake.Driver(nil)
	host := githost.New(drv)
	ctx := t.Context()

	got, err := host.ReadRefs(ctx, "refs/heads/main", "refs/locks/doc")
	if err != nil || !got["refs/heads/main"].IsAbsent() || !got["refs/locks/doc"].IsAbsent() {
		t.Errorf("read refs of an empty repository = %v, %v; want every ref absent", got, err)
	}
	if _, ok, err := host.ReadRefCommit(ctx, "refs/locks/doc"); err != nil || ok {
		t.Errorf("read ref commit of an empty repository = %t, %v; want absent", ok, err)
	}
	if refs, err := host.ListRefs(ctx, "refs/locks/"); err != nil || len(refs) != 0 {
		t.Errorf("list refs of an empty repository = %v, %v", refs, err)
	}

	sig := githost.Signature{Name: "a", Email: "a@example.com"}
	_, _, err = host.CreateCommit(ctx, githost.CommitSpec{Message: "m\n", Author: sig})
	wantCode(t, err, "CONFLICT")
	if _, err := host.ProbeWrite(ctx); err == nil {
		t.Error("a write probe on an empty repository succeeded")
	} else {
		wantCode(t, err, "CONFLICT")
	}

	dir, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
	push := githost.FirstPush{From: dir, Ref: "refs/heads/main", Commit: head, Expected: githost.Absent()}
	res, err := host.PushFirstContent(ctx, push)
	if err != nil || res.Outcome != githost.Applied {
		t.Fatalf("first push = %+v, %v; want applied", res, err)
	}
	if got := gittest.Run(t, fake.Dir(), "rev-parse", "refs/heads/main"); got != head {
		t.Errorf("main = %s, want %s", got, head)
	}
	if _, err := host.ProbeWrite(ctx); err != nil {
		t.Errorf("a write probe after the first push: %v", err)
	}

	// Pushed again, the lease fails and the read-back finds the branch at
	// the commit asked for.
	res, err = host.PushFirstContent(ctx, push)
	if err != nil || res.Outcome != githost.Applied {
		t.Errorf("a second first push = %+v, %v; want applied", res, err)
	}
}

func TestGitHubFirstPushLeaseLost(t *testing.T) {
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: map[string]string{"theirs.md": "t\n"}})
	host := githost.New(fake.Driver(nil))
	dir, head := gittest.BareWithTree(t, map[string]string{"ours.md": "o\n"})
	res, err := host.PushFirstContent(t.Context(), githost.FirstPush{From: dir, Ref: "refs/heads/main", Commit: head, Expected: githost.Absent()})
	if err != nil || res.Outcome != githost.Lost {
		t.Fatalf("push over an existing branch = %+v, %v; want lost", res, err)
	}
	if res.Refs[0].Outcome != githost.RefLost {
		t.Errorf("ref outcome = %s, want lost", res.Refs[0].Outcome)
	}
}

func TestGitHubPrefixNamedRefsAreOtherRefs(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	ctx := t.Context()
	fake.PageSize(2)
	sig := githost.Signature{Name: "a", Email: "a@example.com"}
	id, _, err := host.CreateCommit(ctx, githost.CommitSpec{Message: "l\n", Author: sig})
	if err != nil {
		t.Fatal(err)
	}
	var updates []githost.RefUpdate
	for _, n := range []string{"doc2", "doc3", "doc4", "doc5", "other"} {
		updates = append(updates, githost.RefUpdate{Name: "refs/locks/" + n, Old: githost.Absent(), New: githost.At(id)})
	}
	if res, err := host.Transact(ctx, githost.Transaction{Updates: updates}); err != nil || res.Outcome != githost.Applied {
		t.Fatalf("create locks = %+v, %v", res, err)
	}
	got, err := host.ReadRefs(ctx, "refs/locks/doc", "refs/locks/doc2", "refs/locks/doc5")
	if err != nil || !got["refs/locks/doc"].IsAbsent() || got["refs/locks/doc2"].ID() != id || got["refs/locks/doc5"].ID() != id {
		t.Errorf("read refs = %v, %v; want doc absent, doc2 and doc5 present", got, err)
	}
	if _, ok, err := host.ReadRefCommit(ctx, "refs/locks/doc"); err != nil || ok {
		t.Errorf("read ref commit of doc = %t, %v; want absent", ok, err)
	}
	before := fake.Count("GET " + fake.RepoPath("git", "matching-refs"))
	refs, err := host.ListRefs(ctx, "refs/locks/")
	if err != nil || len(refs) != 5 || refs[0].Name != "refs/locks/doc2" || refs[4].Name != "refs/locks/other" {
		t.Errorf("list refs = %v, %v; want the five locks, sorted", refs, err)
	}
	if pages := fake.Count("GET "+fake.RepoPath("git", "matching-refs")) - before; pages != 3 {
		t.Errorf("listing five refs in pages of two made %d requests, want 3", pages)
	}
}

// A page that cannot be followed leaves the list incomplete, which is a
// failure and never a short list.
func TestGitHubDoesNotFollowALinkOffTheAPIHost(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the link was followed")
	}))
	t.Cleanup(elsewhere.Close)
	const page = `[{"ref":"refs/locks/doc","object":{"sha":"1111111111111111111111111111111111111111"}}]`
	for name, tc := range map[string]struct {
		target func(api string) string
		body   string
	}{
		"empty page":     {func(string) string { return elsewhere.URL + "/steal" }, `[]`},
		"page with refs": {func(string) string { return elsewhere.URL + "/steal" }, page},
		"another scheme": {func(api string) string { return strings.Replace(api, "http://", "https://", 1) + "/next" }, page},
		"no address":     {func(string) string { return "" }, page},
	} {
		t.Run(name, func(t *testing.T) {
			fake, drv := newFake(t)
			reply := gittest.Reply{Status: 200, Header: header("Link", "<"+tc.target(fake.APIURL())+`>; rel="next"`), Body: tc.body}
			route := "GET " + fake.RepoPath("git", "matching-refs")
			fake.ReplyNext(route, reply)
			if refs, err := drv.ListRefs(t.Context(), "refs/locks/"); err == nil {
				t.Errorf("list = %v, want an error", refs)
			}
			fake.ReplyNext(route, reply)
			_, err := githost.New(drv).ReadRefs(t.Context(), "refs/locks/doc")
			wantCode(t, err, "UPSTREAM_ERROR")
			if strings.Contains(err.Error(), "/steal") {
				t.Errorf("error %v names more than the host", err)
			}
			if n := len(fake.Requests()); n != 2 {
				t.Errorf("%d requests, want one for each read", n)
			}
		})
	}
}

func TestGitHubEnvZeroValue(t *testing.T) {
	fake := gittest.SeededFakeGitHub(t)
	ctx := t.Context()
	_, err := githost.NewGitHub(ctx, fake.Owner(), fake.Repo(), githost.GitHubOptions{
		Env: githost.Env{}, APIURL: fake.APIURL(), GitURL: fake.GitURL(),
	})
	wantCode(t, err, "UNAUTHENTICATED")
	if n := len(fake.Requests()); n != 0 {
		t.Errorf("a driver with no token made %d requests", n)
	}
}

func TestGitHubOptionsAreValidated(t *testing.T) {
	env := gittest.FakeGitHubEnv("t")
	for name, tc := range map[string]struct {
		owner, repo, api string
	}{
		"owner with a slash": {"a/b", "r", ""},
		"empty repository":   {"o", "", ""},
		"dot repository":     {"o", "..", ""},
		"bad API URL":        {"o", "r", "ftp://x"},
		"API URL with query": {"o", "r", "https://x?y=1"},
	} {
		if _, err := githost.NewGitHub(t.Context(), tc.owner, tc.repo, githost.GitHubOptions{Env: env, APIURL: tc.api}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestGitHubWrongTokenIsAuthExpiredWithoutTheToken(t *testing.T) {
	fake := gittest.SeededFakeGitHub(t)
	const secret = "ghp_secretsecretsecret"
	drv, err := githost.NewGitHub(t.Context(), fake.Owner(), fake.Repo(), githost.GitHubOptions{
		Env: gittest.FakeGitHubEnv(secret), APIURL: fake.APIURL(), GitURL: fake.GitURL(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = drv.RepoInfo(t.Context())
	refused, ok := errors.AsType[*githost.RefusedError](err)
	if !ok {
		t.Fatalf("error = %v; want a refusal", err)
	}
	wantCode(t, refused.Err, "AUTH_EXPIRED")
	if strings.Contains(fault.Payload(err).Message, secret) || strings.Contains(err.Error(), secret) {
		t.Errorf("the error holds the token: %v", err)
	}
}

func TestGitHubTraceRedactsTheToken(t *testing.T) {
	fake := gittest.SeededFakeGitHub(t)
	var mu sync.Mutex
	var events []githost.Event
	drv := fake.Driver(func(e githost.Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	})
	host := githost.New(drv)
	ctx := t.Context()
	if _, err := host.RepoInfo(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := host.ReadRefs(ctx, "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if _, err := host.ProbeWrite(ctx); err != nil {
		t.Fatal(err)
	}
	src, head := gittest.BareWithTree(t, map[string]string{"a.md": "a\n"})
	fresh := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{})
	var gitEvents []githost.Event
	pushDrv, err := githost.NewGitHub(ctx, fresh.Owner(), fresh.Repo(), githost.GitHubOptions{
		Env: fresh.Env(), APIURL: fresh.APIURL(), GitURL: fresh.GitURL(),
		Trace: func(e githost.Event) { gitEvents = append(gitEvents, e) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pushDrv.PushFirstContent(ctx, githost.FirstPush{From: src, Ref: "refs/heads/main", Commit: head, Expected: githost.Absent()}); err != nil {
		t.Fatal(err)
	}
	clone := t.TempDir()
	if err := githost.New(pushDrv).Clone(ctx, clone); err != nil {
		t.Fatal(err)
	}
	if err := githost.New(pushDrv).FetchObjects(ctx, clone, []string{gittest.Run(t, src, "rev-parse", head+":a.md")}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}
	for _, e := range append(events, gitEvents...) {
		if e.Duration <= 0 && e.Git == nil {
			t.Errorf("event %q has no timing", e.Name)
		}
		if text := fmt.Sprintf("%+v", e); strings.Contains(text, fake.Token()) || strings.Contains(text, fresh.Token()) {
			t.Errorf("event holds the token: %s", text)
		}
	}
	saw := map[string]bool{}
	for _, e := range gitEvents {
		if e.Git != nil {
			saw[e.Name] = true
			for _, c := range e.Git.Config {
				if strings.Contains(c.Key, "extraHeader") && !strings.Contains(c.Value, gitcli.Redacted) {
					t.Errorf("git config %s = %q is not redacted", c.Key, c.Value)
				}
			}
		}
	}
	if !saw["git push"] || !saw["git clone"] || !saw["git fetch"] {
		t.Errorf("git events %v, want the push, the clone, and the fetch", saw)
	}
}

// git takes the proxy of the driver's environment, and no other.
func TestGitHubCloneUsesTheProxy(t *testing.T) {
	gittest.Hermetic(t)
	var mu sync.Mutex
	var asked []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, r.Method+" "+r.Host)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	env := gittest.FakeGitHubEnv("token")
	env.Environ = append(env.Environ, "HTTPS_PROXY="+proxy.URL)
	drv, err := githost.NewGitHub(t.Context(), "o", "r", githost.GitHubOptions{Env: env, GitURL: "https://git.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, githost.New(drv).Clone(t.Context(), t.TempDir()), "UPSTREAM_ERROR")
	mu.Lock()
	defer mu.Unlock()
	if len(asked) == 0 || asked[0] != "CONNECT git.invalid:443" {
		t.Errorf("the proxy was asked %v, want a CONNECT to the git host", asked)
	}
}

func TestGitHubClockIsTheDateInHand(t *testing.T) {
	now := epoch.Add(1500 * time.Millisecond)
	fake := gittest.NewFakeGitHub(t, gittest.FakeGitHubOptions{Files: gittest.ContractFiles, Now: func() time.Time { return now }})
	drv := fake.Driver(nil)
	got, err := drv.Clock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(epoch.Add(time.Second)) {
		t.Errorf("clock = %v, want the Date of the response, %v", got, epoch.Add(time.Second))
	}
	requests := len(fake.Requests())
	if again, err := drv.Clock(t.Context()); err != nil || !again.Equal(got) || len(fake.Requests()) != requests {
		t.Errorf("a second clock read = %v, %v after %d requests (was %d); want the same Date with no request", again, err, len(fake.Requests()), requests)
	}
}

func TestGitHubLockCommitIsDatedByTheHost(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	ctx := t.Context()
	id, cost, err := host.CreateCommit(ctx, githost.CommitSpec{Message: "lock\n", Author: githost.Signature{Name: "Grant", Email: "g@example.com"}})
	if err != nil || cost.HostRequests != 1 || cost.HostWrites != 1 {
		t.Fatalf("create commit = %s, %+v, %v", id, cost, err)
	}
	if _, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: "refs/locks/doc", Old: githost.Absent(), New: githost.At(id)}}}); err != nil {
		t.Fatal(err)
	}
	c, ok, err := host.ReadRefCommit(ctx, "refs/locks/doc")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if !c.Committer.When.Equal(epoch) || !c.Author.When.Equal(epoch) || c.Committer.Name != "Grant" || len(c.Parents) != 0 {
		t.Errorf("lock commit = %+v; want the fake's clock for both dates, the author as committer, and no parents", c)
	}
	if got := gittest.Run(t, fake.Dir(), "rev-parse", id+"^{tree}"); got != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		t.Errorf("lock commit tree = %s, want the empty tree", got)
	}
}

func TestGitHubRepoInfo(t *testing.T) {
	_, drv := newFake(t)
	info, err := drv.RepoInfo(t.Context())
	if err != nil || info.DefaultBranch != "main" || info.Visibility != githost.VisibilityPrivate {
		t.Errorf("repo info = %+v, %v", info, err)
	}
}

func TestGitHubReadBlobOfADirectoryIsNotABlob(t *testing.T) {
	_, drv := newFake(t)
	ctx := t.Context()
	got, _, err := drv.ReadRefs(ctx, []string{"refs/heads/main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := drv.ReadBlob(ctx, got["refs/heads/main"].ID(), "docs"); ok || err == nil {
		t.Errorf("read blob of a directory = %t, %v; want an error", ok, err)
	}
}

// GitHub serves the file a symlink names; git, and so the local driver, holds
// the link's text.
func TestReadBlobOfASymlinkDependsOnTheHost(t *testing.T) {
	fake, drv := newFake(t)
	l := cloneOf(t, fake)
	commit := l.commit(l.head, "link\n", "M 120000 inline docs/up.md\ndata 12\n../README.md\nM 120000 inline docs/beside.md\ndata 8\nguide.md\n", 1700000000, "+0000")
	res, err := githost.New(drv).Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
	})
	if err != nil || res.Outcome != githost.Applied {
		t.Fatalf("transact = %+v, %v", res, err)
	}
	loc := newLocal(t, l.dir, githost.LocalOptions{})
	for path, want := range map[string]struct{ target, text string }{
		"docs/up.md":     {gittest.ContractFiles["README.md"], "../README.md"},
		"docs/beside.md": {gittest.ContractFiles["docs/guide.md"], "guide.md"},
	} {
		if got, ok, err := drv.ReadBlob(t.Context(), commit, path); err != nil || !ok || string(got) != want.target {
			t.Errorf("GitHub read of %s = %q, %t, %v; want %q", path, got, ok, err, want.target)
		}
		if got, ok, err := loc.ReadBlob(t.Context(), commit, path); err != nil || !ok || string(got) != want.text {
			t.Errorf("local read of %s = %q, %t, %v; want %q", path, got, ok, err, want.text)
		}
	}
}

// local is a bare clone of the fake's repository, to build commits in.
type local struct {
	t    *testing.T
	dir  string
	head string
}

func cloneOf(t *testing.T, fake *gittest.FakeGitHub) *local {
	t.Helper()
	parent := t.TempDir()
	dir := filepath.Join(parent, "clone.git")
	gittest.Run(t, parent, "clone", "--quiet", "--bare", gitcli.FileURL(fake.Dir()), dir)
	return &local{t: t, dir: dir, head: gittest.Run(t, dir, "rev-parse", "refs/heads/main")}
}

// commit builds a commit of ops, fast-import commands, on parent, in the
// clone only, dated at when with the given offset, and returns its id.
func (l *local) commit(parent, message, ops string, when int, zone string) string {
	l.t.Helper()
	branch := "refs/heads/work-" + strconv.Itoa(when)
	stream := fmt.Sprintf("commit %s\nauthor A U Thor <author@example.com> %d %s\ncommitter C O Mitter <committer@example.com> %d %s\ndata %d\n%s\n",
		branch, when, zone, when+60, zone, len(message), message)
	if parent != "" {
		stream += "from " + parent + "\n"
	}
	gittest.RunInput(l.t, l.dir, stream+ops, "fast-import", "--quiet")
	return gittest.Run(l.t, l.dir, "rev-parse", branch)
}

func inline(path, content string) string {
	return fmt.Sprintf("M 100644 inline %s\ndata %d\n%s\n", path, len(content), content)
}

func TestGitHubTransactUploadsWhatTheHostLacks(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	l := cloneOf(t, fake)
	ctx := t.Context()
	// A nested path, an executable, a symlink, a deletion that leaves a
	// directory, and a message that needs care.
	ops := inline("notes/deep/new.md", "new\n") +
		"M 100755 inline bin/run.sh\ndata 5\nexit\n\n" +
		"M 120000 inline link\ndata 6\nREADME\n" +
		"D docs/guide.md\n"
	commit := l.commit(l.head, "subject\n\nbody with trailing space \n", ops, 1700000000, "+1000")

	res, err := host.Transact(ctx, githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
	})
	if err != nil || res.Outcome != githost.Applied || res.Written != commit {
		t.Fatalf("transact = %+v, %v; want applied, written %s", res, err, commit)
	}
	if got := gittest.Run(t, fake.Dir(), "rev-parse", "refs/heads/main"); got != commit {
		t.Errorf("main = %s, want %s", got, commit)
	}
	// Only what changed went up: three blobs ("docs/space in.md" and README
	// are unchanged), and one request for all the trees.
	if n := fake.Count("POST " + fake.RepoPath("git", "blobs")); n != 3 {
		t.Errorf("%d blob uploads, want 3", n)
	}
	if n := fake.Count("POST " + fake.RepoPath("git", "trees")); n != 1 {
		t.Errorf("%d tree uploads, want 1", n)
	}
	if n := fake.Count("POST " + fake.RepoPath("git", "commits")); n != 1 {
		t.Errorf("%d commit uploads, want 1", n)
	}
	if res.Cost.HostWrites != 3+1+1+1 {
		t.Errorf("host writes = %d, want 6", res.Cost.HostWrites)
	}
	if fake.Count("PATCH") != 0 || fake.Count("DELETE") != 0 {
		t.Error("a REST ref PATCH or DELETE was used")
	}
	gittest.Run(t, fake.Dir(), "fsck", "--strict")
	if got := gittest.Run(t, fake.Dir(), "cat-file", "-p", commit); !strings.Contains(got, "author A U Thor <author@example.com> 1700000000 +1000") ||
		!strings.Contains(got, "committer C O Mitter <committer@example.com> 1700000060 +1000") {
		t.Errorf("commit on the host lost its dates or offsets:\n%s", got)
	}
}

// Each commit is one tree request, whatever it changes and however deep, sent
// from a blobless clone that then still lacks the blobs it lacked.
func TestGitHubSendsATreeInOneRequest(t *testing.T) {
	deep := inline("a/b/c/d/e/f.md", "f\n")
	for name, tc := range map[string]struct{ before, ops string }{
		"add at the root":                   {deep, inline("new.md", "new\n")},
		"add five directories deep":         {deep, inline("v/w/x/y/z/new.md", "new\n")},
		"change":                            {deep, inline("a/b/c/d/e/f.md", "other\n")},
		"change of mode":                    {deep, "M 100755 inline a/b/c/d/e/f.md\ndata 2\nf\n\n"},
		"move":                              {deep, "R a/b/c/d/e/f.md z/f.md\n"},
		"delete that empties directories":   {deep, "D a/b/c/d/e/f.md\n"},
		"directory becomes a file":          {deep, "D a/b\n" + inline("a/b", "file\n")},
		"file becomes a directory":          {inline("one", "1\n"), "D one\n" + inline("one/two.md", "2\n")},
		"submodule elsewhere":               {deep + "M 160000 " + strings.Repeat("1", 40) + " vendor/lib\n", inline("new.md", "new\n")},
		"submodule deleted":                 {deep + "M 160000 " + strings.Repeat("1", 40) + " vendor/lib\n", "D vendor/lib\n"},
		"beside a name that is not UTF-8":   {inline(`"a/caf\351.md"`, "x\n"), inline("a/new.md", "new\n")},
		"names with a space, tab, and tick": {deep, inline("\"sp ace/t\\tab'é.md\"", "x\n")},
	} {
		t.Run(name, func(t *testing.T) {
			fake, drv := newFake(t)
			seed := cloneOf(t, fake)
			base := seed.commit(seed.head, "before\n", tc.before, 1700000000, "+0000")
			gittest.Run(t, seed.dir, "push", "--quiet", gitcli.FileURL(fake.Dir()), base+":refs/heads/main")
			host := githost.New(drv)
			l := &local{t: t, dir: mustClone(t, host), head: base}
			commit := l.commit(base, "after\n", tc.ops, 1700000100, "+0000")
			lacked := gittest.Run(t, l.dir, "rev-list", "--objects", "--missing=print", commit)

			res, err := host.Transact(t.Context(), githost.Transaction{
				Send:    &githost.Send{From: l.dir, Commit: commit},
				Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(base), New: githost.At(commit)}},
			})
			if err != nil || res.Outcome != githost.Applied || res.Written != commit {
				t.Fatalf("transact = %+v, %v; want applied, written %s", res, err, commit)
			}
			if n := fake.Count("POST " + fake.RepoPath("git", "trees")); n != 1 {
				t.Errorf("%d tree requests, want 1", n)
			}
			if got := gittest.Run(t, l.dir, "rev-list", "--objects", "--missing=print", commit); got != lacked {
				t.Errorf("the send fetched into the clone:\n%s\nwant\n%s", got, lacked)
			}
			gittest.Run(t, fake.Dir(), "fsck", "--strict")
		})
	}
}

// A commit with no parent has no tree to start from, so the one request names
// every file.
func TestGitHubSendsAWholeTreeWithNoParent(t *testing.T) {
	fake, drv := newFake(t)
	l := cloneOf(t, fake)
	commit := l.commit("", "root\n", inline("a/b.md", "b\n")+inline("c.md", "c\n"), 1700000000, "+0000")
	res, err := githost.New(drv).Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: "refs/heads/other", Old: githost.Absent(), New: githost.At(commit)}},
	})
	if err != nil || res.Outcome != githost.Applied || res.Written != commit {
		t.Fatalf("transact = %+v, %v", res, err)
	}
	if n := fake.Count("POST " + fake.RepoPath("git", "trees")); n != 1 {
		t.Errorf("%d tree requests, want 1", n)
	}
}

func TestGitHubTraceGivesTheStatus(t *testing.T) {
	fake := gittest.SeededFakeGitHub(t)
	var statuses []int
	drv := fake.Driver(func(e githost.Event) { statuses = append(statuses, e.Status) })
	fake.ReplyNext("GET "+fake.RepoPath(), gittest.Reply{Status: 429, Header: header("Retry-After", "0")})
	if _, err := githost.New(drv).RepoInfo(t.Context()); err != nil {
		t.Fatal(err)
	}
	fake.Close()
	if _, err := githost.New(drv).RepoInfo(t.Context()); err == nil {
		t.Error("a closed host answered")
	}
	if want := []int{429, 200, 0}; !slices.Equal(statuses, want) {
		t.Errorf("statuses = %v, want %v", statuses, want)
	}
}

func TestGitHubTransactSendsACommitChain(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	l := cloneOf(t, fake)
	first := l.commit(l.head, "one\n", inline("one.md", "1\n"), 1700000000, "+0000")
	second := l.commit(first, "two\n", inline("two.md", "2\n"), 1700000100, "-0500")
	res, err := host.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: second},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(second)}},
	})
	if err != nil || res.Outcome != githost.Applied || res.Written != second {
		t.Fatalf("transact = %+v, %v", res, err)
	}
	if n := fake.Count("POST " + fake.RepoPath("git", "commits")); n != 2 {
		t.Errorf("%d commit uploads, want 2", n)
	}
	if n := fake.Count("POST " + fake.RepoPath("git", "trees")); n != 2 {
		t.Errorf("%d tree requests, want one for each commit", n)
	}
	gittest.Run(t, fake.Dir(), "fsck", "--strict")
}

func TestGitHubTransactSkipsAnUploadedCommitsAncestorsTheHostHas(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	l := cloneOf(t, fake)
	commit := l.commit(l.head, "one\n", inline("one.md", "1\n"), 1700000000, "+0000")
	update := githost.RefUpdate{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}
	res, err := host.Transact(t.Context(), githost.Transaction{Send: &githost.Send{From: l.dir, Commit: commit}, Updates: []githost.RefUpdate{update}})
	if err != nil || res.Outcome != githost.Applied {
		t.Fatalf("transact = %+v, %v", res, err)
	}
	if n := fake.Count("POST " + fake.RepoPath("git", "commits")); n != 1 {
		t.Errorf("%d commit uploads, want 1: the host's head is not sent again", n)
	}
}

func TestGitHubReturnedCommitIDDiffers(t *testing.T) {
	faults := map[string]*githost.Fault{
		"reply delivered":        nil,
		"reply dropped by apply": ptr(githost.DropAfterApply()),
	}
	for name, f := range faults {
		t.Run(name, func(t *testing.T) {
			fake, drv := newFake(t)
			host := githost.New(drv)
			l := cloneOf(t, fake)
			ctx := t.Context()
			lock := "refs/locks/doc"
			id, _, err := host.CreateCommit(ctx, githost.CommitSpec{Message: "l\n", Author: githost.Signature{Name: "a", Email: "a@example.com"}})
			if err != nil {
				t.Fatal(err)
			}
			if res, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: lock, Old: githost.Absent(), New: githost.At(id)}}}); err != nil || res.Outcome != githost.Applied {
				t.Fatal(res, err)
			}
			commit := l.commit(l.head, "content\n", inline("a.md", "a\n"), 1700000000, "+0000")
			fake.ReturnDifferentCommitID(10)
			if f != nil {
				fake.Inject(*f)
			}
			res, err := host.Transact(ctx, githost.Transaction{
				Send: &githost.Send{From: l.dir, Commit: commit},
				Updates: []githost.RefUpdate{
					{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)},
					{Name: lock, Old: githost.At(id), New: githost.Absent()},
				},
			})
			if err != nil || res.Outcome != githost.Applied {
				t.Fatalf("transact = %+v, %v; want applied", res, err)
			}
			if res.Written == "" || res.Written == commit {
				t.Fatalf("written = %q; want the host's id, not the local %s", res.Written, commit)
			}
			branch := gittest.Run(t, fake.Dir(), "rev-parse", "refs/heads/main")
			if branch != res.Written {
				t.Errorf("branch = %s, want the returned %s", branch, res.Written)
			}
			if got := res.Refs[0]; got.Outcome != githost.RefApplied || got.Observed.ID() != res.Written {
				t.Errorf("branch result = %+v", got)
			}
			if got := res.Refs[1]; got.Outcome != githost.RefApplied || !got.Observed.IsAbsent() {
				t.Errorf("lock result = %+v", got)
			}
			if out, err := gittest.RunErr(t, fake.Dir(), "rev-parse", "--verify", "--quiet", lock); err == nil {
				t.Errorf("the lock is still at %s", out)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestGitHubReturnedCommitIDDiffersAndTheWriteIsRetried(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	l := cloneOf(t, fake)
	commit := l.commit(l.head, "content\n", inline("a.md", "a\n"), 1700000000, "+0000")
	fake.ReturnDifferentCommitID(10)
	fake.Inject(githost.DropBeforeApply())
	res, err := host.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
	})
	if err != nil || res.Outcome != githost.Applied || res.Cost.TransportRetries != 1 {
		t.Fatalf("transact = %+v, %v; want applied after one retry", res, err)
	}
	if got := gittest.Run(t, fake.Dir(), "rev-parse", "refs/heads/main"); got != res.Written || got == commit {
		t.Errorf("branch = %s, written %s, local %s", got, res.Written, commit)
	}
}

func TestGitHubAnAlteredBlobOrTreeIsRefused(t *testing.T) {
	for _, kind := range []string{"blobs", "trees"} {
		t.Run(kind, func(t *testing.T) {
			fake, drv := newFake(t)
			host := githost.New(drv)
			l := cloneOf(t, fake)
			commit := l.commit(l.head, "content\n", inline("a.md", "a\n"), 1700000000, "+0000")
			fake.CorruptNext(kind, 1)
			res, err := host.Transact(t.Context(), githost.Transaction{
				Send:    &githost.Send{From: l.dir, Commit: commit},
				Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
			})
			wantCode(t, err, "UPSTREAM_REJECTED")
			if res.Outcome != 0 {
				t.Errorf("outcome = %s, want none", res.Outcome)
			}
			if fake.Count("POST /graphql") != 0 {
				t.Error("a ref update was sent after an object the host altered")
			}
			if got := gittest.Run(t, fake.Dir(), "rev-parse", "refs/heads/main"); got != l.head {
				t.Errorf("main moved to %s", got)
			}
		})
	}
}

func TestGitHubApplyThenDropIsApplied(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	ctx := t.Context()
	id, _, err := host.CreateCommit(ctx, githost.CommitSpec{Message: "l\n", Author: githost.Signature{Name: "a", Email: "a@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	fake.Inject(githost.DropAfterApply())
	res, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: "refs/locks/doc", Old: githost.Absent(), New: githost.At(id)}}})
	if err != nil || res.Outcome != githost.Applied || res.Cost.TransportRetries != 0 {
		t.Errorf("transact = %+v, %v; want applied", res, err)
	}
}

func TestGitHubUntypedFailureIsReadBack(t *testing.T) {
	_, drv := newFake(t)
	host := githost.New(drv)
	ctx := t.Context()
	sig := githost.Signature{Name: "a", Email: "a@example.com"}
	mk := func(m string) string {
		id, _, err := host.CreateCommit(ctx, githost.CommitSpec{Message: m, Author: sig})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b := mk("a\n"), mk("b\n")
	create := func(id string) {
		if res, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: "refs/locks/doc", Old: githost.Absent(), New: githost.At(id)}}}); err != nil || res.Outcome != githost.Applied {
			t.Fatal(res, err)
		}
	}
	create(a)
	// Our expectation is stale: GitHub answers the untyped error, and the
	// read-back finds a third value, which is a lost race and not retried.
	res, err := host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: "refs/locks/doc", Old: githost.Absent(), New: githost.At(b)}}})
	if err != nil || res.Outcome != githost.Lost || res.Cost.TransportRetries != 0 {
		t.Errorf("transact = %+v, %v; want lost with no retry", res, err)
	}
}

func TestGitHubGraphQLRateLimitIsNotReadBack(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	id, _, err := host.CreateCommit(ctx, githost.CommitSpec{Message: "l\n", Author: githost.Signature{Name: "a", Email: "a@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	before := fake.Count("GET " + fake.RepoPath("git", "matching-refs"))
	fake.ReplyNext("POST /graphql", gittest.Reply{Status: 200, Body: `{"errors":[{"message":"You have exceeded a secondary rate limit and have been temporarily blocked"}]}`})
	start := time.Now()
	_, err = host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: "refs/locks/doc", Old: githost.Absent(), New: githost.At(id)}}})
	wantCode(t, err, "RATE_LIMITED")
	if p := fault.Payload(err); p.RetryAfter != "1m" {
		t.Errorf("retry after = %q, want 1m", p.RetryAfter)
	}
	if time.Since(start) > time.Second {
		t.Errorf("took %s: the wait of 60s is past the deadline and must return at once", time.Since(start))
	}
	if n := fake.Count("GET "+fake.RepoPath("git", "matching-refs")) - before; n != 0 {
		t.Errorf("a rate limited updateRefs was read back (%d reads)", n)
	}
}

func TestGitHubPermissionRefusalIsFinal(t *testing.T) {
	fake, drv := newFake(t)
	host := githost.New(drv)
	ctx := t.Context()
	id, _, err := host.CreateCommit(ctx, githost.CommitSpec{Message: "l\n", Author: githost.Signature{Name: "a", Email: "a@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	before := fake.Count("GET " + fake.RepoPath("git", "matching-refs"))
	fake.Inject(githost.Refuse(fault.CodePermissionDenied.New("no", "")))
	_, err = host.Transact(ctx, githost.Transaction{Updates: []githost.RefUpdate{{Name: "refs/locks/doc", Old: githost.Absent(), New: githost.At(id)}}})
	wantCode(t, err, "PERMISSION_DENIED")
	if n := fake.Count("GET "+fake.RepoPath("git", "matching-refs")) - before; n != 0 {
		t.Errorf("a refusal was read back (%d reads)", n)
	}
}

func TestGitHubRequestTimeouts(t *testing.T) {
	// A blob over 256 KiB gets one second more than a read does.
	big := make([]byte, 300<<10)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	bigText := string(bytes.ToValidUTF8(big, []byte("x")))

	t.Run("an object upload may outlast RequestTimeout", func(t *testing.T) {
		fake, drv := newFake(t)
		drv.SetRequestTimeout(300 * time.Millisecond)
		l := cloneOf(t, fake)
		commit := l.commit(l.head, "big\n", inline("big.md", bigText), 1700000000, "+0000")
		fake.Delay("POST "+fake.RepoPath("git", "blobs"), 700*time.Millisecond)
		_, usage, err := drv.Transact(t.Context(), githost.Transaction{
			Send:    &githost.Send{From: l.dir, Commit: commit},
			Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
		})
		if err != nil {
			t.Fatalf("transact = %v; want the slow upload to finish within its size budget", err)
		}
		if usage.Writes == 0 {
			t.Error("no writes counted")
		}
	})
	t.Run("a small upload may not", func(t *testing.T) {
		fake, drv := newFake(t)
		drv.SetRequestTimeout(300 * time.Millisecond)
		fake.Delay("POST "+fake.RepoPath("git", "blobs"), 700*time.Millisecond)
		start := time.Now()
		if _, err := drv.ProbeWrite(t.Context()); err == nil || time.Since(start) > 600*time.Millisecond {
			t.Errorf("probe = %v after %s; want a failure at the request timeout", err, time.Since(start))
		}
	})
	t.Run("an upload past its size budget is cut off", func(t *testing.T) {
		fake, drv := newFake(t)
		drv.SetRequestTimeout(300 * time.Millisecond)
		l := cloneOf(t, fake)
		commit := l.commit(l.head, "big\n", inline("big.md", bigText), 1700000000, "+0000")
		fake.Delay("POST "+fake.RepoPath("git", "blobs"), 3*time.Second)
		start := time.Now()
		_, _, err := drv.Transact(t.Context(), githost.Transaction{
			Send:    &githost.Send{From: l.dir, Commit: commit},
			Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
		})
		if err == nil || time.Since(start) > 2*time.Second {
			t.Errorf("transact = %v after %s; want a failure at the 1.3s budget", err, time.Since(start))
		}
		if fake.Count("POST /graphql") != 0 {
			t.Error("a ref update followed a failed upload")
		}
	})
	t.Run("a ref update is cut off", func(t *testing.T) {
		fake, drv := newFake(t)
		drv.SetRequestTimeout(300 * time.Millisecond)
		fake.Delay("POST /graphql", 700*time.Millisecond)
		start := time.Now()
		_, _, err := drv.Transact(t.Context(), githost.Transaction{Updates: []githost.RefUpdate{{
			Name: "refs/locks/doc", Old: githost.Absent(), New: githost.At("1111111111111111111111111111111111111111"),
		}}})
		if err == nil || time.Since(start) > 600*time.Millisecond {
			t.Errorf("update = %v after %s; want a failure at the request timeout", err, time.Since(start))
		}
	})
	t.Run("a read is cut off", func(t *testing.T) {
		fake, drv := newFake(t)
		drv.SetRequestTimeout(300 * time.Millisecond)
		fake.Delay("GET "+fake.RepoPath("git", "matching-refs"), 700*time.Millisecond)
		start := time.Now()
		_, _, err := drv.ReadRefs(t.Context(), []string{"refs/heads/main"})
		if err == nil || time.Since(start) > 600*time.Millisecond {
			t.Errorf("read = %v after %s; want a failure at the request timeout", err, time.Since(start))
		}
	})
}

func TestGitHubBlobBodyIsEncodedAsItIsSent(t *testing.T) {
	// Sizes either side of the encoder's chunk and of base64's padding.
	for _, n := range []int{0, 1, 2, 3, 48<<10 - 1, 48 << 10, 48<<10 + 1, 200000} {
		fake, drv := newFake(t)
		l := cloneOf(t, fake)
		content := make([]byte, n)
		if _, err := rand.Read(content); err != nil {
			t.Fatal(err)
		}
		commit := l.commit(l.head, "blob\n", fmt.Sprintf("M 100644 inline b.bin\ndata %d\n%s\n", n, content), 1700000000, "+0000")
		_, _, err := drv.Transact(t.Context(), githost.Transaction{
			Send:    &githost.Send{From: l.dir, Commit: commit},
			Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
		})
		if err != nil {
			t.Errorf("%d bytes: %v", n, err)
			continue
		}
		if got := gittest.Run(t, fake.Dir(), "rev-parse", "refs/heads/main:b.bin"); got != gittest.Run(t, l.dir, "rev-parse", commit+":b.bin") {
			t.Errorf("%d bytes: blob stored as %s", n, got)
		}
	}
}

func TestGitHubSendsASubmodule(t *testing.T) {
	fake, drv := newFake(t)
	l := cloneOf(t, fake)
	commit := l.commit(l.head, "sub\n", inline("new.md", "new\n")+"M 160000 "+l.head+" vendor/lib\n", 1700000000, "+0000")
	written, _, err := drv.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
	})
	if err != nil || written != commit {
		t.Fatalf("transact = %s, %v; want %s", written, err, commit)
	}
	want := "160000 commit " + l.head + "\tvendor/lib"
	if got := gittest.Run(t, fake.Dir(), "ls-tree", "refs/heads/main", "vendor/lib"); got != want {
		t.Errorf("submodule stored as %q, want %q", got, want)
	}
}

func TestGitHubRefusesWhatTheAPICannotCarry(t *testing.T) {
	const author = "author A <a@example.com> 1700000000 +0000\n"
	const committer = "committer C <c@example.com> 1700000000 +0000\n"
	for name, tc := range map[string]struct {
		// rest follows the tree and parent lines of a raw commit object.
		rest, says string
	}{
		"signed":                  {author + committer + "gpgsig -----BEGIN PGP SIGNATURE-----\n \n abc\n -----END PGP SIGNATURE-----\n\nm\n", "header gpgsig"},
		"Latin-1 with a header":   {author + committer + "encoding ISO-8859-1\n\ncaf\xe9\n", "header encoding"},
		"Latin-1 message":         {author + committer + "\ncaf\xe9\n", "UTF-8"},
		"Latin-1 name":            {"author Ren\xe9 <a@example.com> 1700000000 +0000\n" + committer + "\nm\n", "UTF-8"},
		"negative zero offset":    {"author A <a@example.com> 1700000000 -0000\n" + committer + "\nm\n", "differently"},
		"a name with extra space": {"author A  <a@example.com> 1700000000 +0000\n" + committer + "\nm\n", "differently"},
	} {
		t.Run(name, func(t *testing.T) {
			fake, drv := newFake(t)
			l := cloneOf(t, fake)
			tree := gittest.Run(t, l.dir, "rev-parse", l.head+"^{tree}")
			commit := gittest.RunInput(t, l.dir, "tree "+tree+"\nparent "+l.head+"\n"+tc.rest, "hash-object", "-t", "commit", "-w", "--stdin")
			wantRefusedBeforeAnyWrite(t, fake, drv, l, commit, tc.says)
		})
	}
	t.Run("a file name that is not UTF-8", func(t *testing.T) {
		fake, drv := newFake(t)
		l := cloneOf(t, fake)
		commit := l.commit(l.head, "name\n", inline(`"caf\351.md"`, "x\n"), 1700000000, "+0000")
		wantRefusedBeforeAnyWrite(t, fake, drv, l, commit, "UTF-8")
	})
	t.Run("a deleted name that is not UTF-8, in the second commit", func(t *testing.T) {
		fake, drv := newFake(t)
		l := cloneOf(t, fake)
		l.head = l.commit(l.head, "name\n", inline(`"caf\351.md"`, "x\n"), 1700000000, "+0000")
		gittest.Run(t, l.dir, "push", "--quiet", gitcli.FileURL(fake.Dir()), l.head+":refs/heads/main")
		first := l.commit(l.head, "fine\n", inline("a.md", "a\n"), 1700000100, "+0000")
		wantRefusedBeforeAnyWrite(t, fake, drv, l, l.commit(first, "delete\n", `D "caf\351.md"`+"\n", 1700000200, "+0000"), "UTF-8")
	})
}

func wantRefusedBeforeAnyWrite(t *testing.T, fake *gittest.FakeGitHub, drv *githost.GitHub, l *local, commit, says string) {
	t.Helper()
	_, _, err := drv.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
	})
	refused, ok := errors.AsType[*githost.RefusedError](err)
	if !ok {
		t.Fatalf("error = %v, want a refusal", err)
	}
	wantCode(t, refused.Err, "UPSTREAM_REJECTED")
	if !strings.Contains(err.Error(), says) {
		t.Errorf("error = %v, want it to say %q", err, says)
	}
	if n := fake.Count("POST "); n != 0 {
		t.Errorf("%d requests before a refusal the local repository decides", n)
	}
}

func TestGitHubClockIgnoresAnEarlierResponseArrivingLate(t *testing.T) {
	_, drv := newFake(t)
	now := time.Now()
	read := func() time.Time {
		t.Helper()
		got, err := drv.Clock(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	drv.NoteDate(epoch.Add(5*time.Second), now)
	drv.NoteDate(epoch.Add(4*time.Second), now)
	if got := read(); !got.Equal(epoch.Add(5 * time.Second)) {
		t.Errorf("clock = %v, want the later Date", got)
	}
	// Once the stored Date is too old to read, the host's clock is followed
	// wherever it is.
	drv.NoteDate(epoch, now.Add(3*time.Second))
	if got := read(); !got.Equal(epoch) {
		t.Errorf("clock = %v, want the newer response's Date", got)
	}
}

func TestGitHubReadRefsBoundsItsRequestsInFlight(t *testing.T) {
	fake, drv := newFake(t)
	var names []string
	for i := range 20 {
		names = append(names, "refs/locks/n"+strconv.Itoa(i))
	}
	fake.Delay("GET "+fake.RepoPath("git", "matching-refs"), 200*time.Millisecond)
	start := time.Now()
	got, usage, err := drv.ReadRefs(t.Context(), names)
	if err != nil || len(got) != len(names) || usage.Requests != len(names) {
		t.Fatalf("read refs = %d refs, %+v, %v", len(got), usage, err)
	}
	// Twenty reads of 200ms, eight at a time, take three rounds.
	if took := time.Since(start); took < 600*time.Millisecond || took > 2*time.Second {
		t.Errorf("took %s, want about 600ms", took)
	}
}

func TestGitHubReadBlobFailsOnARefusedRequest(t *testing.T) {
	fake, drv := newFake(t)
	fake.ReplyNext("GET "+fake.RepoPath("contents"), gittest.Reply{Status: 422, Body: `{"message":"Validation Failed"}`})
	_, ok, err := drv.ReadBlob(t.Context(), "1111111111111111111111111111111111111111", "a.md")
	refused, isRefused := errors.AsType[*githost.RefusedError](err)
	if ok || !isRefused {
		t.Fatalf("read blob = %t, %v; want a refusal, not a missing blob", ok, err)
	}
	wantCode(t, refused.Err, "UPSTREAM_REJECTED")
}

// GitHub redirects a renamed repository, and a redirect sends the body again.
func TestGitHubFollowsARedirectedUpload(t *testing.T) {
	fake, drv := newFake(t)
	l := cloneOf(t, fake)
	commit := l.commit(l.head, "content\n", inline("a.md", "a\n"), 1700000000, "+0000")
	blobs := fake.RepoPath("git", "blobs")
	fake.ReplyNext("POST "+blobs, gittest.Reply{Status: http.StatusTemporaryRedirect, Header: header("Location", blobs)})
	_, _, err := drv.Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
	})
	if err != nil {
		t.Fatalf("transact = %v; want the upload to follow the redirect", err)
	}
	if n := fake.Count("POST " + blobs); n != 2 {
		t.Errorf("%d blob requests, want the redirected one and its repeat", n)
	}
}

// A 301, 302, or 303 would deliver a create as a read.
func TestGitHubRefusesARedirectThatChangesTheMethod(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			fake, drv := newFake(t)
			l := cloneOf(t, fake)
			commit := l.commit(l.head, "content\n", inline("a.md", "a\n"), 1700000000, "+0000")
			blobs := fake.RepoPath("git", "blobs")
			const moved = "/repositories/1/git/blobs"
			fake.ReplyNext("POST "+blobs, gittest.Reply{Status: status, Header: header("Location", moved)})
			res, err := githost.New(drv).Transact(t.Context(), githost.Transaction{
				Send:    &githost.Send{From: l.dir, Commit: commit},
				Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
			})
			wantCode(t, err, "UPSTREAM_REJECTED")
			if err == nil || !strings.Contains(err.Error(), fake.APIURL()+moved) {
				t.Errorf("error = %v, want it to name the new location", err)
			}
			if n := fake.Count("POST " + blobs); n != 1 {
				t.Errorf("%d blob requests, want 1", n)
			}
			if n := fake.Count("GET " + moved); n != 0 {
				t.Errorf("the redirect was followed %d times", n)
			}
			if res.Cost.HostWrites != 0 {
				t.Errorf("a create that never ran counted %d writes", res.Cost.HostWrites)
			}
		})
	}
}

func TestGitHubStopsARedirectLoop(t *testing.T) {
	fake, drv := newFake(t)
	blobs := fake.RepoPath("git", "blobs")
	for range 12 {
		fake.ReplyNext("POST "+blobs, gittest.Reply{Status: http.StatusTemporaryRedirect, Header: header("Location", blobs)})
	}
	if _, err := drv.ProbeWrite(t.Context()); err == nil {
		t.Fatal("a redirect loop succeeded")
	}
	if n := fake.Count("POST " + blobs); n != 10 {
		t.Errorf("%d requests, want the loop stopped at 10", n)
	}
}

// objectPosts counts the object creates the fake received.
func objectPosts(fake *gittest.FakeGitHub) int {
	return fake.Count("POST " + fake.RepoPath("git"))
}

// A retry goes on from where the last attempt stopped: one create for each of
// the three blobs, the tree, and the commit, and one more for a create that a
// rate limit turned away.
func TestGitHubRetryDoesNotUploadAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		fail  func(*gittest.FakeGitHub)
		posts int
	}{
		"rate limited at the tree": {func(f *gittest.FakeGitHub) {
			f.ReplyNext("POST "+f.RepoPath("git", "trees"), gittest.Reply{Status: 429, Header: header("Retry-After", "0")})
		}, 6},
		"rate limited at the commit": {func(f *gittest.FakeGitHub) {
			f.ReplyNext("POST "+f.RepoPath("git", "commits"), gittest.Reply{Status: 429, Header: header("Retry-After", "0")})
		}, 6},
		"ref update dropped": {func(f *gittest.FakeGitHub) { f.Inject(githost.DropBeforeApply()) }, 5},
		"ref update dropped, under another commit id": {func(f *gittest.FakeGitHub) {
			f.ReturnDifferentCommitID(1)
			f.Inject(githost.DropBeforeApply())
		}, 5},
	} {
		t.Run(name, func(t *testing.T) {
			fake, drv := newFake(t)
			l := cloneOf(t, fake)
			commit := l.commit(l.head, "three\n", inline("a.md", "a\n")+inline("b.md", "b\n")+inline("c.md", "c\n"), 1700000000, "+0000")
			tc.fail(fake)
			res, err := githost.New(drv).Transact(t.Context(), githost.Transaction{
				Send:    &githost.Send{From: l.dir, Commit: commit},
				Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
			})
			if err != nil || res.Outcome != githost.Applied || res.Cost.TransportRetries != 1 {
				t.Fatalf("transact = %+v, %v; want applied after one retry", res, err)
			}
			if got := gittest.Run(t, fake.Dir(), "rev-parse", "refs/heads/main"); got != res.Written {
				t.Errorf("main = %s, want the written %s", got, res.Written)
			}
			if n := objectPosts(fake); n != tc.posts {
				t.Errorf("%d object creates, want %d", n, tc.posts)
			}
			// The objects, and the ref update sent once or twice.
			if want := 5 + fake.Count("POST /graphql"); res.Cost.HostWrites != want {
				t.Errorf("host writes = %d, want %d", res.Cost.HostWrites, want)
			}
		})
	}
}

// A host that lost the objects it confirmed refuses once, and the next send
// uploads them again.
func TestGitHubUploadsAgainWhatTheHostLost(t *testing.T) {
	for name, child := range map[string]bool{"the ref update is refused": false, "a create is refused": true} {
		t.Run(name, func(t *testing.T) {
			fake, drv := newFake(t)
			host := githost.New(drv)
			l := cloneOf(t, fake)
			send := func(commit string) (githost.Result, error) {
				return host.Transact(t.Context(), githost.Transaction{
					Send:    &githost.Send{From: l.dir, Commit: commit},
					Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
				})
			}
			// The objects are uploaded, no ref comes to hold them, and the
			// host removes them.
			commit := l.commit(l.head, "one\n", inline("a.md", "a\n"), 1700000000, "+0000")
			fake.Inject(githost.Refuse(fault.CodePermissionDenied.New("no", "")))
			_, err := send(commit)
			wantCode(t, err, "PERMISSION_DENIED")
			gittest.Run(t, fake.Dir(), "prune", "--expire=now")

			if child {
				// Its tree names a blob the host no longer holds.
				commit = l.commit(commit, "two\n", inline("b.md", "b\n"), 1700000100, "+0000")
			}
			_, err = send(commit)
			wantCode(t, err, "UPSTREAM_REJECTED")
			if updates := fake.Count("POST /graphql"); child != (updates == 1) {
				t.Errorf("%d ref updates, so the wrong request was refused", updates)
			}
			res, err := send(commit)
			if err != nil || res.Outcome != githost.Applied {
				t.Fatalf("the next send = %+v, %v; want applied", res, err)
			}
			gittest.Run(t, fake.Dir(), "fsck", "--strict")
		})
	}
}

func TestGitHubSendOfAMissingCommitIsALocalFailure(t *testing.T) {
	fake, drv := newFake(t)
	l := cloneOf(t, fake)
	missing := strings.Repeat("1", 40)
	res, err := githost.New(drv).Transact(t.Context(), githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: missing},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(missing)}},
	})
	if unsent, ok := errors.AsType[*githost.NotSentError](err); !ok || !unsent.Local {
		t.Errorf("error = %v, want a local failure that sent nothing", err)
	}
	if n := len(fake.Requests()); n != 0 || res.Cost.TransportRetries != 0 {
		t.Errorf("%d requests, cost %+v; want none and no retry", n, res.Cost)
	}
}

// Nothing moved when an upload or the repository read before the ref update
// fails, so neither is read back.
func TestGitHubFailureBeforeTheRefUpdateIsNotReadBack(t *testing.T) {
	for name, route := range map[string]func(*gittest.FakeGitHub) string{
		"upload":          func(f *gittest.FakeGitHub) string { return "POST " + f.RepoPath("git", "blobs") },
		"repository read": func(f *gittest.FakeGitHub) string { return "GET " + f.RepoPath() },
	} {
		t.Run(name, func(t *testing.T) {
			fake, drv := newFake(t)
			l := cloneOf(t, fake)
			commit := l.commit(l.head, "content\n", inline("a.md", "a\n"), 1700000000, "+0000")
			for range 4 {
				fake.ReplyNext(route(fake), gittest.Reply{Status: http.StatusBadGateway, Body: "bad gateway"})
			}
			res, err := githost.New(drv).Transact(t.Context(), githost.Transaction{
				Send:    &githost.Send{From: l.dir, Commit: commit},
				Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
			})
			wantCode(t, err, "UPSTREAM_ERROR")
			if res.Outcome != 0 || res.Cost.TransportRetries != 3 {
				t.Errorf("result = %+v, want no outcome after three retries", res)
			}
			if n := fake.Count("GET " + fake.RepoPath("git", "matching-refs")); n != 0 {
				t.Errorf("%d read-backs, want none", n)
			}
		})
	}
}

func TestGitHubUploadCutOffByTheContext(t *testing.T) {
	fake, drv := newFake(t)
	l := cloneOf(t, fake)
	commit := l.commit(l.head, "content\n", inline("a.md", "a\n"), 1700000000, "+0000")
	fake.Delay("POST "+fake.RepoPath("git", "blobs"), time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, err := githost.New(drv).Transact(ctx, githost.Transaction{
		Send:    &githost.Send{From: l.dir, Commit: commit},
		Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(l.head), New: githost.At(commit)}},
	})
	if !errors.Is(err, context.DeadlineExceeded) || codeOf(err) != "" {
		t.Errorf("error = %v, want the context's, uncoded", err)
	}
	if n := fake.Count("GET " + fake.RepoPath("git", "matching-refs")); n != 0 {
		t.Errorf("%d read-backs, want none", n)
	}
}

func TestBase64ReaderReusesItsBuffer(t *testing.T) {
	src := make([]byte, 5<<20)
	if _, err := rand.Read(src); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 0, base64.StdEncoding.EncodedLen(len(src))+1)
	p := make([]byte, 7<<10)
	allocs := testing.AllocsPerRun(1, func() {
		r := githost.NewBase64Reader(src)
		out = out[:0]
		for {
			n, err := r.Read(p)
			out = append(out, p[:n]...)
			if err != nil {
				break
			}
		}
	})
	if string(out) != base64.StdEncoding.EncodeToString(src) {
		t.Error("the stream is not the base64 of the source")
	}
	// The reader and its one buffer, however many chunks the source takes.
	if allocs > 3 {
		t.Errorf("%v allocations for 107 chunks, want one buffer", allocs)
	}
}

// GitHubOptions.URLs names every URL that the driver sends a request to, and
// each of them is used.
func TestGitHubURLsNameEveryRequest(t *testing.T) {
	fake, _ := newFake(t)
	target, err := url.Parse(fake.APIURL())
	if err != nil {
		t.Fatal(err)
	}
	forward := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	opts := githost.GitHubOptions{Env: fake.Env(), APIURL: srv.URL, GitURL: srv.URL}
	d, err := githost.NewGitHub(t.Context(), fake.Owner(), fake.Repo(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.RepoInfo(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PushRule(t.Context(), "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if err := d.Clone(t.Context(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	urls, err := opts.URLs(fake.Owner(), fake.Repo())
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	for _, p := range paths {
		i := slices.IndexFunc(urls, func(u string) bool {
			rest, ok := strings.CutPrefix(srv.URL+p, u)
			return ok && (rest == "" || rest[0] == '/')
		})
		if i < 0 {
			t.Errorf("request to %s is under none of %q", p, urls)
			continue
		}
		used[urls[i]] = true
	}
	for _, u := range urls {
		if !used[u] {
			t.Errorf("no request went to %s", u)
		}
	}
	if _, err := (githost.GitHubOptions{}).URLs("bad name", "repo"); err == nil {
		t.Error("URLs took an invalid owner")
	}
}
