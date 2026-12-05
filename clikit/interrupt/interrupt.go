// Package interrupt runs a CLI invocation under a context that SIGINT or
// SIGTERM cancels, and turns a caught signal into the 128+signum exit code.
//
// main calls Run once, prints any error that reached it unprinted, and hands
// the result to fault.ExitCode, which stays the single exit decision:
//
//	func main() {
//		err := interrupt.Run(cli.Execute)
//		err = output.New(os.Stdout, os.Stderr, mode.Modes{}).Err(err)
//		os.Exit(fault.ExitCode(err))
//	}
//
// An interrupted run reports the INTERRUPTED code, which this package owns.
// Work usually returns the cancellation error it saw, so the CLI's error
// boundary passes its error through Outcome before printing it.
//
// The first signal cancels the context and restores the default action, so a
// second signal ends the process even when work ignores cancellation. On
// Windows, Ctrl-C and Ctrl-Break arrive as SIGINT and exit 130. Closing the
// console, logging off, and shutting down arrive as SIGTERM, which cancels
// the context, but Windows still ends the process after a short timeout, so
// cleanup must be quick.
package interrupt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/p3bot/x/clikit/fault"
)

// codeInterrupted is the domain code of an interrupted run. Its exit code
// classifies the payload as do not retry blindly, because something outside
// the run stopped it; the process itself exits 128+signum.
var codeInterrupted = fault.MustDomain("INTERRUPTED", fault.ExitFailure)

// Error reports that a signal interrupted the run. It is the cancellation
// cause of the context Run passes to work, so code inside work detects an
// interrupt on any derived context with errors.As(context.Cause(ctx), &e).
// It is a coded error with the INTERRUPTED code. The one Outcome or Run returns
// also wraps and shows the error work returned, unless that only reports the
// cancellation.
type Error struct {
	Signal syscall.Signal
	work   error
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("interrupted by signal %d (%s)", int(e.Signal), e.Signal)
	if e.work != nil {
		msg += ": " + e.work.Error()
	}
	return msg
}

// Unwrap returns the error work returned, or nil when it had none to add.
func (e *Error) Unwrap() error { return e.work }

// Is reports whether target is an interrupt by the same signal, so an *Error
// carrying work's error still matches the cancellation cause.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Signal == e.Signal
}

// withWork returns e carrying err, or e when err adds nothing to it. An err that
// already reports an interrupt and its failure is returned unchanged. When err
// only reports the cancellation but carries a result, e carries that result.
func (e *Error) withWork(err error) error {
	if err == nil {
		return e
	}
	if onlyCancellation(err) {
		if v, warnings, ok := fault.Result(err); ok {
			return fault.WithResult(e, v, warnings...)
		}
		return e
	}
	prior, ok := errors.AsType[*Error](err)
	if ok && prior.work != nil && fault.Payload(err).Code == codeInterrupted.String() {
		return err
	}
	return &Error{Signal: e.Signal, work: err}
}

// onlyCancellation reports whether every innermost error of err is a
// cancellation, so a failure joined to one is not mistaken for it.
func onlyCancellation(err error) bool {
	switch u := err.(type) { //nolint:errorlint // visits each error in the tree itself
	case interface{ Unwrap() []error }:
		errs := u.Unwrap()
		for _, e := range errs {
			if !onlyCancellation(e) {
				return false
			}
		}
		return len(errs) > 0
	case interface{ Unwrap() error }:
		if inner := u.Unwrap(); inner != nil {
			return onlyCancellation(inner)
		}
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e.work == nil
	}
	return errors.Is(err, context.Canceled)
}

// Code returns INTERRUPTED.
func (e *Error) Code() string { return codeInterrupted.String() }

// Fix returns the action after an interrupt.
func (e *Error) Fix() string { return "rerun the command to finish the interrupted operation" }

// ExitCode returns the payload exit code of INTERRUPTED.
func (e *Error) ExitCode() int { return codeInterrupted.Exit() }

// Outcome returns the error the CLI's error boundary reports for err, which
// work returned under ctx.
//
// A nil err, or one already printed, is returned unchanged, because work has
// then already reported its outcome. Otherwise, when a signal cancelled ctx,
// Outcome returns the *Error that did, carrying err unless err only reports
// the cancellation. Otherwise it returns err. A result err carries from
// fault.WithResult survives either way: when err only reports the
// cancellation, the *Error is returned wrapped by fault.WithResult with that
// result and its warnings.
func Outcome(ctx context.Context, err error) error {
	if err == nil || fault.IsPrinted(err) {
		return err
	}
	if e, ok := errors.AsType[*Error](context.Cause(ctx)); ok {
		return e.withWork(err)
	}
	return err
}

// Run calls work with a context cancelled on the first SIGINT or SIGTERM.
//
// When a signal was caught, Run returns its *Error with the exit code pinned
// at 128+signum by fault.WithFinalExit, whatever work returned, nil included.
// It carries an unprinted error from work as Outcome's does.
// That error is marked printed when work returned nil or a printed error,
// since work has then already reported its outcome. Otherwise Run returns
// work's error unchanged. Signal handling is process-wide, so Run must not be
// called while another call is in progress.
func Run(work func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case s := <-sigs:
			// Stopping before cancel guarantees that once work sees the
			// cancellation, a second signal takes the default action.
			signal.Stop(sigs)
			cancel(newError(s))
		case <-done:
		}
	}()

	err := work(ctx)
	signal.Stop(sigs)
	close(done)
	<-watched
	// A signal delivered before Stop but not taken by the watcher still counts.
	select {
	case s := <-sigs:
		cancel(newError(s))
	default:
	}

	if e, ok := errors.AsType[*Error](context.Cause(ctx)); ok {
		exit := 128 + int(e.Signal)
		if err == nil || fault.IsPrinted(err) {
			return fault.MarkPrinted(fault.WithFinalExit(exit, e))
		}
		return fault.WithFinalExit(exit, e.withWork(err))
	}
	return err
}

func newError(s os.Signal) *Error {
	// Notify delivers only the signals registered above, which are
	// syscall.Signal values on every supported platform.
	sig, _ := s.(syscall.Signal)
	return &Error{Signal: sig}
}
