package fault

import (
	"errors"
	"fmt"
	"slices"
)

// Error is a coded error built by Code.New. It implements every coded-error
// interface, so Payload reads all of its fields. Its With methods return a
// modified copy, so a package-level Error is safe to derive from.
type Error struct {
	code        Code
	message     string
	fix         string
	validValues []string
	retryAfter  string
	details     [][2]string
	cause       error
}

// Error returns the message.
func (e *Error) Error() string { return e.message }

// Unwrap returns the cause set by WithCause.
func (e *Error) Unwrap() error { return e.cause }

// Code returns the payload code.
func (e *Error) Code() string { return e.code.name }

// Fix returns the next command or action.
func (e *Error) Fix() string { return e.fix }

// ValidValues returns a copy of the accepted values, or nil when the accepted
// set is open.
func (e *Error) ValidValues() []string { return slices.Clone(e.validValues) }

// RetryAfter returns the retry hint in the duration grammar, or "".
func (e *Error) RetryAfter() string { return e.retryAfter }

// Details returns a copy of the facts set by WithDetails.
func (e *Error) Details() [][2]string { return slices.Clone(e.details) }

// ExitCode returns the exit code of the Code that built e.
func (e *Error) ExitCode() int { return e.code.exit }

// WithFix returns a copy of e with another fix, for a caller that knows the
// next action better than the package that raised e.
func (e *Error) WithFix(fix string) *Error {
	c := *e
	c.fix = fix
	return &c
}

// WithValidValues returns a copy of e that lists the accepted values.
func (e *Error) WithValidValues(values ...string) *Error {
	c := *e
	c.validValues = slices.Clone(values)
	return &c
}

// WithRetryAfter returns a copy of e with a retry hint in the duration grammar.
func (e *Error) WithRetryAfter(d string) *Error {
	c := *e
	c.retryAfter = d
	return &c
}

// WithDetails returns a copy of e that carries the key-value pairs as its
// details, in order; see Details for the rules a pair follows.
func (e *Error) WithDetails(pairs ...[2]string) *Error {
	c := *e
	c.details = slices.Clone(pairs)
	return &c
}

// WithCause returns a copy of e that wraps cause, so errors.Is and errors.As
// still reach it. Payload never reads coded fields from the cause.
func (e *Error) WithCause(cause error) *Error {
	c := *e
	c.cause = cause
	return &c
}

// exitError fixes the process exit code for the error it wraps.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.err.Error()
}

func (e *exitError) Unwrap() error { return e.err }

// WithFinalExit returns an error that wraps err and pins the process exit
// code at code, which ExitCode then returns without consulting err's payload.
// Use it once an exit code is decided, such as when an error is printed or a
// signal is caught. A nil err is allowed and reads as "exit status <code>".
func WithFinalExit(code int, err error) error {
	return &exitError{code: code, err: err}
}

// printedError marks an error that has already been written for the user.
type printedError struct {
	err error
}

func (e *printedError) Error() string { return e.err.Error() }
func (e *printedError) Unwrap() error { return e.err }

// MarkPrinted returns err marked as already written, so the error boundary and
// main do not print it a second time. It returns nil for a nil err.
func MarkPrinted(err error) error {
	if err == nil {
		return nil
	}
	return &printedError{err: err}
}

// IsPrinted reports whether err, or any error in its chain, was marked by
// MarkPrinted.
func IsPrinted(err error) bool {
	_, ok := errors.AsType[*printedError](err)
	return ok
}

// resultError carries a command's result and warnings on the error it failed
// with, for the error boundary to report together.
type resultError struct {
	err      error
	result   any
	warnings []WarningPayload
}

func (e *resultError) Error() string { return e.err.Error() }
func (e *resultError) Unwrap() error { return e.err }

// WithResult returns an error that wraps err and carries v and the warnings,
// so a command that fails part-way still reports what it did. Error and Unwrap
// pass through to err, so Payload, ExitCode, errors.Is, and errors.As see err
// unchanged; Result reads v and the warnings back. It panics on a nil err,
// because a result without an error is a success and belongs in Output.Data.
func WithResult(err error, v any, warnings ...WarningPayload) error {
	if err == nil {
		panic("fault: WithResult with a nil error")
	}
	return &resultError{err: err, result: v, warnings: slices.Clone(warnings)}
}

// Result returns the result and warnings carried by the first error in err's
// chain created by WithResult, so the outermost carrier wins, and reports
// whether there was one. The warnings are a copy.
func Result(err error) (v any, warnings []WarningPayload, ok bool) {
	e, ok := errors.AsType[*resultError](err)
	if !ok {
		return nil, nil, false
	}
	return e.result, slices.Clone(e.warnings), true
}
