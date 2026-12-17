package githost_test

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

const mainRef = "refs/heads/" + gittest.Branch

func wantRule(t *testing.T, drv *githost.GitHub, ref string, want githost.PushVerdict, says ...string) {
	t.Helper()
	rule, err := githost.New(drv).PushRule(t.Context(), ref)
	if err != nil || rule.Verdict() != want {
		t.Fatalf("push rule = %s, %v; want %s", rule, err, want)
	}
	for _, s := range says {
		if !strings.Contains(rule.Reason(), s) {
			t.Errorf("reason %q does not say %q", rule.Reason(), s)
		}
	}
}

// push moves ref as the driver does, to an unsigned commit that descends from
// its head.
func push(t *testing.T, drv *githost.GitHub, ref string) (githost.Result, error) {
	t.Helper()
	host := githost.New(drv)
	head, ok, err := host.ReadRefCommit(t.Context(), ref)
	if err != nil || !ok {
		t.Fatalf("read %s = %t, %v", ref, ok, err)
	}
	next := mustCommit(t, host, githost.CommitSpec{Tree: head.Tree, Parents: []string{head.ID}, Message: "next\n", Author: sig})
	return host.Transact(t.Context(), githost.Transaction{Updates: []githost.RefUpdate{
		{Name: ref, Old: githost.At(head.ID), New: githost.At(next)},
	}})
}

// What each measured rule does to a push is what PushRule says of it, for an
// admin whose token can read the branch protection.
func TestGitHubPushRuleMatchesThePush(t *testing.T) {
	enforced := func(r gittest.ClassicRule) *gittest.ClassicRule { r.EnforceAdmins = true; return &r }
	rule := func(bypass string, kinds ...string) *gittest.Ruleset {
		return &gittest.Ruleset{ID: 7, Rules: kinds, Bypass: bypass}
	}
	deployments := func(environments ...string) *gittest.Ruleset {
		r := rule("never", "required_deployments")
		r.Environments = append([]string{}, environments...)
		return r
	}
	cases := []struct {
		name    string
		classic *gittest.ClassicRule
		ruleset *gittest.Ruleset
		says    string // of a blocked push; "" for one that lands
	}{
		{name: "none"},
		{name: "classic pull request with an approval", classic: enforced(gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{Approvals: 1}}), says: "pull request"},
		{name: "classic pull request with no approval", classic: enforced(gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{}}), says: "pull request"},
		{name: "classic status check", classic: enforced(gittest.ClassicRule{StatusChecks: &gittest.ClassicStatusChecks{Names: []string{"build"}}}), says: "status checks (build)"},
		{name: "classic signatures", classic: enforced(gittest.ClassicRule{Signatures: true}), says: "signed commits"},
		{name: "classic locked branch", classic: enforced(gittest.ClassicRule{Locked: true}), says: "locks the branch"},
		{name: "classic force push", classic: enforced(gittest.ClassicRule{})},
		{name: "classic linear history", classic: enforced(gittest.ClassicRule{LinearHistory: true})},
		{name: "classic conversation resolution", classic: enforced(gittest.ClassicRule{ConversationResolution: true})},
		{name: "classic pull request with an approval, not for admins", classic: &gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{Approvals: 1}}},
		{name: "classic pull request with no approval, not for admins", classic: &gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{}}},
		{name: "classic status check, not for admins", classic: &gittest.ClassicRule{StatusChecks: &gittest.ClassicStatusChecks{Names: []string{"build"}}}},
		{name: "classic signatures, not for admins", classic: &gittest.ClassicRule{Signatures: true}},
		{name: "classic locked branch, not for admins", classic: &gittest.ClassicRule{Locked: true}},
		{name: "ruleset pull request", ruleset: rule("never", "pull_request"), says: "requires a pull request"},
		{name: "ruleset status check", ruleset: rule("never", "required_status_checks"), says: "status checks"},
		{name: "ruleset signatures", ruleset: rule("never", "required_signatures"), says: "signed commits"},
		{name: "ruleset update", ruleset: rule("never", "update"), says: "restricts updates"},
		{name: "ruleset force push", ruleset: rule("never", "non_fast_forward")},
		{name: "ruleset deletion", ruleset: rule("never", "deletion")},
		{name: "ruleset linear history", ruleset: rule("never", "required_linear_history")},
		{name: "ruleset creation", ruleset: rule("never", "creation")},
		{name: "ruleset copilot review", ruleset: rule("never", "copilot_code_review")},
		{name: "ruleset code scanning", ruleset: rule("never", "code_scanning"), says: "code scanning results"},
		{name: "ruleset code coverage", ruleset: rule("never", "code_coverage"), says: "code coverage checks"},
		{name: "ruleset deployments", ruleset: deployments("staging", "production"), says: "successful deployment (staging, production)"},
		{name: "ruleset deployments, to no environment", ruleset: deployments()},
		{name: "ruleset pull request, always bypassed", ruleset: rule("always", "pull_request")},
		{name: "ruleset pull request, exempt", ruleset: rule("exempt", "pull_request")},
		{name: "ruleset status check, always bypassed", ruleset: rule("always", "required_status_checks")},
		{name: "ruleset status check, exempt", ruleset: rule("exempt", "required_status_checks")},
		{name: "ruleset pull request, bypassed for pull requests only", ruleset: rule("pull_requests_only", "pull_request"), says: "only through a pull request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, drv := newFake(t)
			if tc.classic != nil {
				fake.SetClassicRule(gittest.Branch, *tc.classic)
			}
			if tc.ruleset != nil {
				fake.AddRuleset(gittest.Branch, *tc.ruleset)
			}
			if tc.says == "" {
				wantRule(t, drv, mainRef, githost.VerdictAllowed)
				if res, err := push(t, drv, mainRef); err != nil || res.Outcome != githost.Applied {
					t.Errorf("push = %+v, %v; want it to land", res, err)
				}
				return
			}
			wantRule(t, drv, mainRef, githost.VerdictBlocked, tc.says)
			_, err := push(t, drv, mainRef)
			wantCode(t, err, "UPSTREAM_REJECTED")
			if err != nil && !strings.Contains(err.Error(), "Branch '"+mainRef+"' is protected: ") {
				t.Errorf("push error %v does not carry GitHub's reason", err)
			}
		})
	}
}

