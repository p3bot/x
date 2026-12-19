package githost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
)

// refUpdateRuleQuery reads the classic branch protection that applies to the
// viewer. Its viewerCanPush is true even where a push is refused.
const refUpdateRuleQuery = `query($owner:String!,$name:String!,$ref:String!){repository(owner:$owner,name:$name){ref(qualifiedName:$ref){refUpdateRule{requiredApprovingReviewCount requiredStatusCheckContexts requiresSignatures}}}}`

// refUpdateRule is the part of GraphQL's RefUpdateRule that stops a push.
type refUpdateRule struct {
	RequiredApprovingReviewCount int      `json:"requiredApprovingReviewCount"`
	RequiredStatusCheckContexts  []string `json:"requiredStatusCheckContexts"`
	RequiresSignatures           bool     `json:"requiresSignatures"`
}

// blocking names what the rule asks that a direct push cannot give.
func (r refUpdateRule) blocking() []string {
	var out []string
	if r.RequiredApprovingReviewCount > 0 {
		out = append(out, fmt.Sprintf("requires a pull request with approvals (%d)", r.RequiredApprovingReviewCount))
	}
	if len(r.RequiredStatusCheckContexts) > 0 {
		out = append(out, requiresChecks(r.RequiredStatusCheckContexts))
	}
	if r.RequiresSignatures {
		out = append(out, requiresSignatures)
	}
	return out
}

// onlyApprovals reports whether approvals are all that stops a push.
func (r refUpdateRule) onlyApprovals() bool {
	return r.RequiredApprovingReviewCount > 0 && len(r.RequiredStatusCheckContexts) == 0 && !r.RequiresSignatures
}

const requiresSignatures = "requires signed commits"

func requiresChecks(names []string) string {
	if len(names) == 0 {
		return "requires status checks"
	}
	return "requires status checks (" + strings.Join(names, ", ") + ")"
}

type enabledFlag struct {
	Enabled bool `json:"enabled"`
}

// protectionReply is the part of GET /branches/{branch}/protection that
// decides a push.
type protectionReply struct {
	EnforceAdmins        *enabledFlag `json:"enforce_admins"`
	RequiredStatusChecks *struct {
		Contexts []string `json:"contexts"`
	} `json:"required_status_checks"`
	RequiredPullRequestReviews *pullRequestReviews `json:"required_pull_request_reviews"`
	Restrictions               *struct{}           `json:"restrictions"`
	RequiredSignatures         enabledFlag         `json:"required_signatures"`
	LockBranch                 enabledFlag         `json:"lock_branch"`
}

type pullRequestReviews struct {
	Bypass struct {
		Users []json.RawMessage `json:"users"`
		Teams []json.RawMessage `json:"teams"`
		Apps  []json.RawMessage `json:"apps"`
	} `json:"bypass_pull_request_allowances"`
}

// namesBypass reports whether anyone may push without a pull request.
func (r *pullRequestReviews) namesBypass() bool {
	return r != nil && len(r.Bypass.Users)+len(r.Bypass.Teams)+len(r.Bypass.Apps) > 0
}

// judge sorts what the protection asks: blocking stops a push by anyone the
// protection is enforced for, and unclear may or may not.
func (p protectionReply) judge() (blocking, unclear []string) {
	if pr := p.RequiredPullRequestReviews; pr != nil {
		if pr.namesBypass() {
			unclear = append(unclear, "requires a pull request, and names some who may bypass that")
		} else {
			blocking = append(blocking, "requires a pull request")
		}
	}
	if c := p.RequiredStatusChecks; c != nil {
		// What a rule that names no check does to a push is not measured.
		if len(c.Contexts) == 0 && p.EnforceAdmins.Enabled {
			unclear = append(unclear, "requires status checks but names none")
		} else {
			blocking = append(blocking, requiresChecks(c.Contexts))
		}
	}
	if p.RequiredSignatures.Enabled {
		blocking = append(blocking, requiresSignatures)
	}
	if p.LockBranch.Enabled {
		blocking = append(blocking, "locks the branch")
	}
	if p.Restrictions != nil {
		unclear = append(unclear, "restricts who can push")
	}
	return blocking, unclear
}

