package githost

import (
	"errors"
	"fmt"
	"time"
)

// coded is an error carrying a code, as clikit/fault's Coder reads it.
type coded interface {
	error
	Code() string
}

// RefusedError is a driver failure the host refused for good, such as a
// token that cannot write: the attempt wrote nothing, and the call is not
// retried. Err carries the canonical code.
type RefusedError struct{ Err error }

func (e *RefusedError) Error() string {
	if e.Err == nil {
		return "refused"
	}
	return "refused: " + e.Err.Error()
}
func (e *RefusedError) Unwrap() error { return e.Err }

// RateLimitedError is a driver request the host turned away for its rate
// limit: nothing was written. RetryAfter is the wait the host asked for, or
// zero when it named none.
type RateLimitedError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("rate limited, retry after %s: %v", e.RetryAfter, e.Err)
}
func (e *RateLimitedError) Unwrap() error { return e.Err }

// MissingObjectError is the cause of the NOT_FOUND a fetch returns when the host
// does not hold an id it asked for. It tells that from a repository that is not
// found, which has the same code.
type MissingObjectError struct {
	// ID is the first such id the host named; others may be missing too.
	ID  string
	Err error
}

func (e *MissingObjectError) Error() string { return "the git host does not hold object " + e.ID }
func (e *MissingObjectError) Unwrap() error { return e.Err }

// NotSentError is a driver failure before the attempt sent any request that
// can move a ref, such as an object upload that timed out: the attempt moved
// no ref. A refusal or a rate limit at that point is still a *RefusedError or
// a *RateLimitedError.
type NotSentError struct {
	// Local marks a cause on this machine, such as a commit the repository
	// to send from lacks, which a retry cannot clear. Any other cause is the
	// host's or the network's, and is retried.
	Local bool
	Err   error
}

func (e *NotSentError) Error() string {
	return "failed before any ref update was sent: " + e.Err.Error()
}
func (e *NotSentError) Unwrap() error { return e.Err }

// notSent marks err as a failure before any ref update was sent. A refusal, a
// rate limit, and an error already marked are returned as they are.
func notSent(err error, local bool) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*RefusedError](err); ok {
		return err
	}
	if _, ok := errors.AsType[*RateLimitedError](err); ok {
		return err
	}
	if _, ok := errors.AsType[*NotSentError](err); ok {
		return err
	}
	return &NotSentError{Local: local, Err: err}
}

// Outcome is how a write ended. Every write that returns no error has one.
type Outcome int

// Outcomes. The zero Outcome is not one.
const (
	// Applied: every ref is in its requested end state. On a successful
	// driver return this call put them there; after a failed attempt, a
	// delete read absent may have been made by another writer.
	Applied Outcome = iota + 1
	// Lost: another writer moved a ref, so nothing this call asked for
	// landed. Each ref is RefLost or RefUnchanged. A rerun must start from
	// the observed values.
	Lost
	// Unresolved: whether the write landed cannot be told. Nothing about
	// the refs may be assumed.
	Unresolved
)

func (o Outcome) String() string {
	switch o {
	case Applied:
		return "applied"
	case Lost:
		return "lost"
	case Unresolved:
		return "unresolved"
	}
	return fmt.Sprintf("Outcome(%d)", int(o))
}

// RefOutcome is how one ref of a write ended.
type RefOutcome int

// Ref outcomes. The zero RefOutcome is not one.
const (
	// RefApplied: at the value this call asked for. A value that is not
	// absent proves this call wrote it; a delete read absent does not, as
	// another writer may have deleted the ref. Such a delete is RefApplied
	// only in an Applied call: RefUnknown in an Unresolved one, RefLost in a
	// Lost one.
	RefApplied RefOutcome = iota + 1
	// RefUnchanged: at its expected old value.
	RefUnchanged
	// RefLost: at a value another writer set, or a delete read absent that
	// this call cannot have made.
	RefLost
	// RefUnknown: not read back, or a delete read absent in an Unresolved
	// call, which proves nothing.
	RefUnknown
)

func (o RefOutcome) String() string {
	switch o {
	case RefApplied:
		return "applied"
	case RefUnchanged:
		return "unchanged"
	case RefLost:
		return "lost"
	case RefUnknown:
		return "unknown"
	}
	return fmt.Sprintf("RefOutcome(%d)", int(o))
}

