package interrupt_test

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/interrupt"
)

func TestRunWithoutSignal(t *testing.T) {
	coded := fault.New("NOT_FOUND", "no such ticket", "tk list")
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
	failure := errors.New("read: context canceled")
	printed := fault.MarkPrinted(failure)

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want error
	}{
		{"no signal keeps the error", context.Background(), failure, failure},
		{"plain cancellation keeps the error", cancelled, failure, failure},
		{"signal replaces the error", signalled, failure, sig},
		{"signal replaces a coded error", signalled, fault.New("NOT_FOUND", "gone", "list"), sig},
		{"signal keeps a nil error", signalled, nil, nil},
		{"signal keeps a printed error", signalled, printed, printed},
	}
	for _, tt := range tests {
		if got := interrupt.Outcome(tt.ctx, tt.err); !errors.Is(got, tt.want) || fmt.Sprintf("%T", got) != fmt.Sprintf("%T", tt.want) {
			t.Errorf("%s: Outcome = %v, want %v", tt.name, got, tt.want)
		}
	}
}
