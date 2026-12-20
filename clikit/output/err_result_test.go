package output_test

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/mode"
	"github.com/p3bot/x/clikit/output"
)

// codeConflicted exits ExitConflict so a test tells its exit code from UNKNOWN's.
var codeConflicted = fault.MustDomain("ITEMS_CONFLICTED", fault.ExitConflict)

var (
	errBoom     = errors.New("boom")
	partialWarn = fault.WarningPayload{Code: "SKIPPED", Message: "kagi already installed"}
)

func partialErr() *fault.Error {
	return codeConflicted.New("1 of 2 tools failed", "rerun: p3bot install snag")
}

type installed struct {
	Installed []string `json:"installed"`
}

func (r installed) RenderText(w io.Writer) error {
	_, err := io.WriteString(w, "installed: "+strings.Join(r.Installed, ", ")+"\n")
	return err
}

type badRender struct{}

func (badRender) RenderText(io.Writer) error   { return errBoom }
func (badRender) MarshalJSON() ([]byte, error) { return nil, errBoom }

type panicRender struct{}

func (panicRender) RenderText(io.Writer) error   { panic("nil report") }
func (panicRender) MarshalJSON() ([]byte, error) { panic("nil report") }

// checkErrReturn asserts Err's returned error is src's, printed, at src's exit.
func checkErrReturn(t *testing.T, got, src error) {
	t.Helper()
	if !fault.IsPrinted(got) || !errors.Is(got, src) {
		t.Errorf("returned error not marked printed or lost the source: %v", got)
	}
	if code, want := fault.ExitCode(got), fault.ExitCode(src); code != want {
		t.Errorf("ExitCode = %d, want %d", code, want)
	}
}

