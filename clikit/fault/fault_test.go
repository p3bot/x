package fault_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"testing"

	"github.com/p3bot/x/clikit/fault"
)

// fixOnly is declared outside package fault and implements only Code and
// Fix, proving a package can produce payloads without importing fault.
type fixOnly struct {
	code, fix string
}

func (e fixOnly) Error() string { return "fix only failed" }
func (e fixOnly) Code() string  { return e.code }
func (e fixOnly) Fix() string   { return e.fix }

// domainErr carries every optional property, including a domain exit code.
type domainErr struct {
	code  string
	exit  int
	cause error
}

func (e *domainErr) Error() string         { return "domain failed" }
func (e *domainErr) Unwrap() error         { return e.cause }
func (e *domainErr) Code() string          { return e.code }
func (e *domainErr) Fix() string           { return "inner fix" }
func (e *domainErr) ValidValues() []string { return []string{"a", "b"} }
func (e *domainErr) RetryAfter() string    { return "30s" }
func (e *domainErr) ExitCode() int         { return e.exit }

func TestPayload(t *testing.T) {
	inner := &domainErr{code: "INNER_DOMAIN", exit: fault.ExitConflict}
	tests := []struct {
		name string
		err  error
		want fault.ErrorPayload
		exit int
	}{
		{
			name: "local type with only code and fix takes the table's exit code",
			err:  fixOnly{code: "NOT_FOUND", fix: "list them first"},
			want: fault.ErrorPayload{Code: "NOT_FOUND", Message: "fix only failed", Fix: "list them first"},
			exit: fault.ExitNotFound,
		},
		{
			name: "plain error is unknown",
			err:  errors.New("boom"),
			want: fault.ErrorPayload{Code: fault.CodeUnknown.String(), Message: "boom"},
			exit: fault.ExitFailure,
		},
		{
			name: "empty message is described by type",
			err:  errors.New(""),
			want: fault.ErrorPayload{Code: fault.CodeUnknown.String(), Message: "unclassified failure (*errors.errorString)"},
			exit: fault.ExitFailure,
		},
		{
			name: "coded error with an empty message names its code",
			err:  fault.CodeNotFound.New("", "list pages"),
			want: fault.ErrorPayload{Code: "NOT_FOUND", Message: "NOT_FOUND failure with no message (*fault.Error)", Fix: "list pages", ExitCode: fault.ExitNotFound},
			exit: fault.ExitNotFound,
		},
		{
			name: "wrapped coded error keeps the whole message and the inner code",
			err:  fmt.Errorf("context: %w", fault.CodeNotFound.New("page missing", "list pages")),
			want: fault.ErrorPayload{Code: "NOT_FOUND", Message: "context: page missing", Fix: "list pages", ExitCode: fault.ExitNotFound},
			exit: fault.ExitNotFound,
		},
		{
			name: "domain code supplies its own exit code",
			err:  inner,
			want: fault.ErrorPayload{
				Code: "INNER_DOMAIN", Message: "domain failed", Fix: "inner fix",
				ValidValues: []string{"a", "b"}, RetryAfter: "30s", ExitCode: fault.ExitConflict,
			},
			exit: fault.ExitConflict,
		},
		{
			name: "canonical code ignores a domain exit code",
			err:  &domainErr{code: "INVALID_ARGUMENT", exit: fault.ExitConflict},
			want: fault.ErrorPayload{
				Code: "INVALID_ARGUMENT", Message: "domain failed", Fix: "inner fix",
				ValidValues: []string{"a", "b"}, RetryAfter: "30s", ExitCode: fault.ExitConflict,
			},
			exit: fault.ExitUsage,
		},
		{
			name: "domain code without an exit code exits 1",
			err:  fixOnly{code: "SOMETHING_ODD", fix: "look closer"},
			want: fault.ErrorPayload{Code: "SOMETHING_ODD", Message: "fix only failed", Fix: "look closer"},
			exit: fault.ExitFailure,
		},
		{
			name: "outer coded wrapper does not inherit the inner error's fields",
			err:  fault.CodePartialFailure.New("some failed", "retry the failed ones").WithCause(inner),
			want: fault.ErrorPayload{Code: "PARTIAL_FAILURE", Message: "some failed", Fix: "retry the failed ones", ExitCode: fault.ExitFailure},
			exit: fault.ExitFailure,
		},
		{
			name: "outer local coded type without fix leaves fix empty",
			err:  &codeOnly{cause: inner},
			want: fault.ErrorPayload{Code: "OUTER", Message: "outer: domain failed"},
			exit: fault.ExitFailure,
		},
		{
			name: "empty code reads as unknown",
			err:  fixOnly{fix: "f"},
			want: fault.ErrorPayload{Code: fault.CodeUnknown.String(), Message: "fix only failed", Fix: "f"},
			exit: fault.ExitFailure,
		},
		{
			name: "local type with a code that is not UPPER_SNAKE_CASE reads as unknown",
			err:  fixOnly{code: "branch_locked", fix: "f"},
			want: fault.ErrorPayload{Code: fault.CodeUnknown.String(), Message: "fix only failed", Fix: "f"},
			exit: fault.ExitFailure,
		},
		{
			name: "zero Code reads as unknown",
			err:  fault.Code{}.New("missing", "list"),
			want: fault.ErrorPayload{Code: fault.CodeUnknown.String(), Message: "missing", Fix: "list"},
			exit: fault.ExitFailure,
		},
		{
			name: "malformed code exits 1 whatever its exit code",
			err:  &domainErr{code: "locked", exit: fault.ExitConflict},
			want: fault.ErrorPayload{
				Code: fault.CodeUnknown.String(), Message: "domain failed", Fix: "inner fix",
				ValidValues: []string{"a", "b"}, RetryAfter: "30s", ExitCode: fault.ExitConflict,
			},
			exit: fault.ExitFailure,
		},
		{
			name: "fault error with every property",
			err: fault.CodeRateLimited.New("slow down", "wait and retry").
				WithRetryAfter("1m").WithValidValues("x"),
			want: fault.ErrorPayload{
				Code: "RATE_LIMITED", Message: "slow down", Fix: "wait and retry",
				ValidValues: []string{"x"}, RetryAfter: "1m", ExitCode: fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fault.Payload(tt.err)
			if !reflect.DeepEqual(*got, tt.want) {
				t.Errorf("Payload() = %+v, want %+v", *got, tt.want)
			}
			if got.Exit() != tt.exit {
				t.Errorf("Exit() = %d, want %d", got.Exit(), tt.exit)
			}
			if code := fault.ExitCode(tt.err); code != tt.exit {
				t.Errorf("ExitCode() = %d, want %d", code, tt.exit)
			}
		})
	}
}

