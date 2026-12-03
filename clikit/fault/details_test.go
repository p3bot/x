package fault_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"testing"

	"github.com/p3bot/x/clikit/fault"
)

// lockedErr implements Detailer outside package fault, proving a package can
// carry details without importing it.
type lockedErr struct{ cause error }

func (e *lockedErr) Error() string { return "store is locked" }
func (e *lockedErr) Unwrap() error { return e.cause }
func (e *lockedErr) Code() string  { return "LOCKED" }
func (e *lockedErr) Details() [][2]string {
	return [][2]string{{"holder", "grant@laptop"}, {"expires", "2026-11-20T10:02:11+10:00"}}
}

func TestPayloadDetails(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want fault.Details
	}{
		{
			name: "local type supplies details in order",
			err:  fmt.Errorf("checkout: %w", &lockedErr{}),
			want: fault.Details{{"holder", "grant@laptop"}, {"expires", "2026-11-20T10:02:11+10:00"}},
		},
		{
			name: "fault error supplies details",
			err:  testLocked.New("live checkout", "check it in").WithDetails([2]string{"checkout_path", "/tmp/c"}),
			want: fault.Details{{"checkout_path", "/tmp/c"}},
		},
		{
			name: "outer coded error does not inherit inner details",
			err:  testLocked.New("retries exhausted", "retry").WithCause(&lockedErr{}),
		},
		{
			name: "an error without details has none",
			err:  fault.CodeNotFound.New("missing", "list"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fault.Payload(tt.err).Details; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Details = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestErrorDetailsAreCopies(t *testing.T) {
	pairs := [][2]string{{"holder", "ann"}}
	base := testLocked.New("locked", "wait")
	err := base.WithDetails(pairs...)
	pairs[0][1] = "mutated"
	err.Details()[0][1] = "mutated"
	if got := err.Details(); got[0][1] != "ann" {
		t.Errorf("Details = %v, want the value given to WithDetails", got)
	}
	if base.Details() != nil {
		t.Errorf("WithDetails mutated the receiver: %v", base.Details())
	}
}

func TestDetailsLines(t *testing.T) {
	tests := []struct {
		name string
		d    fault.Details
		want [][2]string
	}{
		{
			name: "labels capitalise the first letter and space the underscores",
			d:    fault.Details{{"checkout_path", "/tmp/c"}, {"pid", "4121"}, {"size_cap2", "10MiB"}},
			want: [][2]string{{"Checkout path", "/tmp/c"}, {"Pid", "4121"}, {"Size cap2", "10MiB"}},
		},
		{
			name: "invalid keys are dropped",
			d: fault.Details{
				{"Holder", "a"}, {"holder-name", "b"}, {"_holder", "c"}, {"holder_", "d"},
				{"hold__er", "e"}, {"2holder", "f"}, {"", "g"}, {"höst", "h"}, {"host", "ok"},
			},
			want: [][2]string{{"Host", "ok"}},
		},
		{
			name: "empty values, repeats, and built-in labels are dropped",
			d: fault.Details{
				{"holder", ""}, {"holder", "first"}, {"holder", "second"},
				{"code", "X"}, {"accepted", "a"}, {"retry_after", "5s"}, {"fix", "f"}, {"fixed", "y"},
			},
			want: [][2]string{{"Holder", "first"}, {"Fixed", "y"}},
		},
		{name: "nil has no lines", want: [][2]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.d.Lines(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Lines() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDetailsJSON(t *testing.T) {
	tests := []struct {
		name string
		v    any
		want string
	}{
		{
			name: "error details keep their order after retry_after",
			v: fault.ErrorPayload{Code: "LOCKED", Message: "locked", Fix: "wait", ExitCode: fault.ExitConflict,
				Details: fault.Details{{"holder", "ann"}, {"expires", "2026-11-20T10:02:11+10:00"}, {"bad key", "x"}}},
			want: `{"code":"LOCKED","message":"locked","fix":"wait","details":{"holder":"ann","expires":"2026-11-20T10:02:11+10:00"},"transient":false}`,
		},
		{
			name: "values are escaped",
			v:    fault.WarningPayload{Code: "STALE", Message: "stale", Details: fault.Details{{"path", "a\"b\n"}}},
			want: `{"code":"STALE","message":"stale","details":{"path":"a\"b\n"}}`,
		},
		{
			name: "details with no valid pair are omitted",
			v:    fault.WarningPayload{Code: "STALE", Message: "stale", Details: fault.Details{{"Bad", "x"}}},
			want: `{"code":"STALE","message":"stale"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.v)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestAmbiguous(t *testing.T) {
	many := make([]string, fault.MaxCandidates+1)
	for i := range many {
		many[i] = "designs/s" + strconv.Itoa(i)
	}
	tests := []struct {
		name       string
		candidates []string
		want       fault.ErrorPayload
	}{
		{
			name:       "candidates within the bound are the valid values, in rank order",
			candidates: []string{"designs/store", "designs/store-lock"},
			want: fault.ErrorPayload{
				Code: fault.CodeAmbiguous.String(), ExitCode: fault.ExitUsage, Message: `ambiguous document "store": 2 matches`, Fix: "pick",
				ValidValues: []string{"designs/store", "designs/store-lock"},
			},
		},
		{
			name:       "exactly the bound is still listed",
			candidates: many[:fault.MaxCandidates],
			want: fault.ErrorPayload{
				Code: fault.CodeAmbiguous.String(), ExitCode: fault.ExitUsage, Message: `ambiguous document "store": 10 matches`, Fix: "pick",
				ValidValues: many[:fault.MaxCandidates],
			},
		},
		{
			name:       "over the bound reports only the count",
			candidates: many,
			want: fault.ErrorPayload{
				Code: fault.CodeAmbiguous.String(), ExitCode: fault.ExitUsage, Message: `ambiguous document "store": 11 matches`, Fix: "narrow",
				Details: fault.Details{{"matches", "11"}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := fault.Payload(fault.Ambiguous("document", "store", tt.candidates, "pick", "narrow"))
			if !reflect.DeepEqual(*p, tt.want) {
				t.Errorf("Payload() = %+v, want %+v", *p, tt.want)
			}
			if p.Exit() != fault.ExitUsage {
				t.Errorf("Exit() = %d, want %d", p.Exit(), fault.ExitUsage)
			}
		})
	}
}

func TestDetailsRoundTrip(t *testing.T) {
	want := fault.ErrorPayload{Code: "LOCKED", Message: "locked", Fix: "wait",
		Details: fault.Details{{"zeta", "1"}, {"alpha", "a\"b"}, {"mid", "x"}}}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got fault.ErrorPayload
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Details, want.Details) {
		t.Errorf("Details = %v, want %v", got.Details, want.Details)
	}
}

func TestDetailsUnmarshalRejects(t *testing.T) {
	for _, in := range []string{`[]`, `{"pid":4121}`, `{"pid":"4121"`, `"x"`} {
		var d fault.Details
		if err := json.Unmarshal([]byte(in), &d); err == nil {
			t.Errorf("Unmarshal(%s) = %v, want an error", in, d)
		}
	}
}
