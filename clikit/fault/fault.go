// Package fault holds the p3bot CLI error contract: process exit codes, the
// error and warning payloads, the canonical code table, domain code
// declarations, and the coded-error interfaces any package can implement to
// describe its errors.
//
// Wrappers mark an error without changing its payload: WithFinalExit pins the
// exit code, MarkPrinted records that it was written, and WithResult carries
// the result and warnings of a command that failed part-way, which Result
// reads back for the error reply.
//
// The coded-error interfaces (Coder, Fixer, ValidValuer, RetryAfterer,
// ExitCoder, and Detailer) are frozen from v0.1.0, v0 included. A method is never
// renamed, retyped, or merged into another interface, and a new payload
// property arrives as a new one-method interface. Implementers outside this
// package satisfy them structurally, so any change would silently stop their
// errors matching instead of failing a build.
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Process exit codes, per the p3bot CLI exit-code taxonomy. A run ended by a
// signal exits 128+signum instead.
const (
	ExitSuccess    = 0  // Continue
	ExitFailure    = 1  // General failure; do not retry blindly
	ExitUsage      = 2  // Bad arguments; fix and retry
	ExitNotFound   = 3  // Resource not found
	ExitPermission = 4  // Permission denied; authenticate or escalate
	ExitConflict   = 5  // Resource state prevents the operation
	ExitTransient  = 75 // Retry with backoff (sysexits EX_TEMPFAIL)
	ExitConfig     = 78 // Configuration error (sysexits EX_CONFIG)
)

// Canonical error codes, verbatim from the p3bot CLI design, each with its fixed
// exit code. Any other code is a domain code, declared with MustDomain. They are
// never reassigned.
var (
	CodeInvalidArgument    = Code{"INVALID_ARGUMENT", ExitUsage}        // Unknown command or flag, malformed flag value, or wrong argument count
	CodeInputRequired      = Code{"INPUT_REQUIRED", ExitUsage}          // Required flag or argument missing with interactive mode off
	CodeEnvRequired        = Code{"ENV_REQUIRED", ExitUsage}            // Required environment variable unset
	CodeOutputRequired     = Code{"OUTPUT_REQUIRED", ExitUsage}         // Binary output under --json without --output
	CodeInvalidFields      = Code{"INVALID_FIELDS", ExitUsage}          // Unknown --fields name; valid values list the field set
	CodeInvalidColor       = Code{"INVALID_COLOR", ExitUsage}           // --color outside auto, always, never
	CodeAmbiguous          = Code{"AMBIGUOUS", ExitUsage}               // A name, prefix, or fragment matches more than one item; see Ambiguous
	CodeBadRequest         = Code{"BAD_REQUEST", ExitUsage}             // Upstream rejected the request as malformed
	CodeAgentUnknown       = Code{"AGENT_UNKNOWN", ExitUsage}           // A skill command named an agent the catalog does not know
	CodeNoSkillsConcept    = Code{"NO_SKILLS_CONCEPT", ExitUsage}       // Named agent has no skills directory
	CodeNoSkillsRoot       = Code{"NO_SKILLS_ROOT", ExitUsage}          // No writable skills root for the target set
	CodeNoAgents           = Code{"NO_AGENTS", ExitUsage}               // No installed agent has a skills concept
	CodeNotFound           = Code{"NOT_FOUND", ExitNotFound}            // Resource does not exist
	CodeUnauthenticated    = Code{"UNAUTHENTICATED", ExitPermission}    // No credentials available
	CodeAuthExpired        = Code{"AUTH_EXPIRED", ExitPermission}       // Credentials present but expired or revoked
	CodePermissionDenied   = Code{"PERMISSION_DENIED", ExitPermission}  // Authenticated but not allowed
	CodeConflict           = Code{"CONFLICT", ExitConflict}             // Resource state prevents the operation
	CodeCursorInvalid      = Code{"CURSOR_INVALID", ExitConflict}       // Pagination cursor invalid, expired, or bound to another query
	CodeRateLimited        = Code{"RATE_LIMITED", ExitTransient}        // Upstream quota hit; retry after when known
	CodeUpstreamError      = Code{"UPSTREAM_ERROR", ExitTransient}      // Upstream failed transiently (timeout, unavailable, 5xx)
	CodeWaitTimeout        = Code{"WAIT_TIMEOUT", ExitTransient}        // --wait reached --timeout; the job ID stays in the response
	CodeCatalogUnavailable = Code{"CATALOG_UNAVAILABLE", ExitTransient} // Agent catalog could not be loaded
	CodeUnknown            = Code{"UNKNOWN", ExitFailure}               // Failure the CLI could not classify; also the code of an error that carries none
	CodeUpstreamRejected   = Code{"UPSTREAM_REJECTED", ExitFailure}     // Upstream refused the request for a reason not covered above
	CodeCatalogInvalid     = Code{"CATALOG_INVALID", ExitFailure}       // Agent catalog loaded but failed validation
	CodePartialFailure     = Code{"PARTIAL_FAILURE", ExitFailure}       // Some items of a multi-item command failed; data holds every item's result; see Rollup
	CodeConfigInvalid      = Code{"CONFIG_INVALID", ExitConfig}         // Config file, profile store, or CLI-owned env var is malformed
)

