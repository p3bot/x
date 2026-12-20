package gittest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// ClassicRule is a classic branch protection of the fake. The zero ClassicRule
// stops only force pushes, and admins are exempt from it.
type ClassicRule struct {
	// PullRequest and StatusChecks are nil for a rule that requires none.
	PullRequest            *ClassicPullRequest
	StatusChecks           *ClassicStatusChecks
	Signatures             bool
	Locked                 bool
	LinearHistory          bool
	ConversationResolution bool
	// Restricted limits who can push, to nobody.
	Restricted bool
	// EnforceAdmins holds admins to the rule.
	EnforceAdmins bool
}

// ClassicPullRequest requires a pull request, with Approvals approvals.
type ClassicPullRequest struct {
	Approvals int
	// Bypass names the users who may push without one; nil leaves the
	// allowances out of the branch protection.
	Bypass []string
}

// ClassicStatusChecks requires the checks Names names, which may be none.
type ClassicStatusChecks struct{ Names []string }

// Ruleset is a ruleset of the fake, with one rule of each type in Rules.
type Ruleset struct {
	ID    int64
	Rules []string
	// Environments is what a required_deployments rule names; nil leaves its
	// parameters out.
	Environments []string
	// Bypass is current_user_can_bypass; "" leaves the field out. GitHub
	// gives it only on the ruleset route.
	Bypass string
	// Organisation owns the ruleset; "" is the repository.
	Organisation string
}

// branchRules are the rules a test set, by branch name.
type branchRules struct {
	classic  map[string]ClassicRule
	rulesets map[string][]Ruleset
	// permissions is the permissions of the repository reply; nil leaves them
	// out.
	permissions map[string]bool
}

// SetClassicRule protects branch, which need not exist, with rule.
func (f *FakeGitHub) SetClassicRule(branch string, rule ClassicRule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules.classic[branch] = rule
}

// AddRuleset applies a ruleset to branch, which need not exist.
func (f *FakeGitHub) AddRuleset(branch string, r Ruleset) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules.rulesets[branch] = append(f.rules.rulesets[branch], r)
}

// SetPermissions sets what the repository reply says the token's user can do,
// which is admin at first; nil leaves it out.
func (f *FakeGitHub) SetPermissions(p map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules.permissions = p
}

func (f *FakeGitHub) branchRules(branch string) (classic ClassicRule, protected bool, rulesets []Ruleset, admin bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	classic, protected = f.rules.classic[branch]
	return classic, protected, slices.Clone(f.rules.rulesets[branch]), f.rules.permissions["admin"]
}

// refUpdateRuleRequest is the GraphQL request of the one query the fake knows.
type refUpdateRuleRequest struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	Ref   string `json:"ref"`
}

// refUpdateRule answers the classic rule as it applies to the viewer: with no
// flag set for an admin it is not enforced for, and nothing at all to tell a
// pull request with no approvals or a locked branch.
func (f *FakeGitHub) refUpdateRule(w http.ResponseWriter, variables json.RawMessage, hidden bool) {
	var in refUpdateRuleRequest
	if err := json.Unmarshal(variables, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Problems parsing JSON"})
		return
	}
	branch, ok := strings.CutPrefix(in.Ref, "refs/heads/")
	if !ok {
		f.failf(w, "GraphQL reads of refs outside refs/heads are unsupported (F3): %q", in.Ref)
		return
	}
	if hidden || in.Owner != f.Owner() || in.Name != f.Repo() {
		writeJSON(w, http.StatusOK, map[string]any{
			"data":   map[string]any{"repository": nil},
			"errors": []map[string]any{{"type": "NOT_FOUND", "path": []string{"repository"}, "message": "Could not resolve to a Repository."}},
		})
		return
	}
	refs, err := f.refs()
	if err != nil {
		f.failf(w, "%v", err)
		return
	}
	var ref map[string]any
	if slices.ContainsFunc(refs, func(r fakeRef) bool { return r.name == in.Ref }) {
		ref = map[string]any{"refUpdateRule": nil}
		if rule, protected, _, admin := f.branchRules(branch); protected {
			if admin && !rule.EnforceAdmins {
				rule = ClassicRule{}
			}
			flags := map[string]any{"requiresSignatures": rule.Signatures}
			if pr := rule.PullRequest; pr != nil {
				flags["requiredApprovingReviewCount"] = pr.Approvals
			}
			if c := rule.StatusChecks; c != nil {
				flags["requiredStatusCheckContexts"] = c.Names
			}
			ref["refUpdateRule"] = flags
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"repository": map[string]any{"ref": ref}}})
}

// getProtection answers as to a token with Administration read.
func (f *FakeGitHub) getProtection(w http.ResponseWriter, branch string) {
	rule, protected, _, _ := f.branchRules(branch)
	if !protected {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Branch not protected"})
		return
	}
	flag := func(on bool) map[string]bool { return map[string]bool{"enabled": on} }
	out := map[string]any{
		"enforce_admins":                   flag(rule.EnforceAdmins),
		"required_signatures":              flag(rule.Signatures),
		"lock_branch":                      flag(rule.Locked),
		"required_linear_history":          flag(rule.LinearHistory),
		"required_conversation_resolution": flag(rule.ConversationResolution),
		"allow_force_pushes":               flag(false),
	}
	if rule.PullRequest != nil {
		pr := map[string]any{"required_approving_review_count": rule.PullRequest.Approvals}
		if rule.PullRequest.Bypass != nil {
			users := []map[string]string{}
			for _, u := range rule.PullRequest.Bypass {
				users = append(users, map[string]string{"login": u})
			}
			pr["bypass_pull_request_allowances"] = map[string]any{"users": users, "teams": []any{}, "apps": []any{}}
		}
		out["required_pull_request_reviews"] = pr
	}
	if rule.StatusChecks != nil {
		out["required_status_checks"] = map[string]any{"strict": false, "contexts": append([]string{}, rule.StatusChecks.Names...)}
	}
	if rule.Restricted {
		out["restrictions"] = map[string]any{"users": []any{}, "teams": []any{}, "apps": []any{}}
	}
	writeJSON(w, http.StatusOK, out)
}