// PushRule implements Driver. It reads the classic branch protection and the
// rulesets, which GitHub keeps and applies apart. A part of the answer that
// the token may not read is unknown, never allowed.
func (g *GitHub) PushRule(ctx context.Context, ref string) (PushRule, error) {
	branch := strings.TrimPrefix(ref, "refs/heads/")
	classic, exists, err := g.classicRule(ctx, ref, branch)
	if err != nil || !exists {
		return classic, err
	}
	rulesets, err := g.rulesetRule(ctx, branch)
	if err != nil {
		return PushRule{}, err
	}
	return strictest(classic, rulesets), nil
}

// classicRule judges the classic branch protection on ref. It reports false
// when the branch is not known to exist: its rules are then not judged, as
// what they do to a push that creates the branch is not measured.
func (g *GitHub) classicRule(ctx context.Context, ref, branch string) (PushRule, bool, error) {
	body, err := json.Marshal(map[string]any{
		"query": refUpdateRuleQuery, "variables": map[string]string{"owner": g.owner, "name": g.repo, "ref": ref},
	})
	if err != nil {
		return PushRule{}, false, err
	}
	reply, err := g.do(ctx, http.MethodPost, graphQLPath, body, g.requestTimeout, "")
	if err != nil {
		return PushRule{}, false, err
	}
	var r struct {
		Data struct {
			Repository struct {
				Ref *struct {
					RefUpdateRule *refUpdateRule `json:"refUpdateRule"`
				} `json:"ref"`
			} `json:"repository"`
		} `json:"data"`
	}
	parseErr := json.Unmarshal(reply.body, &r)
	found := r.Data.Repository.Ref
	if err := classifyGraphQL(reply, "repository", "read of the branch protection on "+branch, time.Now()); err != nil {
		if c, ok := errors.AsType[coded](err); ok && c.Code() == fault.CodePermissionDenied.String() {
			return PushUnknown(c.Error()), found != nil, nil
		}
		return PushRule{}, false, err
	}
	if parseErr != nil {
		return PushRule{}, false, fmt.Errorf("github: the branch protection reply is unreadable: %w", parseErr)
	}
	if found == nil {
		return PushUnknown("branch " + branch + " does not exist on GitHub, and whether its rules allow creating it is not known"), false, nil
	}
	if found.RefUpdateRule == nil {
		return PushAllowed(), true, nil
	}
	if blocking := found.RefUpdateRule.blocking(); len(blocking) > 0 {
		reason := protectionReason(branch, blocking)
		if !found.RefUpdateRule.onlyApprovals() {
			return PushBlocked(reason), true, nil
		}
		rule, err := g.approvalRule(ctx, branch, reason)
		return rule, true, err
	}
	rule, err := g.protection(ctx, branch)
	return rule, true, err
}

// approvalRule judges a classic rule whose refUpdateRule shows only approvals,
// for reason. Whether refUpdateRule shows them to a user who may bypass them is
// not measured, so a rule that names such users is unknown. A token that may
// not read the names still gets blocked, the likely answer.
func (g *GitHub) approvalRule(ctx context.Context, branch, reason string) (PushRule, error) {
	p, denied, err := g.readProtection(ctx, branch)
	if err != nil {
		return PushRule{}, err
	}
	if denied != "" {
		return PushBlocked(reason + ", and " + mayNotRead("whether its user may bypass that", denied)), nil
	}
	if !p.RequiredPullRequestReviews.namesBypass() {
		return PushBlocked(reason), nil
	}
	blocking, unclear := p.judge()
	if p.EnforceAdmins.Enabled && len(blocking) > 0 {
		return PushBlocked(protectionReason(branch, blocking)), nil
	}
	return unclearProtection(branch, unclear), nil
}

// readProtection reads the branch protection, or returns the host's words when
// it keeps that from the token. EnforceAdmins is set in a protection it read.
func (g *GitHub) readProtection(ctx context.Context, branch string) (p protectionReply, denied string, err error) {
	denied, err = g.readRule(ctx, g.repoPath("branches", url.PathEscape(branch), "protection"), "branch protection read", &p)
	if err != nil || denied != "" {
		return protectionReply{}, denied, err
	}
	if p.EnforceAdmins == nil {
		return protectionReply{}, "", errors.New("github: the branch protection reply does not say whether admins are held to it")
	}
	return p, "", nil
}

