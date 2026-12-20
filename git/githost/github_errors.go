package githost

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
)

// defaultRateLimitWait is the wait for a rate limit that names none, and
// always the wait for git, whose stderr carries no headers.
const defaultRateLimitWait = 60 * time.Second

// apiReply is one HTTP response of the GitHub API.
type apiReply struct {
	status int
	header http.Header
	body   []byte
}

func (r apiReply) ok() bool { return r.status >= 200 && r.status < 300 }

// message is the host's own words for a failure: the JSON message, or the
// start of the body.
func (r apiReply) message() string {
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(r.body, &m) == nil && m.Message != "" {
		return m.Message
	}
	text := strings.TrimSpace(string(r.body))
	if len(text) > 200 {
		text = text[:200] + "..."
	}
	return text
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), sub)
}

// rateLimitWait is how long the host asks to wait: Retry-After, else, when
// the budget is spent, the time from the response's Date to the reset, else
// a minute. now stands in for a response with no Date.
func rateLimitWait(h http.Header, now time.Time) time.Duration {
	if v := h.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second
		}
		if at, err := http.ParseTime(v); err == nil {
			return max(at.Sub(responseDate(h, now)), time.Second)
		}
	}
	if h.Get("x-ratelimit-remaining") == "0" {
		if reset, err := strconv.ParseInt(h.Get("x-ratelimit-reset"), 10, 64); err == nil {
			return max(time.Unix(reset, 0).Sub(responseDate(h, now)), time.Second)
		}
	}
	return defaultRateLimitWait
}

func responseDate(h http.Header, now time.Time) time.Time {
	if t, err := http.ParseTime(h.Get("Date")); err == nil {
		return t
	}
	return now
}

func rateLimitedReply(r apiReply, now time.Time, what string) error {
	return &RateLimitedError{
		RetryAfter: rateLimitWait(r.header, now),
		Err:        fmt.Errorf("github: %s: HTTP %d: %s", what, r.status, r.message()),
	}
}

// limitedStatus reports whether a REST response is a rate limit by its
// status and body. A remaining count of 0 alone is not one: a permission
// refusal can spend the last request.
func limitedStatus(r apiReply) bool {
	return r.status == http.StatusTooManyRequests ||
		r.status == http.StatusForbidden && containsFold(string(r.body), "rate limit")
}

func refused(code fault.Code, message string) error {
	return &RefusedError{Err: code.New(message, "")}
}

// classify returns nil for a successful reply, and otherwise the driver
// error for it: a rate limit first, then a refusal, and anything else
// ambiguous. what names the request, for the message.
func classify(r apiReply, what string, now time.Time) error {
	if r.ok() {
		return nil
	}
	if limitedStatus(r) {
		return rateLimitedReply(r, now, what)
	}
	text := fmt.Sprintf("GitHub refused the %s: HTTP %d: %s", what, r.status, r.message())
	switch {
	case r.status == http.StatusUnauthorized:
		return &RefusedError{Err: fault.CodeAuthExpired.New(text, "Renew the token")}
	case r.status == http.StatusForbidden:
		return &RefusedError{Err: fault.CodePermissionDenied.New(text, "Use a token that can write to the repository")}
	case r.status == http.StatusNotFound:
		return &RefusedError{Err: fault.CodeNotFound.New("the repository or object was not found, or the token cannot see it: "+text, "")}
	case r.status == http.StatusConflict && containsFold(r.message(), "empty"):
		return &RefusedError{Err: fault.CodeConflict.New("the repository is empty: "+text, "Push first content to initialise it")}
	case r.status == http.StatusBadRequest:
		return refused(fault.CodeBadRequest, text)
	case r.status >= 400 && r.status < 500 && r.status != http.StatusRequestTimeout && r.status != http.StatusConflict:
		return refused(fault.CodeUpstreamRejected, text)
	}
	return fmt.Errorf("github: %s: HTTP %d: %s", what, r.status, r.message())
}

// graphQLError is one entry of a GraphQL response's errors.
type graphQLError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// graphQLReply is a GraphQL response, whatever its HTTP status.
type graphQLReply struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []graphQLError             `json:"errors"`
}

// classifyGraphQL returns nil when GraphQL answered the field named field,
// and otherwise the driver error for it. GraphQL answers 200 for most
// failures, so the errors decide, not the status; an untyped error, which is
// how a lost compare-and-swap and a server fault both look, is ambiguous and
// left to read-back. what names the request, for the message.
func classifyGraphQL(r apiReply, field, what string, now time.Time) error {
	var body graphQLReply
	parsed := json.Unmarshal(r.body, &body) == nil
	if limitedStatus(r) || parsed && limitedGraphQL(body.Errors) {
		return rateLimitedReply(r, now, what)
	}
	if !r.ok() {
		return classify(r, what, now)
	}
	if !parsed {
		return fmt.Errorf("github: %s: HTTP %d: an unreadable body", what, r.status)
	}
	if len(body.Errors) == 0 {
		if string(body.Data[field]) == "" || string(body.Data[field]) == "null" {
			return fmt.Errorf("github: %s: HTTP %d: no result", what, r.status)
		}
		return nil
	}
	for _, e := range body.Errors {
		text := fmt.Sprintf("GitHub refused the %s: %s: %s", what, e.Type, e.Message)
		switch e.Type {
		case "FORBIDDEN", "INSUFFICIENT_SCOPES":
			return &RefusedError{Err: fault.CodePermissionDenied.New(text, "Use a token that can write to the repository")}
		case "NOT_FOUND":
			return &RefusedError{Err: fault.CodeNotFound.New("the repository or object was not found, or the token cannot see it: "+text, "")}
		case "UNPROCESSABLE":
			return refused(fault.CodeUpstreamRejected, text)
		}
	}
	e := body.Errors[0]
	return fmt.Errorf("github: %s: HTTP %d: %s", what, r.status, e.Message)
}