// RefResult is one ref of a write.
type RefResult struct {
	Name    string
	Outcome RefOutcome
	// Observed is the ref's value as the host last confirmed it: the new
	// value on success, the value read back after a failure, or the zero
	// RefValue when it was not read.
	Observed RefValue
}

// Result is a resolved write.
type Result struct {
	Outcome Outcome
	// Refs holds one result per update, in update order.
	Refs []RefResult
	// Written is the id of the sent commit as the host holds it, set when
	// the write is Applied and sent one.
	Written string
	Cost    Cost
	// Cause is the failure that left an Unresolved write unknown.
	Cause error
}

// readBack is the per-ref state after a failed or ambiguous write.
type readBack struct {
	outcome Outcome
	// unchanged: every ref is at its expected old value, so nothing landed
	// and the write may be retried. outcome is unset then.
	unchanged bool
	refs      []RefResult
}

// resolve judges a write from the refs read back after a failure, taking
// the first rule that matches. observed nil means the read-back could not
// be completed.
func resolve(updates []RefUpdate, observed map[string]RefValue) readBack {
	refs := make([]RefResult, len(updates))
	for i, u := range updates {
		refs[i] = RefResult{Name: u.Name, Outcome: RefUnknown}
	}
	if observed == nil {
		return readBack{outcome: Unresolved, refs: refs}
	}
	allEnd, anyAtNew, anyThird, anyDeleteAbsent := true, false, false, false
	for i, u := range updates {
		got := observed[u.Name]
		refs[i].Observed = got
		atNew, atOld := got == u.New, got == u.Old
		allEnd = allEnd && atNew
		switch {
		case atNew && u.New.IsAbsent():
			anyDeleteAbsent = true
		case atNew:
			anyAtNew = true
		case !atOld:
			anyThird = true
		}
	}
	switch {
	case allEnd:
		for i := range refs {
			refs[i].Outcome = RefApplied
		}
		return readBack{outcome: Applied, refs: refs}
	case anyAtNew:
		for i, u := range updates {
			refs[i].Outcome = refOutcome(u, refs[i].Observed, RefUnknown)
		}
		return readBack{outcome: Unresolved, refs: refs}
	case anyThird || anyDeleteAbsent:
		for i, u := range updates {
			refs[i].Outcome = refOutcome(u, refs[i].Observed, RefLost)
		}
		return readBack{outcome: Lost, refs: refs}
	}
	// No ref is at a new value or a third value, so every ref is at its old.
	for i := range refs {
		refs[i].Outcome = RefUnchanged
	}
	return readBack{unchanged: true, refs: refs}
}

// sentWrite is an attempt that may have moved its refs: the updates it asked
// for, and the id the host holds the sent commit under.
type sentWrite struct {
	updates []RefUpdate
	written string
}

// resolveAny judges the attempts that may have landed, oldest first, from one
// read of their refs. Any of them may be the one that landed, late. It returns
// the first that reads as applied, else the first that reads as unresolved,
// and otherwise the latest, with the written id of the attempt it chose.
// Whether the refs are unchanged is the same for every attempt, as their
// expected old values are.
func resolveAny(sent []sentWrite, observed map[string]RefValue) (readBack, string) {
	for _, want := range []Outcome{Applied, Unresolved} {
		for _, s := range sent {
			if rb := resolve(s.updates, observed); rb.outcome == want {
				return rb, s.written
			}
		}
	}
	last := sent[len(sent)-1]
	return resolve(last.updates, observed), last.written
}

// refOutcome is one ref's outcome in an Unresolved or Lost call; a delete
// read absent takes deleted, since it proves nothing about who deleted.
func refOutcome(u RefUpdate, got RefValue, deleted RefOutcome) RefOutcome {
	switch {
	case got == u.Old:
		return RefUnchanged
	case got == u.New && u.New.IsAbsent():
		return deleted
	case got == u.New:
		return RefApplied
	}
	return RefLost
}

// checkReadBack fails unless observed holds a known value for every update,
// so a driver that answers short is a read-back that could not be completed.
func checkReadBack(updates []RefUpdate, observed map[string]RefValue) error {
	for _, u := range updates {
		if err := observed[u.Name].validate(); err != nil {
			return fmt.Errorf("githost: read-back of %s: %w", u.Name, err)
		}
	}
	return nil
}
