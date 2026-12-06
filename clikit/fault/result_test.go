package fault_test

import (
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"testing"

	"github.com/p3bot/x/clikit/fault"
)

func TestWithResultPassesThrough(t *testing.T) {
	inner := fmt.Errorf("installing: %w", fault.CodePartialFailure.New("1 of 2 tools failed", "rerun for snag").
		WithDetails([2]string{"failed", "snag"}).WithCause(fs.ErrPermission))
	carrier := fault.WithResult(inner, []string{"tk"})

	if got, want := carrier.Error(), inner.Error(); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if !reflect.DeepEqual(fault.Payload(carrier), fault.Payload(inner)) {
		t.Errorf("Payload = %+v, want %+v", fault.Payload(carrier), fault.Payload(inner))
	}
	if got, want := fault.ExitCode(carrier), fault.ExitCode(inner); got != want {
		t.Errorf("ExitCode = %d, want %d", got, want)
	}
	if !errors.Is(carrier, fs.ErrPermission) {
		t.Error("errors.Is lost the wrapped error")
	}
	if e, ok := errors.AsType[*fault.Error](carrier); !ok || e.Code() != "PARTIAL_FAILURE" {
		t.Errorf("errors.As found %v, %v", e, ok)
	}
	wrapped := fmt.Errorf("p3bot: %w", carrier)
	if got := fault.Payload(wrapped).Message; got != "p3bot: "+inner.Error() {
		t.Errorf("wrapped message = %q", got)
	}
}

func TestResult(t *testing.T) {
	warn := fault.WarningPayload{Code: fault.WarningFlagDeprecated, Message: "--all is deprecated"}
	base := fault.CodePartialFailure.New("partial", "")
	tests := []struct {
		name         string
		err          error
		wantV        any
		wantWarnings []fault.WarningPayload
		wantOK       bool
	}{
		{name: "nil", err: nil},
		{name: "no carrier", err: base},
		{name: "carrier", err: fault.WithResult(base, "tk", warn), wantV: "tk", wantWarnings: []fault.WarningPayload{warn}, wantOK: true},
		{name: "nil result", err: fault.WithResult(base, nil), wantOK: true},
		{name: "wrapped carrier", err: fmt.Errorf("ctx: %w", fault.WithResult(base, 1)), wantV: 1, wantOK: true},
		{name: "inside exit and printed", err: fault.MarkPrinted(fault.WithFinalExit(130, fault.WithResult(base, 2))), wantV: 2, wantOK: true},
		{name: "outermost wins", err: fault.WithResult(fault.WithResult(base, "inner", warn), "outer"), wantV: "outer", wantOK: true},
		{name: "in a join", err: errors.Join(errors.New("other"), fault.WithResult(base, 3)), wantV: 3, wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, warnings, ok := fault.Result(tt.err)
			if ok != tt.wantOK || !reflect.DeepEqual(v, tt.wantV) || !reflect.DeepEqual(warnings, tt.wantWarnings) {
				t.Errorf("Result() = %v, %v, %v; want %v, %v, %v", v, warnings, ok, tt.wantV, tt.wantWarnings, tt.wantOK)
			}
		})
	}
}

func TestWithResultClonesWarnings(t *testing.T) {
	warnings := []fault.WarningPayload{{Code: "A", Message: "a"}}
	err := fault.WithResult(errors.New("failed"), nil, warnings...)
	warnings[0].Code = "CHANGED"
	_, got, _ := fault.Result(err)
	if got[0].Code != "A" {
		t.Errorf("WithResult kept the caller's slice: %q", got[0].Code)
	}
	got[0].Code = "CHANGED"
	if _, again, _ := fault.Result(err); again[0].Code != "A" {
		t.Errorf("Result returned the carrier's slice: %q", again[0].Code)
	}
}

func TestWithResultNilPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("WithResult(nil, v) did not panic")
		}
	}()
	_ = fault.WithResult(nil, "v")
}