// Canonical warning codes, verbatim from the p3bot CLI design. A warning never
// changes the exit code of the success it accompanies.
const (
	WarningAlreadyDeleted  = "ALREADY_DELETED"  // delete of an already-deleted resource
	WarningFlagDeprecated  = "FLAG_DEPRECATED"  // A deprecated flag was used; fix shows its replacement
	WarningDeprecatedField = "DEPRECATED_FIELD" // An envelope field will be removed or renamed; fix shows the new shape
)

// canonicalExit is the canonical code table, by name. A domain code must not
// appear here, and warning codes never do.
var canonicalExit = exitsByName(
	CodeInvalidArgument,
	CodeInputRequired,
	CodeEnvRequired,
	CodeOutputRequired,
	CodeInvalidFields,
	CodeInvalidColor,
	CodeAmbiguous,
	CodeBadRequest,
	CodeAgentUnknown,
	CodeNoSkillsConcept,
	CodeNoSkillsRoot,
	CodeNoAgents,
	CodeNotFound,
	CodeUnauthenticated,
	CodeAuthExpired,
	CodePermissionDenied,
	CodeConflict,
	CodeCursorInvalid,
	CodeRateLimited,
	CodeUpstreamError,
	CodeWaitTimeout,
	CodeCatalogUnavailable,
	CodeUnknown,
	CodeUpstreamRejected,
	CodeCatalogInvalid,
	CodePartialFailure,
	CodeConfigInvalid,
)

func exitsByName(codes ...Code) map[string]int {
	exits := make(map[string]int, len(codes))
	for _, c := range codes {
		exits[c.name] = c.exit
	}
	return exits
}

// IsCanonical reports whether code is in the canonical table, and so takes its
// exit code from the table whatever ExitCode its error reports. A CLI's tests
// use it to check that none of its hand-written codes shadows a canonical one.
func IsCanonical(code string) bool {
	_, ok := canonicalExit[code]
	return ok
}

// Coder is implemented by an error that carries a payload code, which must be
// UPPER_SNAKE_CASE. The first error in a chain that implements Coder is the
// payload's single source: the other interfaces are read from that same error
// only.
type Coder interface {
	Code() string
}

// Fixer is implemented by a coded error that names the next command or action.
type Fixer interface {
	Fix() string
}

// ValidValuer is implemented by a coded error that rejected a value against a
// closed set, and returns that set.
type ValidValuer interface {
	ValidValues() []string
}

// RetryAfterer is implemented by a coded error that knows when a retry may
// succeed. The value uses the duration grammar, such as "30s" or "1h30m".
type RetryAfterer interface {
	RetryAfter() string
}

// Detailer is implemented by a coded error with facts an agent needs to act
// on it, as ordered key-value pairs; see Details for the rules a pair follows.
type Detailer interface {
	Details() [][2]string
}

// ExitCoder is implemented by a coded error whose domain code has its own
// exit code. It is ignored for a canonical code, whose exit code always comes
// from the table, and an exit code outside the taxonomy reads as ExitFailure.
type ExitCoder interface {
	ExitCode() int
}

type codedError interface {
	error
	Coder
}

