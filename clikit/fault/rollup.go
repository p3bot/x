package fault

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/duration"
)

// ItemFailure is one failed item of a multi-item command: the name the
// command's output and fix use for the item, and the error it failed with.
type ItemFailure struct {
	Item string
	Err  error
}

// RollupRule is a caller's domain rule for Rollup. It sees the payload of
// every failure, in order, and returns ok false to decline so the next rule
// runs. With ok true it decides the rolled-up code, and no later rule runs:
//
//   - a non-zero code holds that code, with its declared exit code
//   - the zero Code keeps the code every failure shares, with the exit code
//     Payload derived for it; when the failures share no code, the result is
//     PARTIAL_FAILURE
//
// The slice is the rule's own copy; the payloads' Details and ValidValues
// slices are shared, so a rule must not modify them.
type RollupRule func(failures []ErrorPayload) (code Code, ok bool)

// Rollup turns the failures of a multi-item command into the command's one
// error, per the p3bot CLI design's per-item results rule. Build one per
// command and call Err with the outcome.
type Rollup struct {
	// Summary follows the counts in the message, such as "tools failed" or
	// "stores not synced". Empty reads as "items failed".
	Summary string
	// Retry, which may be nil, returns the command that retries the named
	// items. It is the fix of a transient result.
	Retry func(items []string) string
	// Rules run in order after the transient rules and before the
	// PARTIAL_FAILURE fallback; the first that does not decline decides.
	Rules []RollupRule
}

// Err returns the command's error for the failures among requested items, or
// nil when there are none. A failure with a nil Err did not fail and is
// skipped, and requested counts at least every failure.
//
// With one item requested and one failure, the error is that failure's own,
// unchanged. Otherwise the failures roll up, taking the first rule that
// applies: all transient and sharing one code keep it; all transient are
// UPSTREAM_ERROR; then r.Rules; else PARTIAL_FAILURE. A transient result
// carries the longest retry-after among its failures.
//
// The rolled-up error's message counts the failures and labels each item with
// its code, its fix names every failed item, and errors.Is and errors.As reach
// every failure's error.
//
// The boundary markers WithFinalExit, MarkPrinted, and WithResult are omitted
// from the failures' errors, at any depth, so ExitCode, IsPrinted, and Result
// read only markers the caller puts on the rolled-up error itself. A wrapper
// above a marker is replaced by one that keeps its message and unwraps to its
// cleaned children, so errors.As no longer matches that wrapper's own type.
func (r Rollup) Err(requested int, failures []ItemFailure) error {
	failed := slices.DeleteFunc(slices.Clone(failures), func(f ItemFailure) bool { return f.Err == nil })
	if len(failed) == 0 {
		return nil
	}
	requested = max(requested, len(failed))
	if requested == 1 {
		return failed[0].Err
	}

	payloads := make([]ErrorPayload, len(failed))
	causes := make([]error, len(failed))
	labels := make([]string, len(failed))
	var items []string
	for i, f := range failed {
		payloads[i] = *Payload(f.Err)
		causes[i] = withoutMarkers(f.Err)
		labels[i] = f.Item + " (" + payloads[i].Code + ")"
		if !slices.Contains(items, f.Item) {
			items = append(items, f.Item)
		}
	}

	out := &rolledUp{causes: slices.DeleteFunc(causes, isNil)}
	out.code, out.exit = r.decide(payloads)
	summary := r.Summary
	if summary == "" {
		summary = "items failed"
	}
	out.message = fmt.Sprintf("%d of %d %s: %s", len(failed), requested, summary, strings.Join(labels, ", "))
	transient := out.exit == ExitTransient
	if transient {
		out.retryAfter = longestRetryAfter(payloads)
	}
	out.fix = r.fix(transient, items, payloads)
	return out
}

func (r Rollup) decide(payloads []ErrorPayload) (code string, exit int) {
	allTransient := !slices.ContainsFunc(payloads, func(p ErrorPayload) bool { return !p.Transient() })
	if allTransient {
		if code, exit, ok := sharedCode(payloads); ok {
			return code, exit
		}
		return CodeUpstreamError.name, CodeUpstreamError.exit
	}
	for _, rule := range r.Rules {
		held, ok := rule(slices.Clone(payloads))
		if !ok {
			continue
		}
		if held != (Code{}) {
			return held.name, held.exit
		}
		if code, exit, ok := sharedCode(payloads); ok {
			return code, exit
		}
		return CodePartialFailure.name, CodePartialFailure.exit
	}
	return CodePartialFailure.name, CodePartialFailure.exit
}