func TestGitHubPushRuleReadsTheProtectionOnlyWhenItMust(t *testing.T) {
	protection := func(fake *gittest.FakeGitHub) string {
		return "GET " + fake.RepoPath("branches", gittest.Branch, "protection")
	}
	fake, drv := newFake(t)
	fake.SetClassicRule(gittest.Branch, gittest.ClassicRule{Signatures: true, EnforceAdmins: true})
	wantRule(t, drv, mainRef, githost.VerdictBlocked)
	if n := fake.Count(protection(fake)); n != 0 {
		t.Errorf("a rule with a flag set read the protection %d times", n)
	}
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		fake, drv := newFake(t)
		fake.SetClassicRule(gittest.Branch, gittest.ClassicRule{EnforceAdmins: true})
		fake.ReplyNext(protection(fake), gittest.Reply{Status: status, Body: `{"message":"Resource not accessible by personal access token"}`})
		wantRule(t, drv, mainRef, githost.VerdictUnknown, "Resource not accessible")
	}
}

// Approvals stop a push, unless the rule names users who may bypass them.
func TestGitHubPushRuleOfApprovalsReadsWhoMayBypassThem(t *testing.T) {
	approvals := func(bypass ...string) gittest.ClassicRule {
		return gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{Approvals: 1, Bypass: bypass}, EnforceAdmins: true}
	}
	with := func(r gittest.ClassicRule, change func(*gittest.ClassicRule)) gittest.ClassicRule {
		change(&r)
		return r
	}
	const refusal = `{"message":"no reading"}`
	for _, tc := range []struct {
		name  string
		rule  gittest.ClassicRule
		reply *gittest.Reply // to the protection read, instead of the rule's
		want  githost.PushVerdict
		says  string
		reads int
	}{
		{"nobody named", approvals(), nil, githost.VerdictBlocked, "approvals (1)", 1},
		{"a user named", approvals("u"), nil, githost.VerdictUnknown, "names some who may bypass", 1},
		{"a user named, on a locked branch", with(approvals("u"), func(r *gittest.ClassicRule) { r.Locked = true }), nil, githost.VerdictBlocked, "locks the branch", 1},
		{"a user named, with signatures", with(approvals("u"), func(r *gittest.ClassicRule) { r.Signatures = true }), nil, githost.VerdictBlocked, "signed commits", 0},
		{"a user named, with a status check", with(approvals("u"), func(r *gittest.ClassicRule) {
			r.StatusChecks = &gittest.ClassicStatusChecks{Names: []string{"build"}}
		}), nil, githost.VerdictBlocked, "status checks (build)", 0},
		{"names refused with 403", approvals("u"), &gittest.Reply{Status: 403, Body: refusal}, githost.VerdictBlocked, "may not read whether its user may bypass that: HTTP 403: no reading", 1},
		{"names refused with 404", approvals("u"), &gittest.Reply{Status: 404, Body: refusal}, githost.VerdictBlocked, "may not read whether its user may bypass that: HTTP 404: no reading", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, drv := newFake(t)
			fake.SetClassicRule(gittest.Branch, tc.rule)
			protection := "GET " + fake.RepoPath("branches", gittest.Branch, "protection")
			if tc.reply != nil {
				fake.ReplyNext(protection, *tc.reply)
			}
			wantRule(t, drv, mainRef, tc.want, tc.says)
			if n := fake.Count(protection); n != tc.reads {
				t.Errorf("read the protection %d times, want %d", n, tc.reads)
			}
		})
	}
}

