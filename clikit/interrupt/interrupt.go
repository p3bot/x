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
// It is a coded error with the INTERRUPTED code.
type Error struct {
	Signal syscall.Signal
}

func (e *Error) Error() string {
	return fmt.Sprintf("interrupted by signal %d (%s)", int(e.Signal), e.Signal)
}

// Code returns INTERRUPTED.
func (e *Error) Code() string { return codeInterrupted.String() }

// Fix returns the action after an interrupt.
func (e *Error) Fix() string { return "rerun the command to finish the interrupted operation" }

// ExitCode returns the payload exit code of INTERRUPTED.
func (e *Error) ExitCode() int { return codeInterrupted.Exit() }

// Outcome returns the error the CLI's error boundary reports for err, which
// work returned under ctx: the *Error that cancelled ctx when a signal did,
// else err. A nil err, or one already printed, is returned unchanged, because
// work has then already reported its outcome.
func Outcome(ctx context.Context, err error) error {
	if err == nil || fault.IsPrinted(err) {
		return err
	}
	if e, ok := errors.AsType[*Error](context.Cause(ctx)); ok {
		return e
	}
	return err
}

// Run calls work with a context cancelled on the first SIGINT or SIGTERM.
//
// When a signal was caught, Run returns its *Error with the exit code pinned
// at 128+signum by fault.WithFinalExit, whatever work returned, nil included.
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
		final := fault.WithFinalExit(128+int(e.Signal), e)
		if err == nil || fault.IsPrinted(err) {
			return fault.MarkPrinted(final)
		}
		return final
	}
	return err
}

func newError(s os.Signal) *Error {
	// Notify delivers only the signals registered above, which are
	// syscall.Signal values on every supported platform.
	sig, _ := s.(syscall.Signal)
	return &Error{Signal: sig}
}