func TestErrResultJSON(t *testing.T) {
	page := &output.Page{Table: output.NewTable(mustSelect(t, "id"), items[:1], itemValues), Start: 1, Total: 2, Next: "tok"}
	tests := []struct {
		name       string
		err        error
		wantStdout string
	}{
		{
			name: "result and warnings join the error",
			err:  fault.WithResult(partialErr(), installed{Installed: []string{"tk"}}, partialWarn),
			wantStdout: `{
  "status": "error",
  "data": {
    "installed": [
      "tk"
    ]
  },
  "error": {
    "code": "ITEMS_CONFLICTED",
    "message": "1 of 2 tools failed",
    "fix": "rerun: p3bot install snag",
    "transient": false
  },
  "warnings": [
    {
      "code": "SKIPPED",
      "message": "kagi already installed"
    }
  ]
}
`,
		},
		{
			name: "nil result and no warnings leave both out",
			err:  fault.WithResult(partialErr(), nil),
			wantStdout: `{
  "status": "error",
  "error": {
    "code": "ITEMS_CONFLICTED",
    "message": "1 of 2 tools failed",
    "fix": "rerun: p3bot install snag",
    "transient": false
  }
}
`,
		},
		{
			name: "a page result never carries next",
			err:  fault.WithResult(partialErr(), page),
			wantStdout: `{
  "status": "error",
  "data": [
    {
      "id": "a1"
    }
  ],
  "error": {
    "code": "ITEMS_CONFLICTED",
    "message": "1 of 2 tools failed",
    "fix": "rerun: p3bot install snag",
    "transient": false
  }
}
`,
		},
		{
			name: "a record result keeps its response flags under named fields",
			err:  fault.WithResult(partialErr(), flaggedRecord(t)),
			wantStdout: `{
  "status": "error",
  "data": {
    "dry_run": true,
    "id": "a1"
  },
  "error": {
    "code": "ITEMS_CONFLICTED",
    "message": "1 of 2 tools failed",
    "fix": "rerun: p3bot install snag",
    "transient": false
  }
}
`,
		},
		{
			name: "unencodable result goes as a detail, replacing one already set",
			err: fault.WithResult(partialErr().WithDetails([2]string{"result", "stale"}, [2]string{"failed", "snag"}),
				badRender{}, partialWarn),
			wantStdout: `{
  "status": "error",
  "error": {
    "code": "ITEMS_CONFLICTED",
    "message": "1 of 2 tools failed",
    "fix": "rerun: p3bot install snag",
    "details": {
      "failed": "snag",
      "result": "encoding failed: json: error calling MarshalJSON for type *output_test.badRender: boom"
    },
    "transient": false
  },
  "warnings": [
    {
      "code": "SKIPPED",
      "message": "kagi already installed"
    }
  ]
}
`,
		},
		{
			name: "encoding panic is the result detail",
			err:  fault.WithResult(partialErr(), panicRender{}),
			wantStdout: `{
  "status": "error",
  "error": {
    "code": "ITEMS_CONFLICTED",
    "message": "1 of 2 tools failed",
    "fix": "rerun: p3bot install snag",
    "details": {
      "result": "encoding panicked: nil report"
    },
    "transient": false
  }
}
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(modesFor(t, mode.Flags{JSON: true}, mode.Env{}))
			got := h.out.Err(tt.err)
			if s := h.stdout.String(); s != tt.wantStdout {
				t.Errorf("stdout\n got: %s\nwant: %s", s, tt.wantStdout)
			}
			decodeEnvelope(t, h.stdout.Bytes())
			if h.stderr.Len() != 0 {
				t.Errorf("stderr = %q, want empty", h.stderr.String())
			}
			checkErrReturn(t, got, tt.err)
		})
	}
}

func TestErrResultText(t *testing.T) {
	page := output.Page{Table: output.NewTable(mustSelect(t, "id"), items[:1], itemValues), Start: 1, Total: 2, Next: "tok"}
	errBlock := "Error: 1 of 2 tools failed\n" +
		"  Code: ITEMS_CONFLICTED\n" +
		"  Fix:  rerun: p3bot install snag\n"
	warnLine := "Warning: kagi already installed\n"
	tests := []struct {
		name       string
		quiet      bool
		err        error
		wantStdout string
		wantStderr string
	}{
		{
			name:       "result to stdout, then warning and error to stderr",
			err:        fault.WithResult(partialErr(), installed{Installed: []string{"tk"}}, partialWarn),
			wantStdout: "installed: tk\n",
			wantStderr: warnLine + errBlock,
		},
		{
			name:       "quiet keeps the result and the error",
			quiet:      true,
			err:        fault.WithResult(partialErr(), []string{"tk", "kagi"}, partialWarn),
			wantStdout: "tk\nkagi\n",
			wantStderr: errBlock,
		},
		{
			name:       "page renders as Data renders it, its indicator on stderr for named fields",
			err:        fault.WithResult(partialErr(), page),
			wantStdout: "a1\n",
			wantStderr: "Showing 1-1 of 2 results  (--next tok)\n" + errBlock,
		},
		{
			name:       "nil result writes no stdout",
			err:        fault.WithResult(partialErr(), nil, partialWarn),
			wantStderr: warnLine + errBlock,
		},
		{
			name: "render failure is the result detail",
			err:  fault.WithResult(partialErr(), badRender{}, partialWarn),
			wantStderr: warnLine + "Error: 1 of 2 tools failed\n" +
				"  Code:   ITEMS_CONFLICTED\n" +
				"  Result: rendering failed: boom\n" +
				"  Fix:    rerun: p3bot install snag\n",
		},
		{
			name: "render panic is the result detail",
			err:  fault.WithResult(partialErr(), panicRender{}),
			wantStderr: "Error: 1 of 2 tools failed\n" +
				"  Code:   ITEMS_CONFLICTED\n" +
				"  Result: rendering panicked: nil report\n" +
				"  Fix:    rerun: p3bot install snag\n",
		},
		{
			name: "unsupported result is the result detail",
			err:  fault.WithResult(partialErr(), struct{}{}),
			wantStderr: "Error: 1 of 2 tools failed\n" +
				"  Code:   ITEMS_CONFLICTED\n" +
				"  Result: rendering failed: struct {} does not implement output.TextRenderer\n" +
				"  Fix:    rerun: p3bot install snag\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(modesFor(t, mode.Flags{Quiet: tt.quiet}, mode.Env{}))
			got := h.out.Err(tt.err)
			if s := h.stdout.String(); s != tt.wantStdout {
				t.Errorf("stdout\n got: %q\nwant: %q", s, tt.wantStdout)
			}
			if s := h.stderr.String(); s != tt.wantStderr {
				t.Errorf("stderr\n got: %q\nwant: %q", s, tt.wantStderr)
			}
			checkErrReturn(t, got, tt.err)
		})
	}
}

// A result written to a failing stdout is lost. Text mode records the render
// failure. JSON mode records the write failure and does not write the result.
// The error still reaches stderr and the exit code is the error's.
func TestErrResultFailingStdout(t *testing.T) {
	for _, jsonOn := range []bool{false, true} {
		var stderr bytes.Buffer
		out := output.New(failWriter{}, &stderr, modesFor(t, mode.Flags{JSON: jsonOn}, mode.Env{}))
		src := fault.WithResult(partialErr(), []string{"tk"}, partialWarn)
		got := out.Err(src)
		want := "Warning: kagi already installed\n" +
			"Error: 1 of 2 tools failed\n" +
			"  Code:   ITEMS_CONFLICTED\n" +
			"  Result: writing failed: write failed\n"
		if !jsonOn {
			want = "Warning: kagi already installed\n" +
				"Error: 1 of 2 tools failed\n" +
				"  Code:   ITEMS_CONFLICTED\n" +
				"  Result: rendering failed: write failed\n"
		}
		if s := stderr.String(); !strings.HasPrefix(s, want) || strings.Contains(s, "tk") {
			t.Errorf("json=%v stderr = %q, want prefix %q", jsonOn, s, want)
		}
		checkErrReturn(t, got, src)
	}
}

// An unencodable result on a failing stdout still reports the encoding
// failure in the stderr fallback.
func TestErrResultUnencodableFailingStdout(t *testing.T) {
	var stderr bytes.Buffer
	out := output.New(failWriter{}, &stderr, modesFor(t, mode.Flags{JSON: true}, mode.Env{}))
	src := fault.WithResult(partialErr(), badRender{})
	got := out.Err(src)
	want := "Error: 1 of 2 tools failed\n" +
		"  Code:   ITEMS_CONFLICTED\n" +
		"  Result: encoding failed: json: error calling MarshalJSON for type *output_test.badRender: boom\n" +
		"  Fix:    rerun: p3bot install snag\n"
	if s := stderr.String(); s != want {
		t.Errorf("stderr\n got: %q\nwant: %q", s, want)
	}
	checkErrReturn(t, got, src)
}

func TestErrResultPrintedOnce(t *testing.T) {
	h := newHarness(mode.Modes{})
	printed := h.out.Err(fault.WithResult(partialErr(), []string{"tk"}))
	h.stdout.Reset()
	h.stderr.Reset()
	if again := h.out.Err(printed); again != printed { //nolint:errorlint // identity is the contract
		t.Errorf("Err(printed) = %v, want it unchanged", again)
	}
	if h.stdout.Len() != 0 || h.stderr.Len() != 0 {
		t.Errorf("printed twice: stdout %q stderr %q", h.stdout.String(), h.stderr.String())
	}
	if v, _, ok := fault.Result(printed); !ok || !reflect.DeepEqual(v, []string{"tk"}) {
		t.Errorf("Result(printed) = %v, %v", v, ok)
	}
}

// A rolled-up multi-item error renders like any coded error, with its result.
func TestErrRollup(t *testing.T) {
	rollup := fault.Rollup{Summary: "stores not synced", Retry: func(items []string) string {
		return "kb sync " + strings.Join(items, " ")
	}}
	src := fault.WithResult(rollup.Err(3, []fault.ItemFailure{
		{Item: "a", Err: fault.CodeRateLimited.New("slow down", "wait").WithRetryAfter("30s")},
		{Item: "b", Err: fault.CodeRateLimited.New("slow down", "wait").WithRetryAfter("1m")},
	}), []string{"c"})

	h := newHarness(modesFor(t, mode.Flags{JSON: true}, mode.Env{}))
	got := h.out.Err(src)
	wantJSON := `{
  "status": "error",
  "data": [
    "c"
  ],
  "error": {
    "code": "RATE_LIMITED",
    "message": "2 of 3 stores not synced: a (RATE_LIMITED), b (RATE_LIMITED)",
    "fix": "kb sync a b",
    "retry_after": "1m",
    "transient": true
  }
}
`
	if s := h.stdout.String(); s != wantJSON {
		t.Errorf("stdout\n got: %s\nwant: %s", s, wantJSON)
	}
	checkErrReturn(t, got, src)

	h = newHarness(mode.Modes{})
	got = h.out.Err(src)
	wantText := "Error: 2 of 3 stores not synced: a (RATE_LIMITED), b (RATE_LIMITED)\n" +
		"  Code:        RATE_LIMITED\n" +
		"  Retry after: 1m\n" +
		"  Fix:         kb sync a b\n"
	if s := h.stdout.String(); s != "c\n" {
		t.Errorf("text stdout = %q, want %q", s, "c\n")
	}
	if s := h.stderr.String(); s != wantText {
		t.Errorf("text stderr\n got: %q\nwant: %q", s, wantText)
	}
	checkErrReturn(t, got, src)
}