func TestGitHubPushRuleOfAClassicRuleThatIsUnclear(t *testing.T) {
	notAdmin, unsaid := map[string]bool{"admin": false, "push": true}, map[string]bool(nil)
	admin := map[string]bool{"admin": true}
	// With a flag unset for this reader, as refUpdateRule gives a rule that is
	// not enforced for admins.
	cases := []struct {
		name        string
		rule        gittest.ClassicRule
		permissions map[string]bool
		want        githost.PushVerdict
	}{
		{"pull request with a bypass", gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{Bypass: []string{"u"}}, EnforceAdmins: true}, admin, githost.VerdictUnknown},
		{"pull request with a bypass, not for admins", gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{Bypass: []string{"u"}}}, admin, githost.VerdictUnknown},
		{"pull request with an empty bypass", gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{Bypass: []string{}}, EnforceAdmins: true}, admin, githost.VerdictBlocked},
		{"bypass on a locked branch", gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{Bypass: []string{"u"}}, Locked: true, EnforceAdmins: true}, admin, githost.VerdictBlocked},
		{"push restrictions", gittest.ClassicRule{Restricted: true, EnforceAdmins: true}, admin, githost.VerdictUnknown},
		{"status checks that name none", gittest.ClassicRule{StatusChecks: &gittest.ClassicStatusChecks{}, EnforceAdmins: true}, admin, githost.VerdictUnknown},
		{"not for admins, read by a user who is not one", gittest.ClassicRule{Locked: true}, notAdmin, githost.VerdictUnknown},
		{"not for admins, with no permissions shown", gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{}}, unsaid, githost.VerdictUnknown},
		{"force push, read by a user who is not an admin", gittest.ClassicRule{}, notAdmin, githost.VerdictAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, drv := newFake(t)
			fake.SetClassicRule(gittest.Branch, tc.rule)
			fake.SetPermissions(tc.permissions)
			wantRule(t, drv, mainRef, tc.want)
		})
	}
}

