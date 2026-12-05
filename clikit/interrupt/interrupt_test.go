package interrupt_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"syscall"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/interrupt"
)

func TestRunWithoutSignal(t *testing.T) {
	coded := fault.CodeNotFound.New("no such ticket", "tk list")
	tests := []struct {
		name     string
		ret      error
		wantExit int
	}{
		{"success", nil, fault.ExitSuccess},
		{"coded failure", coded, fault.ExitNotFound},
		{"plain failure", errors.New("boom"), fault.ExitFailure},
	}
	for _, tt := range tests {
		var sawLive bool
		err := interrupt.Run(func(ctx context.Context) error {
			sawLive = ctx.Err() == nil
			return tt.ret
		})
		if !sawLive {
			t.Errorf("%s: work got a cancelled context", tt.name)
		}
		if !errors.Is(err, tt.ret) || fmt.Sprintf("%T", err) != fmt.Sprintf("%T", tt.ret) {
			t.Errorf("%s: Run = %#v, want work's error %#v unchanged", tt.name, err, tt.ret)
		}
		if got := fault.ExitCode(err); got != tt.wantExit {
			t.Errorf("%s: exit %d, want %d", tt.name, got, tt.wantExit)
		}
	}
}

func TestRunCancelsWhenWorkReturns(t *testing.T) {
	var kept context.Context
	if err := interrupt.Run(func(ctx context.Context) error {
		kept = ctx
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if kept.Err() == nil {
		t.Error("context still live after Run returned")
	}
	if _, ok := errors.AsType[*interrupt.Error](context.Cause(kept)); ok {
		t.Error("context cause is an interrupt although no signal arrived")
	}
}

func TestErrorMessage(t *testing.T) {
	e := &interrupt.Error{Signal: 2}
	if got, want := e.Error(), "interrupted by signal 2 ("+e.Signal.String()+")"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestErrorPayload(t *testing.T) {
	err := fmt.Errorf("list: %w", &interrupt.Error{Signal: syscall.SIGINT})
	p := fault.Payload(err)
	if p.Code != "INTERRUPTED" || p.Fix == "" || p.Transient() {
		t.Errorf("Payload = %+v, want code INTERRUPTED with a fix, not transient", *p)
	}
	if got := p.Exit(); got != fault.ExitFailure {
		t.Errorf("payload exit = %d, want %d", got, fault.ExitFailure)
	}
}

func TestOutcome(t *testing.T) {
	signalled, cancel := context.WithCancelCause(context.Background())
	sig := &interrupt.Error{Signal: syscall.SIGTERM}
	cancel(sig)
	cancelled, cancelPlain := context.WithCancel(context.Background())
	cancelPlain()
	failure := errors.New("disk full")
	printed := fault.MarkPrinted(failure)
	coded := fault.CodeNotFound.New("gone", "list").WithCause(failure)
	both := errors.Join(context.Canceled, failure)
	carried := interrupt.Outcome(signalled, failure)

	for _, tt := range []struct {
		name string
		ctx  context.Context
		err  error
	}{
		{"no signal", context.Background(), failure},
		{"plain cancellation", cancelled, failure},
		{"nil error", signalled, nil},
		{"printed error", signalled, printed},
		{"error Outcome already returned", signalled, carried},
		{"wrapped error Outcome already returned", signalled, fmt.Errorf("sync: %w", carried)},
	} {
		if got := interrupt.Outcome(tt.ctx, tt.err); got != tt.err { //nolint:errorlint // identity is the contract
			t.Errorf("%s: Outcome = %v, want %v unchanged", tt.name, got, tt.err)
		}
	}

	const base = "interrupted by signal 15 (terminated)"
	for _, tt := range []struct {
		name  string
		err   error
		want  string
		wraps error
	}{
		{"cancellation", context.Canceled, base, sig},
		{"wrapped cancellation", fmt.Errorf("fetch: %w", context.Canceled), base, sig},
		{"cancellation cause", fmt.Errorf("fetch: %w", sig), base, sig},
		{"joined cancellations", errors.Join(context.Canceled, sig), base, sig},
		{"coded cancellation", fault.CodeNotFound.New("gone", "list").WithCause(context.Canceled), base, sig},
		{"failure", fmt.Errorf("saving: %w", failure), base + ": saving: disk full", failure},
		{"deadline", context.DeadlineExceeded, base + ": context deadline exceeded", context.DeadlineExceeded},
		{"coded failure", coded, base + ": gone", failure},
		{"coded error over one Outcome returned", fault.CodeNotFound.New("gone", "list").WithCause(carried), base + ": gone", failure},
		{"cancellation and failure", both, base + ": context canceled\ndisk full", failure},
	} {
		got := interrupt.Outcome(signalled, tt.err)
		if got.Error() != tt.want || !errors.Is(got, tt.wraps) {
			t.Errorf("%s: Outcome = %q, want %q wrapping %v", tt.name, got, tt.want, tt.wraps)
		}
		if !errors.Is(got, context.Cause(signalled)) || errors.Is(got, &interrupt.Error{Signal: syscall.SIGINT}) {
			t.Errorf("%s: Outcome = %v, want a match for SIGTERM only", tt.name, got)
		}
		p := fault.Payload(got)
		if p.Code != "INTERRUPTED" || p.Exit() != fault.ExitFailure {
			t.Errorf("%s: payload code %s exit %d, want INTERRUPTED exit 1", tt.name, p.Code, p.Exit())
		}
	}
}

func TestOutcomeKeepsResult(t *testing.T) {
	signalled, cancel := context.WithCancelCause(context.Background())
	sig := &interrupt.Error{Signal: syscall.SIGTERM}
	cancel(sig)
	partial := fault.MustDomain("PARTIAL_FAILURE", fault.ExitFailure).New("1 of 2 tools failed", "")
	warn := fault.WarningPayload{Code: "SKIPPED", Message: "kagi already installed"}
	const base = "interrupted by signal 15 (terminated)"

	for _, tt := range []struct {
		name     string
		ctx      context.Context
		err      error
		wantMsg  string
		wraps    error
		wantCode string
	}{
		{"cancellation", signalled, fault.WithResult(context.Canceled, "tk", warn), base, sig, "INTERRUPTED"},
		{"wrapped cancellation", signalled, fmt.Errorf("install: %w", fault.WithResult(context.Canceled, "tk", warn)), base, sig, "INTERRUPTED"},
		{"failure", signalled, fault.WithResult(partial, "tk", warn), base + ": 1 of 2 tools failed", partial, "INTERRUPTED"},
		{"no signal", context.Background(), fault.WithResult(partial, "tk", warn), "1 of 2 tools failed", partial, "PARTIAL_FAILURE"},
	} {
		got := interrupt.Outcome(tt.ctx, tt.err)
		if got.Error() != tt.wantMsg || !errors.Is(got, tt.wraps) {
			t.Errorf("%s: Outcome = %q, want %q wrapping %v", tt.name, got, tt.wantMsg, tt.wraps)
		}
		if code := fault.Payload(got).Code; code != tt.wantCode {
			t.Errorf("%s: payload code = %s, want %s", tt.name, code, tt.wantCode)
		}
		if _, ok := errors.AsType[*interrupt.Error](got); ok != (tt.wantCode == "INTERRUPTED") {
			t.Errorf("%s: errors.As(*interrupt.Error) = %v", tt.name, ok)
		}
		v, warnings, ok := fault.Result(got)
		if !ok || v != "tk" || !reflect.DeepEqual(warnings, []fault.WarningPayload{warn}) {
			t.Errorf("%s: Result = %v, %v, %v; want tk with the warning", tt.name, v, warnings, ok)
		}
	}
}
