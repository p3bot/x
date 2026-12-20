package output_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/mode"
	"github.com/p3bot/x/clikit/output"
)

func TestRecordFlagsText(t *testing.T) {
	existing := func(t *testing.T, requested ...string) output.Record {
		return output.NewRecord(mustSelect(t, requested...), items[1], itemValues).WithFlag("existing", true)
	}
	tests := []struct {
		name       string
		v          func(*testing.T) any
		quiet      bool
		wantStdout string
		wantStderr string
	}{
		{
			name: "flags follow the fields as one aligned block",
			v:    func(t *testing.T) any { return existing(t) },
			wantStdout: "" +
				"id:       b22\n" +
				"title:    Second\n" +
				"status:   closed\n" +
				"owner:\n" +
				"existing: true\n",
		},
		{
			name: "flags keep the order attached and render values as fields do",
			v: func(t *testing.T) any {
				return output.NewRecord(mustSelect(t, "id"), items[1], itemValues).
					WithFlag("dry_run", true).WithFlag("note", "a\nb\x1b").WithFlag("empty", nil)
			},
			wantStdout: "b22\n",
			wantStderr: "dry_run: true\nnote:    a b\\x1b\nempty:\n",
		},
		{
			name:       "named fields put the TSV on stdout and the flags on stderr",
			v:          func(t *testing.T) any { return existing(t, "id") },
			wantStdout: "b22\n",
			wantStderr: "existing: true\n",
		},
		{
			name:       "named fields put the flags on stderr even under quiet",
			v:          func(t *testing.T) any { return existing(t, "id") },
			quiet:      true,
			wantStdout: "b22\n",
			wantStderr: "existing: true\n",
		},
		{
			name: "a pointer renders as the record",
			v: func(t *testing.T) any {
				r := existing(t, "id")
				return &r
			},
			wantStdout: "b22\n",
			wantStderr: "existing: true\n",
		},
		{
			name: "a nil pointer writes nothing",
			v:    func(*testing.T) any { return (*output.Record)(nil) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(modesFor(t, mode.Flags{Quiet: tt.quiet}, mode.Env{}))
			if err := h.out.Data(tt.v(t)); err != nil {
				t.Fatal(err)
			}
			if got := h.stdout.String(); got != tt.wantStdout {
				t.Errorf("stdout\n got: %q\nwant: %q", got, tt.wantStdout)
			}
			if got := h.stderr.String(); got != tt.wantStderr {
				t.Errorf("stderr\n got: %q\nwant: %q", got, tt.wantStderr)
			}
		})
	}
}

func TestRecordRenderTextAloneLeavesFlagsOutOfTSV(t *testing.T) {
	r := output.NewRecord(mustSelect(t, "id"), items[1], itemValues).WithFlag("existing", true)
	var b bytes.Buffer
	if err := r.RenderText(&b); err != nil {
		t.Fatal(err)
	}
	if got, want := b.String(), "b22\n"; got != want {
		t.Errorf("RenderText = %q, want %q", got, want)
	}
}