func TestGitHubPushRuleOfRulesets(t *testing.T) {
	ruleset := func(fake *gittest.FakeGitHub) string { return "GET " + fake.RepoPath("rulesets", "7") }
	org := func(bypass string, kinds ...string) gittest.Ruleset {
		return gittest.Ruleset{ID: 7, Rules: kinds, Bypass: bypass, Organisation: "acme"}
	}
	for _, tc := range []struct {
		name   string
		rules  gittest.Ruleset
		status int // of the ruleset read, when it is refused
		want   githost.PushVerdict
		says   string
	}{
		{"organisation, never bypassed", org("never", "pull_request"), 0, githost.VerdictBlocked, "of acme"},
		{"organisation, always bypassed", org("always", "pull_request"), 0, githost.VerdictAllowed, ""},
		{"ruleset not found", org("never", "pull_request"), 404, githost.VerdictUnknown, "ruleset 7 requires a pull request"},
		{"ruleset not readable", org("never", "pull_request"), 403, githost.VerdictUnknown, "no reading"},
		{"bypass left out", org("", "pull_request"), 0, githost.VerdictUnknown, "does not say"},
		{"bypass of a new kind", org("sometimes", "pull_request"), 0, githost.VerdictUnknown, "does not say"},
		{"rule not measured", org("never", "merge_queue"), 0, githost.VerdictUnknown, "merge_queue"},
		{"rule not measured, always bypassed", org("always", "merge_queue"), 0, githost.VerdictAllowed, ""},
		{"rule not measured beside a blocking one", org("never", "merge_queue", "update"), 0, githost.VerdictBlocked, "restricts updates"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, drv := newFake(t)
			fake.AddRuleset(gittest.Branch, tc.rules)
			if tc.status != 0 {
				fake.ReplyNext(ruleset(fake), gittest.Reply{Status: tc.status, Body: `{"message":"no reading"}`})
			}
			wantRule(t, drv, mainRef, tc.want, tc.says)
		})
	}

	for _, kind := range []string{
		"merge_queue", "workflows", "code_quality", "license_compliance_scanning",
		"repository_create", "repository_delete", "repository_transfer", "repository_visibility",
		"required_deployments", // with no list of environments
		"a_type_to_come",
	} {
		t.Run("not measured: "+kind, func(t *testing.T) {
			fake, drv := newFake(t)
			fake.AddRuleset(gittest.Branch, org("never", kind))
			wantRule(t, drv, mainRef, githost.VerdictUnknown, strconv.Quote(kind))
		})
	}

	t.Run("each ruleset is read once, and a harmless one never", func(t *testing.T) {
		fake, drv := newFake(t)
		fake.AddRuleset(gittest.Branch, org("never", "pull_request", "deletion", "update"))
		fake.AddRuleset(gittest.Branch, gittest.Ruleset{ID: 8, Rules: []string{"deletion", "creation", "copilot_code_review"}, Bypass: "never"})
		wantRule(t, drv, mainRef, githost.VerdictBlocked, "requires a pull request", "restricts updates")
		if n := fake.Count("GET " + fake.RepoPath("rulesets")); n != 1 {
			t.Errorf("read rulesets %d times, want once", n)
		}
	})

	t.Run("every page of rules is read", func(t *testing.T) {
		fake, drv := newFake(t)
		fake.PageSize(1)
		fake.AddRuleset(gittest.Branch, org("never", "deletion", "creation", "update"))
		wantRule(t, drv, mainRef, githost.VerdictBlocked, "restricts updates")
		if n := fake.Count("GET " + fake.RepoPath("rules", "branches")); n != 3 {
			t.Errorf("read %d pages, want 3", n)
		}
	})
}