// protection judges a classic rule whose refUpdateRule shows nothing that
// stops a push: that also reads so for a pull request with no approvals, a
// locked branch, and a rule not enforced for an admin.
func (g *GitHub) protection(ctx context.Context, branch string) (PushRule, error) {
	p, denied, err := g.readProtection(ctx, branch)
	if err != nil {
		return PushRule{}, err
	}
	if denied != "" {
		return PushUnknown(mayNotRead("the branch protection on "+branch, denied)), nil
	}
	blocking, unclear := p.judge()
	switch {
	case p.EnforceAdmins.Enabled && len(blocking) > 0:
		return PushBlocked(protectionReason(branch, blocking)), nil
	case len(unclear) > 0:
		return unclearProtection(branch, unclear), nil
	case len(blocking) == 0:
		return PushAllowed(), nil
	}
	var repo repoReply
	denied, err = g.readRule(ctx, g.repoPath(), "repository read", &repo)
	if err != nil {
		return PushRule{}, err
	}
	if denied == "" && repo.Permissions.Admin {
		return PushAllowed(), nil
	}
	return PushUnknown(protectionReason(branch, blocking) + ", except for admins, and GitHub does not show that this token's user is one"), nil
}

func protectionReason(branch string, asks []string) string {
	return "the branch protection on " + branch + " " + strings.Join(asks, " and ")
}

func unclearProtection(branch string, unclear []string) PushRule {
	return PushUnknown(protectionReason(branch, unclear) + ", so whether it stops this token is not known")
}

// mayNotRead is the reason of an answer GitHub refused to give, in its words.
func mayNotRead(what, message string) string {
	return "this token may not read " + what + ": " + message
}

// readRule reads one resource into out. When GitHub keeps it from the token,
// readRule returns the host's words instead: a 403 that is no rate limit, or a
// 404, which means that only because the branch is known to exist.
func (g *GitHub) readRule(ctx context.Context, path, what string, out any) (denied string, err error) {
	reply, err := g.do(ctx, http.MethodGet, path, nil, g.requestTimeout, "")
	if err != nil {
		return "", err
	}
	if reply.withheld() {
		return reply.denial(), nil
	}
	if err := classify(reply, what, time.Now()); err != nil {
		return "", err
	}
	if err := json.Unmarshal(reply.body, out); err != nil {
		return "", fmt.Errorf("github: the reply to the %s is unreadable: %w", what, err)
	}
	return "", nil
}

// withheld reports whether GitHub refused to show the token a resource.
func (r apiReply) withheld() bool {
	return (r.status == http.StatusForbidden || r.status == http.StatusNotFound) && !limitedStatus(r)
}

// denial is a withheld reply in words, never empty.
func (r apiReply) denial() string {
	return strings.TrimSuffix(fmt.Sprintf("HTTP %d: %s", r.status, r.message()), ": ")
}

// planLacksRulesets starts the 403 message of a private repository whose plan
// has no rulesets, so none applies to it.
const planLacksRulesets = "Upgrade to GitHub"

// branchRule is one ruleset rule that applies to a branch.
type branchRule struct {
	Type       string `json:"type"`
	RulesetID  int64  `json:"ruleset_id"`
	Parameters struct {
		// Environments is nil when GitHub does not list them.
		Environments []string `json:"required_deployment_environments"`
	} `json:"parameters"`
}