func TestRecordFlagsJSON(t *testing.T) {
	tests := []struct {
		name string
		v    func(*testing.T) any
		want string
	}{
		{
			name: "all fields and the flag",
			v: func(t *testing.T) any {
				return output.NewRecord(mustSelect(t), items[0], itemValues).WithFlag("existing", true)
			},
			want: `{"data":{"existing":true,"id":"a1","owner":"ann","status":"open","title":"First"},"status":"ok"}`,
		},
		{
			name: "named fields keep the flag",
			v: func(t *testing.T) any {
				r := output.NewRecord(mustSelect(t, "id"), items[0], itemValues).WithFlag("existing", true)
				return &r
			},
			want: `{"data":{"existing":true,"id":"a1"},"status":"ok"}`,
		},
		{
			name: "a nil pointer is null",
			v:    func(*testing.T) any { return (*output.Record)(nil) },
			want: `{"data":null,"status":"ok"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(modesFor(t, mode.Flags{JSON: true}, mode.Env{}))
			if err := h.out.Data(tt.v(t)); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(decodeEnvelope(t, h.stdout.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("envelope\n got: %s\nwant: %s", got, tt.want)
			}
			if h.stderr.Len() != 0 {
				t.Errorf("stderr = %q", h.stderr.String())
			}
		})
	}
}

func TestRecordWithFlagLeavesTheReceiver(t *testing.T) {
	// Three flags leave spare capacity, where two copies built from one base
	// would overwrite each other's next flag if WithFlag shared the slice.
	base := output.NewRecord(mustSelect(t, "id"), items[0], itemValues).
		WithFlag("a", 1).WithFlag("b", 2).WithFlag("c", 3)
	d := base.WithFlag("d", 4)
	e := base.WithFlag("e", 5)
	for _, tc := range []struct {
		r    output.Record
		want string
	}{
		{base, `{"a":1,"b":2,"c":3,"id":"a1"}`},
		{d, `{"a":1,"b":2,"c":3,"d":4,"id":"a1"}`},
		{e, `{"a":1,"b":2,"c":3,"e":5,"id":"a1"}`},
	} {
		got, err := json.Marshal(tc.r)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
}

func TestRecordFlagCollisions(t *testing.T) {
	values := map[string]any{"id": "a1", "title": "First", "secret": "x"}
	tests := []struct {
		name    string
		named   []string
		flags   []string
		wantMsg string
	}{
		{name: "empty name", flags: []string{""}, wantMsg: "name is empty"},
		{name: "repeated flag", flags: []string{"existing", "existing"}, wantMsg: `"existing" is attached twice`},
		{name: "selected field", named: []string{"id"}, flags: []string{"id"}, wantMsg: `"id" shadows a field`},
		{name: "selected field absent from values", named: []string{"owner"}, flags: []string{"owner"}, wantMsg: `"owner" shadows a field`},
		{name: "key of values outside the selection", named: []string{"id"}, flags: []string{"secret"}, wantMsg: `"secret" shadows a field`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := output.Record{Fields: mustSelect(t, tt.named...), Values: values}
			for _, f := range tt.flags {
				r = r.WithFlag(f, true)
			}
			check := func(what string, err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), tt.wantMsg) {
					t.Errorf("%s err = %v, want one containing %q", what, err, tt.wantMsg)
				}
				if p := fault.Payload(err); p.Code != fault.CodeUnknown.String() {
					t.Errorf("%s code = %s, want %s", what, p.Code, fault.CodeUnknown)
				}
			}

			var b bytes.Buffer
			check("RenderText", r.RenderText(&b))
			if b.Len() != 0 {
				t.Errorf("RenderText wrote %q", b.String())
			}
			_, err := r.MarshalJSON()
			check("MarshalJSON", err)

			for _, jsonOn := range []bool{false, true} {
				h := newHarness(modesFor(t, mode.Flags{JSON: jsonOn}, mode.Env{}))
				check("Data", h.out.Data(r))
				if h.stdout.Len() != 0 || h.stderr.Len() != 0 {
					t.Errorf("json=%v Data wrote stdout %q stderr %q", jsonOn, h.stdout.String(), h.stderr.String())
				}
			}
		})
	}
}

func TestRecordFlagIsNeverAField(t *testing.T) {
	_, err := output.SelectFields([]string{"existing"}, itemFields)
	if p := fault.Payload(err); p.Code != fault.CodeInvalidFields.String() {
		t.Errorf("SelectFields(existing) code = %s, want %s", p.Code, fault.CodeInvalidFields)
	}
}

func TestRecordFlagsOnAFailingStderr(t *testing.T) {
	r := output.NewRecord(mustSelect(t, "id"), items[0], itemValues).WithFlag("existing", true)
	if err := output.New(io.Discard, failWriter{}, mode.Modes{}).Data(r); !errors.Is(err, errWrite) {
		t.Errorf("flags on a failing stderr = %v, want the write error", err)
	}
}

func flaggedRecord(t *testing.T) *output.Record {
	t.Helper()
	r := output.NewRecord(mustSelect(t, "id"), items[0], itemValues).WithFlag("dry_run", true)
	return &r
}

func TestErrResultRecordFlags(t *testing.T) {
	src := fault.WithResult(partialErr(), flaggedRecord(t))
	h := newHarness(modesFor(t, mode.Flags{Quiet: true}, mode.Env{}))
	checkErrReturn(t, h.out.Err(src), src)
	if got, want := h.stdout.String(), "a1\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if !strings.HasPrefix(h.stderr.String(), "dry_run: true\nError: 1 of 2 tools failed\n") {
		t.Errorf("stderr = %q, want the flags then the error", h.stderr.String())
	}
}