func TestGitHubPushRuleWhenTheRuleListIsRefused(t *testing.T) {
	const upgrade = `{"message":"Upgrade to GitHub Pro or make this repository public to enable this feature."}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   githost.PushVerdict
	}{
		{"the plan has no rulesets", 403, upgrade, githost.VerdictAllowed},
		{"another 403", 403, `{"message":"Resource not accessible by personal access token"}`, githost.VerdictUnknown},
		{"the plan's words with another status", 404, upgrade, githost.VerdictUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, drv := newFake(t)
			fake.ReplyNext("GET "+fake.RepoPath("rules", "branches"), gittest.Reply{Status: tc.status, Body: tc.body})
			wantRule(t, drv, mainRef, tc.want)
		})
	}
}

// What a rule does to a push that creates a branch is not measured, so a
// matching rule does not decide an absent branch.
func TestGitHubPushRuleOfAnAbsentBranchIsUnknown(t *testing.T) {
	fake, drv := newFake(t)
	fake.AddRuleset("new", gittest.Ruleset{ID: 7, Rules: []string{"pull_request"}, Bypass: "never"})
	wantRule(t, drv, "refs/heads/new", githost.VerdictUnknown, "does not exist")
}

func TestGitHubPushRuleOfABranchWithASlash(t *testing.T) {
	fake, drv := newFake(t)
	gittest.Run(t, fake.Dir(), "branch", "docs/a#b", gittest.Branch)
	fake.SetClassicRule("docs/a#b", gittest.ClassicRule{Locked: true, EnforceAdmins: true})
	fake.AddRuleset("docs/a#b", gittest.Ruleset{ID: 7, Rules: []string{"update"}, Bypass: "never"})
	// Both kinds block, so the reason names both.
	wantRule(t, drv, "refs/heads/docs/a#b", githost.VerdictBlocked, "locks the branch", "restricts updates")
}

func TestGitHubPushRuleVerdictsAcrossBothKinds(t *testing.T) {
	restricted := gittest.ClassicRule{Restricted: true, EnforceAdmins: true}
	for bypass, want := range map[string]githost.PushVerdict{"never": githost.VerdictBlocked, "always": githost.VerdictUnknown} {
		fake, drv := newFake(t)
		fake.SetClassicRule(gittest.Branch, restricted)
		fake.AddRuleset(gittest.Branch, gittest.Ruleset{ID: 7, Rules: []string{"update"}, Bypass: bypass})
		wantRule(t, drv, mainRef, want)
	}
}

// GraphQL can refuse one field and answer the rest, with null in its place.
// That null is not a branch with no rule.
func TestGitHubPushRuleWhenGraphQLIsRefused(t *testing.T) {
	const denied = `"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by personal access token"}]`
	const says = "GitHub refused the read of the branch protection on main: "
	for _, tc := range []struct {
		name  string
		reply gittest.Reply
		want  githost.PushVerdict
		says  string
	}{
		{"the rule alone", gittest.Reply{Status: 200, Body: `{"data":{"repository":{"ref":{"refUpdateRule":null}}},` + denied + `}`}, githost.VerdictBlocked, "restricts updates"},
		{"the whole answer", gittest.Reply{Status: 200, Body: `{"data":{"repository":null},` + denied + `}`}, githost.VerdictUnknown, says + "FORBIDDEN: Resource not accessible"},
		{"the request", gittest.Reply{Status: 403, Body: `{"message":"Resource not accessible by personal access token"}`}, githost.VerdictUnknown, says + "HTTP 403: Resource not accessible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, drv := newFake(t)
			fake.AddRuleset(gittest.Branch, gittest.Ruleset{ID: 7, Rules: []string{"update"}, Bypass: "never"})
			fake.ReplyNext("POST /graphql", tc.reply)
			wantRule(t, drv, mainRef, tc.want, tc.says)
		})
	}
}

// pushRuleReads are the requests a push rule read can make. Each sets the rules
// that lead to its request, and queues the reply to it.
var pushRuleReads = map[string]func(*gittest.FakeGitHub, gittest.Reply){
	"refUpdateRule": func(f *gittest.FakeGitHub, r gittest.Reply) { f.ReplyNext("POST /graphql", r) },
	"protection of a rule with approvals": func(f *gittest.FakeGitHub, r gittest.Reply) {
		f.SetClassicRule(gittest.Branch, gittest.ClassicRule{PullRequest: &gittest.ClassicPullRequest{Approvals: 1}, EnforceAdmins: true})
		f.ReplyNext("GET "+f.RepoPath("branches", gittest.Branch, "protection"), r)
	},
	"protection": func(f *gittest.FakeGitHub, r gittest.Reply) {
		f.SetClassicRule(gittest.Branch, gittest.ClassicRule{EnforceAdmins: true})
		f.ReplyNext("GET "+f.RepoPath("branches", gittest.Branch, "protection"), r)
	},
	"repository": func(f *gittest.FakeGitHub, r gittest.Reply) {
		f.SetClassicRule(gittest.Branch, gittest.ClassicRule{Locked: true})
		// The repository's path starts every other, so the protection read,
		// which comes first, needs a reply queued before it.
		f.ReplyNext("GET "+f.RepoPath("branches", gittest.Branch, "protection"),
			gittest.Reply{Status: 200, Body: `{"enforce_admins":{"enabled":false},"lock_branch":{"enabled":true}}`})
		f.ReplyNext("GET "+f.RepoPath(), r)
	},
	"rule list": func(f *gittest.FakeGitHub, r gittest.Reply) {
		f.ReplyNext("GET "+f.RepoPath("rules", "branches"), r)
	},
	"ruleset": func(f *gittest.FakeGitHub, r gittest.Reply) {
		f.AddRuleset(gittest.Branch, gittest.Ruleset{ID: 7, Rules: []string{"update"}, Bypass: "never"})
		f.ReplyNext("GET "+f.RepoPath("rulesets", "7"), r)
	},
}

func wantPushRuleError(t *testing.T, drv *githost.GitHub, code string) {
	t.Helper()
	rule, err := githost.New(drv).PushRule(t.Context(), mainRef)
	if codeOf(err) != code || rule != (githost.PushRule{}) {
		t.Errorf("push rule = %s, %v; want %s", rule, err, code)
	}
}

// A 200 reply that does not hold what was asked is an error: read as empty, it
// would pass for a branch with no rule.
func TestGitHubPushRuleUnreadableReplies(t *testing.T) {
	for read, bodies := range map[string][]string{
		"refUpdateRule":                       {`{"data":{"repository":{"ref":[]}}}`},
		"protection":                          {`[]`, `{}`},
		"protection of a rule with approvals": {`[]`, `{}`},
		"repository":                          {`[]`},
		"rule list":                           {`{}`},
		"ruleset":                             {`[]`},
	} {
		for _, body := range bodies {
			t.Run(read+" "+body, func(t *testing.T) {
				fake, drv := newFake(t)
				pushRuleReads[read](fake, gittest.Reply{Status: 200, Body: body})
				wantPushRuleError(t, drv, "UPSTREAM_ERROR")
			})
		}
	}
}

func TestGitHubPushRuleWhenTheRepositoryReadIsRefused(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		fake, drv := newFake(t)
		pushRuleReads["repository"](fake, gittest.Reply{Status: status, Body: `{"message":"no reading"}`})
		wantRule(t, drv, mainRef, githost.VerdictUnknown, "locks the branch", "except for admins")
	}
}

// A failure of the whole host is an error on every request of the read, never
// an answer.
func TestGitHubPushRuleHostFailures(t *testing.T) {
	for code, reply := range map[string]gittest.Reply{
		"AUTH_EXPIRED":   {Status: 401, Body: `{"message":"Bad credentials"}`},
		"UPSTREAM_ERROR": {Status: 502, Body: `bad gateway`},
		"RATE_LIMITED":   {Status: 403, Header: header("Retry-After", "3600"), Body: `{"message":"You have exceeded a secondary rate limit."}`},
	} {
		for read, answer := range pushRuleReads {
			t.Run(code+" on the "+read, func(t *testing.T) {
				fake, drv := newFake(t)
				answer(fake, reply)
				wantPushRuleError(t, drv, code)
			})
		}
	}

	t.Run("the host is down", func(t *testing.T) {
		fake, drv := newFake(t)
		fake.Close()
		wantPushRuleError(t, drv, "UPSTREAM_ERROR")
	})

	t.Run("a short rate limit is retried", func(t *testing.T) {
		fake, drv := newFake(t)
		pushRuleReads["rule list"](fake, gittest.Reply{Status: 429, Header: header("Retry-After", "0")})
		wantRule(t, drv, mainRef, githost.VerdictAllowed)
		if n := fake.Count("GET " + fake.RepoPath("rules", "branches")); n != 2 {
			t.Errorf("read the rule list %d times, want the limited read and its retry", n)
		}
	})

	t.Run("a repository the token cannot see", func(t *testing.T) {
		fake, drv := newFake(t)
		fake.Hide()
		_, err := githost.New(drv).PushRule(t.Context(), mainRef)
		wantCode(t, err, "NOT_FOUND")
	})
}

func TestGitHubPushRuleWritesNothing(t *testing.T) {
	fake, drv := newFake(t)
	fake.SetClassicRule(gittest.Branch, gittest.ClassicRule{Locked: true})
	fake.AddRuleset(gittest.Branch, gittest.Ruleset{ID: 7, Rules: []string{"update"}, Bypass: "always"})
	wantRule(t, drv, mainRef, githost.VerdictAllowed)
	posts := slices.DeleteFunc(fake.Requests(), func(r string) bool { return strings.HasPrefix(r, "GET ") })
	if !slices.Equal(posts, []string{"POST /graphql"}) {
		t.Errorf("requests that are not a GET: %v, want the one GraphQL query", posts)
	}
}