// rulesetRule judges the ruleset rules on branch, of the repository and of
// its organisation and enterprise.
func (g *GitHub) rulesetRule(ctx context.Context, branch string) (PushRule, error) {
	var rules []branchRule
	out := PushAllowed()
	path := g.repoPath("rules", "branches", url.PathEscape(branch)) + fmt.Sprintf("?per_page=%d", listPageSize)
	_, err := g.eachPage(ctx, path, "the rule list of "+branch, func(n int, reply apiReply) error {
		if n == 1 && reply.status == http.StatusForbidden && strings.HasPrefix(reply.message(), planLacksRulesets) {
			return nil
		}
		if reply.withheld() {
			out = PushUnknown(mayNotRead("the rulesets on "+branch, reply.denial()))
			return nil
		}
		if err := classify(reply, "branch rules read", time.Now()); err != nil {
			return err
		}
		var page []branchRule
		if err := json.Unmarshal(reply.body, &page); err != nil {
			return fmt.Errorf("github: the rule list of %s is not a list of rules: %w", branch, err)
		}
		rules = append(rules, page...)
		return nil
	})
	if err != nil {
		return PushRule{}, err
	}
	read := map[int64]rulesetBypass{}
	for _, r := range rules {
		asks, effect := r.effect()
		if effect == VerdictAllowed {
			continue
		}
		bypass, ok := read[r.RulesetID]
		if !ok {
			if bypass, err = g.rulesetBypass(ctx, r.RulesetID); err != nil {
				return PushRule{}, err
			}
			read[r.RulesetID] = bypass
		}
		out = strictest(out, bypass.judge(asks, effect))
	}
	return out, nil
}

// effect says what the rule asks, and what it does to a push by a user who
// cannot bypass it. A rule that is not measured is unknown.
func (r branchRule) effect() (asks string, effect PushVerdict) {
	switch r.Type {
	case "non_fast_forward", "deletion", "required_linear_history", "creation", "copilot_code_review":
		return "", VerdictAllowed
	case "pull_request":
		return "requires a pull request", VerdictBlocked
	case "required_status_checks":
		return "requires status checks", VerdictBlocked
	case "required_signatures":
		return requiresSignatures, VerdictBlocked
	case "update":
		return "restricts updates", VerdictBlocked
	case "code_scanning":
		return "requires code scanning results", VerdictBlocked
	case "code_coverage":
		return "requires code coverage checks, which a direct push cannot pass", VerdictBlocked
	case "required_deployments":
		if names := r.Parameters.Environments; len(names) > 0 {
			return "requires a successful deployment (" + strings.Join(names, ", ") + ")", VerdictBlocked
		} else if names != nil {
			return "", VerdictAllowed
		}
	}
	return fmt.Sprintf("has a rule of type %q, whose effect on a push is not known", r.Type), VerdictUnknown
}

// rulesetBypass is whether the token's user can bypass a ruleset.
type rulesetBypass struct {
	ruleset string // as a reason names it
	can     string // GitHub's current_user_can_bypass
	denied  string // why it could not be read
}

func (g *GitHub) rulesetBypass(ctx context.Context, id int64) (rulesetBypass, error) {
	number := strconv.FormatInt(id, 10)
	var r struct {
		Name   string `json:"name"`
		Source string `json:"source"`
		Can    string `json:"current_user_can_bypass"`
	}
	denied, err := g.readRule(ctx, g.repoPath("rulesets", number), "ruleset read", &r)
	if err != nil {
		return rulesetBypass{}, err
	}
	b := rulesetBypass{ruleset: "ruleset " + number, can: r.Can, denied: denied}
	if r.Name != "" {
		b.ruleset = fmt.Sprintf("ruleset %q (%d)", r.Name, id)
	}
	if r.Source != "" {
		b.ruleset += " of " + r.Source
	}
	return b, nil
}

// judge is the answer of one rule of the ruleset, given what the rule asks and
// its effect on a user who cannot bypass it.
func (b rulesetBypass) judge(asks string, effect PushVerdict) PushRule {
	reason := b.ruleset + " " + asks
	switch {
	case b.denied != "":
		return PushUnknown(reason + ", and " + mayNotRead("whether its user can bypass it", b.denied))
	case b.can == "always" || b.can == "exempt":
		return PushAllowed()
	case b.can != "never" && b.can != "pull_requests_only":
		return PushUnknown(reason + ", and GitHub does not say whether this token's user can bypass it")
	}
	if b.can == "pull_requests_only" {
		reason += ", which this token's user can bypass only through a pull request"
	}
	return PushRule{verdict: effect, reason: reason}
}