// sharedCode returns the code every payload has and the exit code Payload
// derived for it, which keeps the exit inside the taxonomy.
func sharedCode(payloads []ErrorPayload) (code string, exit int, ok bool) {
	first := payloads[0]
	if slices.ContainsFunc(payloads, func(p ErrorPayload) bool { return p.Code != first.Code }) {
		return "", 0, false
	}
	return first.Code, first.Exit(), true
}

func (r Rollup) fix(transient bool, items []string, payloads []ErrorPayload) string {
	if transient && r.Retry != nil {
		return r.Retry(slices.Clone(items))
	}
	list := strings.Join(items, ", ")
	first := payloads[0].Fix
	if first != "" && !slices.ContainsFunc(payloads, func(p ErrorPayload) bool { return p.Fix != first }) {
		return "for " + list + ": " + first
	}
	return "follow the fix shown for each of: " + list
}

// longestRetryAfter returns the original form of the greatest retry-after the
// duration grammar accepts, the earlier on a tie, or "" when there is none.
func longestRetryAfter(payloads []ErrorPayload) string {
	var best string
	longest := time.Duration(-1)
	for _, p := range payloads {
		d, err := duration.Parse(p.RetryAfter)
		if err != nil {
			continue
		}
		if d > longest {
			best, longest = p.RetryAfter, d
		}
	}
	return best
}

// withoutMarkers returns err with every printedError, exitError, and
// resultError in its tree replaced by the error it wraps, or nil when nothing
// but markers remains. An error whose tree holds no marker is returned as is.
func withoutMarkers(err error) error {
	_, cleaned := stripMarkers(err)
	return cleaned
}

// stripMarkers does the work of withoutMarkers and reports whether it changed
// anything, since errors are not always comparable.
func stripMarkers(err error) (changed bool, cleaned error) {
	switch e := err.(type) { //nolint:errorlint // walks the tree one layer at a time
	case nil:
		return false, nil
	case *printedError:
		_, inner := stripMarkers(e.err)
		return true, inner
	case *exitError:
		_, inner := stripMarkers(e.err)
		return true, inner
	case *resultError:
		_, inner := stripMarkers(e.err)
		return true, inner
	case interface{ Unwrap() error }:
		changed, inner := stripMarkers(e.Unwrap())
		if !changed {
			return false, err
		}
		return true, &unmarked{message: err.Error(), causes: slices.DeleteFunc([]error{inner}, isNil)}
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		kept := make([]error, 0, len(children))
		for _, child := range children {
			ch, c := stripMarkers(child)
			changed = changed || ch
			if c != nil {
				kept = append(kept, c)
			}
		}
		if !changed {
			return false, err
		}
		return true, &unmarked{message: err.Error(), causes: kept}
	}
	return false, err
}

func isNil(err error) bool { return err == nil }

// unmarked stands in for a wrapper whose tree held a boundary marker: it keeps
// the wrapper's message and unwraps to its children with the markers removed.
type unmarked struct {
	message string
	causes  []error
}

func (e *unmarked) Error() string   { return e.message }
func (e *unmarked) Unwrap() []error { return e.causes }

// rolledUp is a multi-item command's error over its failed items. Its code
// may be canonical or domain, held by a rule or kept from the failures, so it
// implements the coded-error interfaces itself instead of being built from a
// Code.
type rolledUp struct {
	code, message, fix, retryAfter string
	exit                           int
	causes                         []error
}

func (e *rolledUp) Error() string      { return e.message }
func (e *rolledUp) Code() string       { return e.code }
func (e *rolledUp) Fix() string        { return e.fix }
func (e *rolledUp) RetryAfter() string { return e.retryAfter }
func (e *rolledUp) ExitCode() int      { return e.exit }
func (e *rolledUp) Unwrap() []error    { return e.causes }