type codeOnly struct{ cause error }

func (e *codeOnly) Error() string { return "outer: " + e.cause.Error() }
func (e *codeOnly) Unwrap() error { return e.cause }
func (e *codeOnly) Code() string  { return "OUTER" }

func TestPayloadNil(t *testing.T) {
	if p := fault.Payload(nil); p != nil {
		t.Errorf("Payload(nil) = %+v, want nil", p)
	}
}

func TestPayloadClonesValidValues(t *testing.T) {
	values := []string{"a"}
	err := fault.CodeInvalidFields.New("bad", "fix").WithValidValues(values...)
	values[0] = "changed"
	p := fault.Payload(err)
	p.ValidValues[0] = "mutated"
	if got := err.ValidValues(); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("ValidValues() = %v, want [a]", got)
	}
}

func TestExitCode(t *testing.T) {
	coded := fault.CodeNotFound.New("missing", "list")
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil succeeds", nil, fault.ExitSuccess},
		{"plain error fails", errors.New("x"), fault.ExitFailure},
		{"exit-carrying error alone", fault.WithFinalExit(130, nil), 130},
		{"exit-carrying error beats a coded error beneath it", fault.WithFinalExit(130, coded), 130},
		{"exit-carrying error found under a coded wrapper", fault.CodeConflict.New("c", "f").WithCause(fault.WithFinalExit(143, coded)), 143},
		{"exit-carrying error found through %w", fmt.Errorf("run: %w", fault.WithFinalExit(fault.ExitUsage, coded)), fault.ExitUsage},
		{"first exit-carrying error wins", fault.WithFinalExit(4, fault.WithFinalExit(5, nil)), 4},
		{"printed marker alone does not change the code", fault.MarkPrinted(coded), fault.ExitNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fault.ExitCode(tt.err); got != tt.want {
				t.Errorf("ExitCode() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestErrorPayloadExit(t *testing.T) {
	tests := []struct {
		name string
		p    fault.ErrorPayload
		want int
	}{
		{"canonical code ignores its exit code", fault.ErrorPayload{Code: "NOT_FOUND", ExitCode: fault.ExitConflict}, fault.ExitNotFound},
		{"domain code without an exit code fails", fault.ErrorPayload{Code: "QUEUE_BUSY"}, fault.ExitFailure},
		{"domain code keeps a taxonomy exit code", fault.ErrorPayload{Code: "QUEUE_BUSY", ExitCode: fault.ExitConfig}, fault.ExitConfig},
		{"domain code outside the taxonomy fails", fault.ErrorPayload{Code: "QUEUE_BUSY", ExitCode: 42}, fault.ExitFailure},
		{"negative domain exit code fails", fault.ErrorPayload{Code: "QUEUE_BUSY", ExitCode: -1}, fault.ExitFailure},
		{"signal-range domain exit code fails", fault.ErrorPayload{Code: "QUEUE_BUSY", ExitCode: 130}, fault.ExitFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.p.Exit(); got != tt.want {
				t.Errorf("Exit() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestExitCodeIgnoresExitCoderOutsideTaxonomy(t *testing.T) {
	err := fmt.Errorf("run: %w", &domainErr{code: "INNER_DOMAIN", exit: 42})
	if got := fault.ExitCode(err); got != fault.ExitFailure {
		t.Errorf("ExitCode() = %d, want %d", got, fault.ExitFailure)
	}
}

func TestWithFinalExitKeepsChain(t *testing.T) {
	err := fault.WithFinalExit(fault.ExitUsage, fmt.Errorf("open: %w", fs.ErrNotExist))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Error("errors.Is lost the wrapped error")
	}
	if got := err.Error(); got != "open: file does not exist" {
		t.Errorf("Error() = %q", got)
	}
	if got := fault.WithFinalExit(130, nil).Error(); got != "exit status 130" {
		t.Errorf("nil Error() = %q", got)
	}
}

func TestMarkPrinted(t *testing.T) {
	base := fault.CodeNotFound.New("missing", "list")
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"unmarked", base, false},
		{"marked", fault.MarkPrinted(base), true},
		{"marked then wrapped", fmt.Errorf("ctx: %w", fault.MarkPrinted(base)), true},
		{"marked inside an exit error", fault.WithFinalExit(2, fault.MarkPrinted(base)), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fault.IsPrinted(tt.err); got != tt.want {
				t.Errorf("IsPrinted() = %v, want %v", got, tt.want)
			}
		})
	}
	if fault.MarkPrinted(nil) != nil {
		t.Error("MarkPrinted(nil) != nil")
	}
	marked := fault.MarkPrinted(base)
	if !errors.Is(marked, base) || marked.Error() != "missing" {
		t.Errorf("marked error lost its chain or message: %v", marked)
	}
}

func TestErrorWithReturnsCopies(t *testing.T) {
	base := fault.CodeConflict.New("busy", "wait")
	cause := errors.New("cause")
	if got := base.WithFix("retry").Fix(); got != "retry" {
		t.Errorf("WithFix gave the fix %q", got)
	}
	_ = base.WithCause(cause).WithFix("retry").WithValidValues("a").WithRetryAfter("5s").WithDetails([2]string{"k", "v"})
	if base.Fix() != "wait" || base.Unwrap() != nil || base.ValidValues() != nil || base.RetryAfter() != "" || base.Details() != nil {
		t.Errorf("With methods mutated the receiver: %+v", base)
	}
	derived := base.WithCause(cause)
	if !errors.Is(derived, cause) {
		t.Error("WithCause did not wrap the cause")
	}
}

func TestErrorPayloadJSON(t *testing.T) {
	tests := []struct {
		name string
		p    fault.ErrorPayload
		want string
	}{
		{
			name: "transient derived from canonical exit",
			p:    fault.ErrorPayload{Code: "RATE_LIMITED", Message: "slow", Fix: "wait", RetryAfter: "30s"},
			want: `{"code":"RATE_LIMITED","message":"slow","fix":"wait","retry_after":"30s","transient":true}`,
		},
		{
			name: "domain exit 75 is transient",
			p:    fault.ErrorPayload{Code: "QUEUE_BUSY", Message: "busy", Fix: "retry", ExitCode: fault.ExitTransient},
			want: `{"code":"QUEUE_BUSY","message":"busy","fix":"retry","transient":true}`,
		},
		{
			name: "valid values and non-transient",
			p:    fault.ErrorPayload{Code: "INVALID_FIELDS", Message: "bad", Fix: "f", ValidValues: []string{"id"}},
			want: `{"code":"INVALID_FIELDS","message":"bad","fix":"f","valid_values":["id"],"transient":false}`,
		},
		{
			name: "fix is always present",
			p:    fault.ErrorPayload{Code: "UNKNOWN", Message: "m"},
			want: `{"code":"UNKNOWN","message":"m","fix":"","transient":false}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.p)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestWarningPayloadJSON(t *testing.T) {
	got, err := json.Marshal(fault.WarningPayload{Code: "FLAG_DEPRECATED", Message: "old flag"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"code":"FLAG_DEPRECATED","message":"old flag"}`; string(got) != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestErrorPayloadWarning(t *testing.T) {
	t.Parallel()
	p := fault.ErrorPayload{
		Code: "RATE_LIMITED", Message: "slow down", Fix: "retry later", ValidValues: []string{"a"},
		RetryAfter: "5m", Details: fault.Details{{"host", "proxy.golang.org"}}, ExitCode: fault.ExitTransient,
	}
	w := p.Warning()
	want := fault.WarningPayload{Code: "RATE_LIMITED", Message: "slow down", Fix: "retry later", RetryAfter: "5m",
		Details: fault.Details{{"host", "proxy.golang.org"}}}
	if !reflect.DeepEqual(w, want) {
		t.Fatalf("Warning() = %+v, want %+v", w, want)
	}
	// Every warning field has a payload field of the same name it is
	// copied from, so a field added to both is not silently dropped.
	wv, pv := reflect.ValueOf(w), reflect.ValueOf(p)
	for i := range wv.NumField() {
		name := wv.Type().Field(i).Name
		f := pv.FieldByName(name)
		if !f.IsValid() || !reflect.DeepEqual(f.Interface(), wv.Field(i).Interface()) {
			t.Errorf("Warning() does not copy %s", name)
		}
	}
	w.Details[0][1] = "changed"
	if p.Details[0][1] != "proxy.golang.org" {
		t.Error("Warning() shares Details with the payload")
	}
}