// ErrorPayload describes a failure in terms an agent can act on. Its JSON form
// adds transient, derived from the exit code, so callers never set it.
type ErrorPayload struct {
	Code        string   `json:"code"`
	Message     string   `json:"message"`
	Fix         string   `json:"fix"`
	ValidValues []string `json:"valid_values,omitempty"`
	RetryAfter  string   `json:"retry_after,omitempty"`
	Details     Details  `json:"details,omitzero"`
	// ExitCode is a domain code's own exit code. It is ignored for a
	// canonical code, and zero or a code outside the taxonomy means
	// ExitFailure.
	ExitCode int `json:"-"`
}

// WarningPayload is a non-fatal condition reported alongside a success.
type WarningPayload struct {
	Code       string  `json:"code"`
	Message    string  `json:"message"`
	Fix        string  `json:"fix,omitempty"`
	RetryAfter string  `json:"retry_after,omitempty"`
	Details    Details `json:"details,omitzero"`
}

// Exit returns the process exit code for p: the table's code for a canonical
// code, else p.ExitCode when it is a domain exit code, else ExitFailure. Every
// payload-derived exit code passes through it, so an ExitCoder outside this
// package cannot end a run with a code agents do not know.
func (p ErrorPayload) Exit() int {
	if exit, ok := canonicalExit[p.Code]; ok {
		return exit
	}
	if isDomainExit(p.ExitCode) {
		return p.ExitCode
	}
	return ExitFailure
}

// Warning returns p as a warning: the condition it describes, reported
// alongside a success instead of failing the run. Valid values and the exit
// code have no place in a warning and are dropped.
func (p ErrorPayload) Warning() WarningPayload {
	return WarningPayload{Code: p.Code, Message: p.Message, Fix: p.Fix, RetryAfter: p.RetryAfter, Details: slices.Clone(p.Details)}
}

// Transient reports whether retrying can help, which is true exactly when p
// exits ExitTransient.
func (p ErrorPayload) Transient() bool { return p.Exit() == ExitTransient }

// MarshalJSON encodes p with transient derived from its exit code, so the two
// cannot disagree.
func (p ErrorPayload) MarshalJSON() ([]byte, error) {
	type wire ErrorPayload
	return json.Marshal(struct {
		wire
		Transient bool `json:"transient"`
	}{wire(p), p.Transient()})
}

// Payload derives the payload describing err, or returns nil for a nil err.
//
// The message is the whole err's text, so context added with %w survives. The
// code, fix, valid values, retry hint, details, and domain exit code all come
// from the first error in the chain that implements Coder, so a payload never
// mixes fields from different errors. With no Coder in the chain the code is
// CodeUnknown, and so is a code that is not UPPER_SNAKE_CASE, empty included,
// whoever implements Coder; the error's other fields are still read.
func Payload(err error) *ErrorPayload {
	if err == nil {
		return nil
	}
	p := &ErrorPayload{Code: CodeUnknown.name, Message: err.Error()}
	coded, ok := errors.AsType[codedError](err)
	if !ok {
		if p.Message == "" {
			p.Message = fmt.Sprintf("unclassified failure (%T)", err)
		}
		return p
	}
	if code := coded.Code(); upperSnake(code) {
		p.Code = code
	}
	if p.Message == "" {
		p.Message = fmt.Sprintf("%s failure with no message (%T)", p.Code, err)
	}
	if f, ok := coded.(Fixer); ok {
		p.Fix = f.Fix()
	}
	if v, ok := coded.(ValidValuer); ok {
		p.ValidValues = slices.Clone(v.ValidValues())
	}
	if r, ok := coded.(RetryAfterer); ok {
		p.RetryAfter = r.RetryAfter()
	}
	if d, ok := coded.(Detailer); ok {
		p.Details = slices.Clone(Details(d.Details()))
	}
	if e, ok := coded.(ExitCoder); ok {
		p.ExitCode = e.ExitCode()
	}
	return p
}

// ExitCode returns the process exit code for err, and is the one exit decision
// main makes. It returns ExitSuccess for a nil err. Otherwise the first error
// in the chain created by WithFinalExit supplies its code, so a code fixed when an
// error was printed or a signal was caught is never recomputed; failing that,
// the code is that of err's Payload.
func ExitCode(err error) int {
	if err == nil {
		return ExitSuccess
	}
	if e, ok := errors.AsType[*exitError](err); ok {
		return e.code
	}
	return Payload(err).Exit()
}