// source names a ruleset's owner, as the host does.
func (f *FakeGitHub) source(r Ruleset) (kind, name string) {
	if r.Organisation != "" {
		return "Organization", r.Organisation
	}
	return "Repository", f.Owner() + "/" + f.Repo()
}

// getBranchRules lists the ruleset rules that match branch's name, whether or
// not the branch exists.
func (f *FakeGitHub) getBranchRules(w http.ResponseWriter, r *http.Request, branch string) {
	_, _, rulesets, _ := f.branchRules(branch)
	all := []map[string]any{}
	for _, rs := range rulesets {
		kind, name := f.source(rs)
		for _, rule := range rs.Rules {
			item := map[string]any{
				"type": rule, "ruleset_id": rs.ID, "ruleset_source_type": kind, "ruleset_source": name,
			}
			if rule == "required_deployments" && rs.Environments != nil {
				item["parameters"] = map[string]any{"required_deployment_environments": rs.Environments}
			}
			all = append(all, item)
		}
	}
	writeJSON(w, http.StatusOK, paged(f, w, r, all))
}

func (f *FakeGitHub) getRuleset(w http.ResponseWriter, id string) {
	f.mu.Lock()
	var found *Ruleset
	for _, rulesets := range f.rules.rulesets {
		for _, r := range rulesets {
			if strconv.FormatInt(r.ID, 10) == id {
				found = &r
			}
		}
	}
	f.mu.Unlock()
	if found == nil {
		notFound(w)
		return
	}
	kind, name := f.source(*found)
	out := map[string]any{"id": found.ID, "name": "ruleset " + id, "source_type": kind, "source": name, "enforcement": "active"}
	if found.Bypass != "" {
		out["current_user_can_bypass"] = found.Bypass
	}
	writeJSON(w, http.StatusOK, out)
}

// errNotMeasured is a push whose effect on GitHub is not known, so the fake
// has no answer for it.
var errNotMeasured = errors.New("what GitHub answers to this push is not measured")

// pushRefusal is GitHub's reason for refusing to move branch, or "" when the
// push lands. plainUpdate is false when the push creates or
// deletes the branch.
func (f *FakeGitHub) pushRefusal(branch string, plainUpdate bool) (string, error) {
	rule, protected, rulesets, admin := f.branchRules(branch)
	if !protected && len(rulesets) == 0 {
		return "", nil
	}
	if !plainUpdate {
		return "", fmt.Errorf("%w: it creates or deletes %s, which has rules", errNotMeasured, branch)
	}
	if protected && (rule.EnforceAdmins || !admin) {
		if !rule.EnforceAdmins {
			return "", fmt.Errorf("%w: its user is not an admin", errNotMeasured)
		}
		switch {
		case rule.Locked:
			return "Cannot change this locked branch", nil
		case rule.PullRequest != nil && len(rule.PullRequest.Bypass) == 0:
			return "Changes must be made through a pull request.", nil
		case rule.StatusChecks != nil && len(rule.StatusChecks.Names) > 0:
			return fmt.Sprintf("Required status check %q is expected.", rule.StatusChecks.Names[0]), nil
		case rule.Signatures:
			return "Commits must have verified signatures.", nil
		case rule.PullRequest != nil || rule.Restricted || rule.StatusChecks != nil:
			return "", fmt.Errorf("%w: %s names who may push, or no check", errNotMeasured, branch)
		}
	}
	for _, r := range rulesets {
		if r.Bypass == "always" || r.Bypass == "exempt" {
			continue
		}
		for _, kind := range r.Rules {
			switch kind {
			case "non_fast_forward", "deletion", "required_linear_history", "creation", "copilot_code_review":
			case "pull_request":
				return "Changes must be made through a pull request.", nil
			case "required_status_checks":
				return "Required status check is expected.", nil
			case "required_signatures":
				return "Commits must have verified signatures.", nil
			case "update":
				return "Cannot update this protected ref.", nil
			case "code_scanning":
				return "Waiting for Code Scanning results. Code Scanning may not be configured for the target branch.", nil
			case "code_coverage":
				return "Code coverage checks require merging via API or UI.", nil
			case "required_deployments":
				if r.Environments == nil {
					return "", fmt.Errorf("%w: ruleset rule %s that lists no environments", errNotMeasured, kind)
				}
				if len(r.Environments) > 0 {
					return "Missing successful active " + r.Environments[0] + " deployment.", nil
				}
			default:
				return "", fmt.Errorf("%w: ruleset rule %s", errNotMeasured, kind)
			}
		}
	}
	return "", nil
}

// refusePush answers an update of a ref whose rules stop it.
func refusePush(w http.ResponseWriter, ref, reason string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{"updateRefs": nil},
		"errors": []map[string]any{{
			"type": "UNPROCESSABLE", "path": []string{"updateRefs"},
			"message": "Branch '" + ref + "' is protected: " + reason,
		}},
	})
}