func limitedGraphQL(errs []graphQLError) bool {
	for _, e := range errs {
		if e.Type == "RATE_LIMITED" || e.Type == "RATE_LIMIT" || containsFold(e.Message, "rate limit") {
			return true
		}
	}
	return false
}

// gitCall is a git run against GitHub, as its failures name it.
type gitCall struct {
	name string
	// access is what a refused token must be able to do.
	access string
	// writesClone reports that the run writes the repository on this machine.
	writesClone bool
}

var (
	gitPush  = gitCall{name: "push", access: "write to"}
	gitClone = gitCall{name: "clone", access: "read", writesClone: true}
	gitFetch = gitCall{name: "fetch", access: "read", writesClone: true}
)

// classifyGit returns the driver error for a failed git run against GitHub.
// git's stderr is all it reports of the response, so its wording decides: an
// id the host lacks first; then, for a clone or fetch, git's own line saying
// it could not write on this machine, which is CLONE_UNWRITABLE; then a rate
// limit, with the default wait; then a refusal; any other failure, a stale
// lease included, is ambiguous. git asks for a username only after the host
// refused the credentials it sent.
//
// A push that a repository rule or a hook declined is a refusal. A bare
// "[remote rejected]" is not, as git also prints it for a ref lock race.
func classifyGit(err error, call gitCall) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[coded](err); ok {
		return &RefusedError{Err: err}
	}
	exit, ok := errors.AsType[*gitcli.ExitError](err)
	if !ok {
		return err
	}
	if missing := missingObjectRefusal(exit); missing != nil {
		return missing
	}
	if call.writesClone {
		if unwritable := unwritableRefusal(exit); unwritable != nil {
			return unwritable
		}
	}
	stderr := strings.ToLower(exit.Stderr)
	switch {
	case strings.Contains(stderr, "rate limit") || strings.Contains(stderr, "http 429") || strings.Contains(stderr, "error: 429"):
		return &RateLimitedError{RetryAfter: defaultRateLimitWait, Err: err}
	case strings.Contains(stderr, "error: 401") || strings.Contains(stderr, "authentication failed") ||
		strings.Contains(stderr, "could not read username") || strings.Contains(stderr, "could not read password"):
		return &RefusedError{Err: fault.CodeAuthExpired.New("GitHub refused the git credentials: "+exit.Error(), "Renew the token").WithCause(err)}
	case strings.Contains(stderr, "error: 403") || strings.Contains(stderr, "permission to") && strings.Contains(stderr, "denied"):
		return &RefusedError{Err: fault.CodePermissionDenied.New("GitHub refused the git "+call.name+": "+exit.Error(), "Use a token that can "+call.access+" the repository").WithCause(err)}
	case strings.Contains(stderr, "hook declined") || strings.Contains(stderr, "repository rule violations"):
		return &RefusedError{Err: fault.CodeUpstreamRejected.New("GitHub declined the git push:\n"+declinedReason(exit.Stderr),
			"Change the content or the repository rule that declined it; a retry cannot help").WithCause(err)}
	case strings.Contains(stderr, "repository not found") || strings.Contains(stderr, "' not found") || strings.Contains(stderr, "error: 404"):
		return &RefusedError{Err: fault.CodeNotFound.New("the repository was not found, or the token cannot see it: "+exit.Error(), "").WithCause(err)}
	}
	return err
}

// maxDeclinedReason caps the remote's words in a declined push's message.
const maxDeclinedReason = 2 << 10

// declinedReason is what a declined push's stderr says of the reason: the
// remote's lines that are not blank, then the line naming the ref. An
// ExitError's own text keeps only the first line, and the reason is often on a
// later one. Over maxDeclinedReason the remote's last lines are dropped, never
// the line naming the ref, which git prints last.
func declinedReason(stderr string) string {
	var remote, rejected []string
	for line := range strings.Lines(stderr) {
		line = strings.TrimSpace(line)
		if text, ok := strings.CutPrefix(line, "remote:"); ok {
			if strings.TrimSpace(text) != "" {
				remote = append(remote, line)
			}
		} else if strings.HasPrefix(line, "! [remote rejected]") {
			rejected = append(rejected, line)
		}
	}
	room := maxDeclinedReason
	for _, line := range rejected {
		room -= len(line) + 1
	}
	var lines []string
	for _, line := range remote {
		if room -= len(line) + 1; room < 0 {
			break
		}
		lines = append(lines, line)
	}
	return strings.Join(append(lines, rejected...), "\n")
}
