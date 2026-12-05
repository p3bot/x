//go:build unix

package interrupt_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/interrupt"
	"github.com/p3bot/x/clikit/mode"
	"github.com/p3bot/x/clikit/output"
)

// These tests signal the test process itself, so none may run in parallel:
// a signal sent outside Run would take its default action and end the run.

func signalSelf(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatalf("send %v: %v", sig, err)
	}
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("context not cancelled within 10s of the signal")
	}
}

func TestRunSignal(t *testing.T) {
	tests := []struct {
		name        string
		sig         syscall.Signal
		ret         error
		wantExit    int
		wantPrinted bool
		wantCarried bool
	}{
		{"SIGINT, work returns nil", syscall.SIGINT, nil, 130, true, false},
		{"SIGTERM, work returns nil", syscall.SIGTERM, nil, 143, true, false},
		{"SIGINT, work returns ctx.Err", syscall.SIGINT, context.Canceled, 130, false, false},
		{"SIGTERM, work returns a coded error", syscall.SIGTERM, fault.CodeWaitTimeout.New("gave up", "retry"), 143, false, true},
		{"SIGINT, work returns a printed error", syscall.SIGINT, fault.MarkPrinted(context.Canceled), 130, true, false},
	}
	for _, tt := range tests {
		var cause error
		err := interrupt.Run(func(ctx context.Context) error {
			derived, cancel := context.WithTimeout(ctx, time.Hour)
			defer cancel()
			signalSelf(t, tt.sig)
			waitDone(t, derived.Done())
			cause = context.Cause(derived)
			return tt.ret
		})

		var fromCause *interrupt.Error
		if !errors.As(cause, &fromCause) || fromCause.Signal != tt.sig {
			t.Errorf("%s: cause on derived context = %v, want *interrupt.Error for %v", tt.name, cause, tt.sig)
		}
		var returned *interrupt.Error
		if !errors.As(err, &returned) || returned.Signal != tt.sig {
			t.Errorf("%s: Run = %v, want *interrupt.Error for %v", tt.name, err, tt.sig)
		}
		if got := tt.ret != nil && errors.Is(err, tt.ret); got != tt.wantCarried {
			t.Errorf("%s: Run = %v, carries work's error = %v, want %v", tt.name, err, got, tt.wantCarried)
		}
		if got := fault.ExitCode(err); got != tt.wantExit {
			t.Errorf("%s: exit %d, want %d", tt.name, got, tt.wantExit)
		}
		if got := fault.IsPrinted(err); got != tt.wantPrinted {
			t.Errorf("%s: IsPrinted = %v, want %v", tt.name, got, tt.wantPrinted)
		}
		if code := fault.Payload(err).Code; code != "INTERRUPTED" {
			t.Errorf("%s: payload code = %q, want INTERRUPTED", tt.name, code)
		}
	}
}

func TestRunSignalKeepsResult(t *testing.T) {
	partial := fault.MustDomain("PARTIAL_FAILURE", fault.ExitFailure).New("1 of 2 tools failed", "")
	tests := []struct {
		name    string
		ret     error
		wantMsg string
	}{
		{"cancellation", fault.WithResult(context.Canceled, "tk"), "interrupted by signal 2 (interrupt)"},
		{"failure", fault.WithResult(partial, "tk"), "interrupted by signal 2 (interrupt): 1 of 2 tools failed"},
	}
	for _, tt := range tests {
		err := interrupt.Run(func(ctx context.Context) error {
			signalSelf(t, syscall.SIGINT)
			waitDone(t, ctx.Done())
			return tt.ret
		})
		if got := fault.ExitCode(err); got != 130 {
			t.Errorf("%s: exit %d, want 130", tt.name, got)
		}
		if code := fault.Payload(err).Code; code != "INTERRUPTED" {
			t.Errorf("%s: payload code = %q, want INTERRUPTED", tt.name, code)
		}
		if err.Error() != tt.wantMsg {
			t.Errorf("%s: Run = %q, want %q", tt.name, err, tt.wantMsg)
		}
		if v, _, ok := fault.Result(err); !ok || v != "tk" {
			t.Errorf("%s: Result = %v, %v; want tk", tt.name, v, ok)
		}
	}
}

// TestBoundaryReportsInterrupt runs the documented flow: work returns the
// cancellation it saw, and the error boundary prints it through Outcome.
func TestBoundaryReportsInterrupt(t *testing.T) {
	modes, err := mode.Detect("tk", mode.Flags{JSON: true}, mode.Env{})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	out := output.New(&stdout, &stderr, modes)
	err = interrupt.Run(func(ctx context.Context) error {
		signalSelf(t, syscall.SIGINT)
		waitDone(t, ctx.Done())
		return out.Err(interrupt.Outcome(ctx, ctx.Err()))
	})
	var env struct {
		Error struct{ Code string } `json:"error"`
	}
	if jerr := json.Unmarshal(stdout.Bytes(), &env); jerr != nil || env.Error.Code != "INTERRUPTED" {
		t.Errorf("stdout = %q (%v), want an envelope with code INTERRUPTED", stdout.String(), jerr)
	}
	if got := fault.ExitCode(err); got != 130 {
		t.Errorf("exit %d, want 130", got)
	}
	if !fault.IsPrinted(err) {
		t.Error("Run's error is not marked printed after the boundary printed it")
	}
}

// TestMainPrintsUnprintedInterrupt runs the documented main: work returns a
// cancellation it never printed, and main's last-resort print reports the
// interrupt without losing 128+signum.
func TestMainPrintsUnprintedInterrupt(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := interrupt.Run(func(ctx context.Context) error {
		signalSelf(t, syscall.SIGTERM)
		waitDone(t, ctx.Done())
		return ctx.Err()
	})
	err = output.New(&stdout, &stderr, mode.Modes{}).Err(err)
	if got := fault.ExitCode(err); got != 143 {
		t.Errorf("exit %d, want 143", got)
	}
	if !strings.Contains(stderr.String(), "INTERRUPTED") || stdout.Len() != 0 {
		t.Errorf("stdout %q, stderr %q; want the INTERRUPTED error on stderr only", stdout.String(), stderr.String())
	}
}

const helperEnv = "CLIKIT_INTERRUPT_HELPER"

// TestSecondSignalKills runs Run in a child process whose work ignores
// cancellation, and checks that the second SIGTERM ends the child.
func TestSecondSignalKills(t *testing.T) {
	if os.Getenv(helperEnv) == "1" {
		secondSignalHelper()
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSecondSignalKills$")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	next := func(want string) {
		t.Helper()
		if !lines.Scan() {
			t.Fatalf("child ended before %q: %v", want, lines.Err())
		}
		switch got := lines.Text(); got {
		case want:
		case "ignored":
			t.Skip("SIGTERM is ignored in this process tree")
		default:
			t.Fatalf("child printed %q, want %q", got, want)
		}
	}

	next("ready")
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	next("cancelled")
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("child Wait = %v, want it killed by SIGTERM", err)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGTERM {
		t.Fatalf("child ended with %v, want killed by SIGTERM", exitErr)
	}
}

func secondSignalHelper() {
	if signal.Ignored(syscall.SIGTERM) {
		fmt.Println("ignored")
		os.Exit(0)
	}
	err := interrupt.Run(func(ctx context.Context) error {
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("cancelled")
		time.Sleep(time.Minute)
		return nil
	})
	fmt.Println("survived:", err)
	os.Exit(0)
}
