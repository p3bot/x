package fault_test

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
)

var (
	codeShadowed  = fault.MustDomain("SHADOWED", fault.ExitConfig)
	codeNotOnPath = fault.MustDomain("NOT_ON_PATH", fault.ExitConfig)
	codeTimeout   = fault.MustDomain("TIMEOUT", fault.ExitTransient)
)

// undeclared78 is a coded error whose exit-78 code no Code declares.
type undeclared78 struct{}

func (undeclared78) Error() string { return "go is missing" }
func (undeclared78) Code() string  { return "GO_MISSING" }
func (undeclared78) Fix() string   { return "install go" }
func (undeclared78) ExitCode() int { return fault.ExitConfig }

func rateLimited(after string) error {
	return fault.CodeRateLimited.New("slow down", "wait").WithRetryAfter(after)
}

// p3botRule is p3bot's domain step as one caller rule: a shared exit-78 code
// is kept, and mixed path check failures hold SHADOWED.
func p3botRule(failures []fault.ErrorPayload) (fault.Code, bool) {
	first := failures[0]
	if first.Exit() == fault.ExitConfig && !slices.ContainsFunc(failures, func(p fault.ErrorPayload) bool { return p.Code != first.Code }) {
		return fault.Code{}, true
	}
	pathCheck := func(p fault.ErrorPayload) bool {
		return p.Code == codeShadowed.String() || p.Code == codeNotOnPath.String()
	}
	if !slices.ContainsFunc(failures, func(p fault.ErrorPayload) bool { return !pathCheck(p) }) {
		return codeShadowed, true
	}
	return fault.Code{}, false
}

func retry(items []string) string { return "p3bot install " + strings.Join(items, " ") }

func TestRollupErr(t *testing.T) {
	tools := fault.Rollup{Summary: "tools failed", Retry: retry}
	p3bot := fault.Rollup{Summary: "tools failed", Retry: retry, Rules: []fault.RollupRule{p3botRule}}
	declines := func([]fault.ErrorPayload) (fault.Code, bool) { return fault.Code{}, false }
	keepUnshared := func([]fault.ErrorPayload) (fault.Code, bool) { return fault.Code{}, true }
	holdConflict := func([]fault.ErrorPayload) (fault.Code, bool) { return fault.CodeConflict, true }

	tests := []struct {
		name      string
		rollup    fault.Rollup
		requested int
		failures  []fault.ItemFailure
		want      fault.ErrorPayload
		exit      int
	}{
		{
			name:      "mixed non-transient codes are PARTIAL_FAILURE",
			rollup:    tools,
			requested: 3,
			failures: []fault.ItemFailure{
				{"a", fault.CodeAuthExpired.New("token expired", "a auth refresh")},
				{"b", fault.CodeUpstreamError.New("503", "retry later")},
			},
			want: fault.ErrorPayload{
				Code:     "PARTIAL_FAILURE",
				Message:  "2 of 3 tools failed: a (AUTH_EXPIRED), b (UPSTREAM_ERROR)",
				Fix:      "follow the fix shown for each of: a, b",
				ExitCode: fault.ExitFailure,
			},
			exit: fault.ExitFailure,
		},
		{
			name:      "shared transient code is kept with the longest retry-after",
			rollup:    tools,
			requested: 2,
			failures:  []fault.ItemFailure{{"a", rateLimited("30s")}, {"b", rateLimited("1m")}},
			want: fault.ErrorPayload{
				Code:       "RATE_LIMITED",
				Message:    "2 of 2 tools failed: a (RATE_LIMITED), b (RATE_LIMITED)",
				Fix:        "p3bot install a b",
				RetryAfter: "1m",
				ExitCode:   fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "days outrank hours",
			rollup:    tools,
			requested: 2,
			failures:  []fault.ItemFailure{{"a", rateLimited("1h")}, {"b", rateLimited("7d")}},
			want: fault.ErrorPayload{
				Code:       "RATE_LIMITED",
				Message:    "2 of 2 tools failed: a (RATE_LIMITED), b (RATE_LIMITED)",
				Fix:        "p3bot install a b",
				RetryAfter: "7d",
				ExitCode:   fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "a value outside the grammar is not carried",
			rollup:    tools,
			requested: 2,
			failures:  []fault.ItemFailure{{"a", rateLimited("7d")}, {"b", rateLimited("1.5h")}},
			want: fault.ErrorPayload{
				Code:       "RATE_LIMITED",
				Message:    "2 of 2 tools failed: a (RATE_LIMITED), b (RATE_LIMITED)",
				Fix:        "p3bot install a b",
				RetryAfter: "7d",
				ExitCode:   fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "the earlier of equal retry-afters is kept",
			rollup:    tools,
			requested: 2,
			failures:  []fault.ItemFailure{{"a", rateLimited("60s")}, {"b", rateLimited("1m")}},
			want: fault.ErrorPayload{
				Code:       "RATE_LIMITED",
				Message:    "2 of 2 tools failed: a (RATE_LIMITED), b (RATE_LIMITED)",
				Fix:        "p3bot install a b",
				RetryAfter: "60s",
				ExitCode:   fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "no valid retry-after leaves it absent",
			rollup:    tools,
			requested: 2,
			failures:  []fault.ItemFailure{{"a", rateLimited("")}, {"b", rateLimited("300ms")}},
			want: fault.ErrorPayload{
				Code:     "RATE_LIMITED",
				Message:  "2 of 2 tools failed: a (RATE_LIMITED), b (RATE_LIMITED)",
				Fix:      "p3bot install a b",
				ExitCode: fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "mixed transient codes are UPSTREAM_ERROR",
			rollup:    tools,
			requested: 2,
			failures:  []fault.ItemFailure{{"a", rateLimited("30s")}, {"b", fault.CodeUpstreamError.New("503", "retry later")}},
			want: fault.ErrorPayload{
				Code:       "UPSTREAM_ERROR",
				Message:    "2 of 2 tools failed: a (RATE_LIMITED), b (UPSTREAM_ERROR)",
				Fix:        "p3bot install a b",
				RetryAfter: "30s",
				ExitCode:   fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "shared transient domain code is kept with its exit code",
			rollup:    tools,
			requested: 3,
			failures:  []fault.ItemFailure{{"a", codeTimeout.New("timed out", "")}, {"b", codeTimeout.New("timed out", "")}},
			want: fault.ErrorPayload{
				Code:     "TIMEOUT",
				Message:  "2 of 3 tools failed: a (TIMEOUT), b (TIMEOUT)",
				Fix:      "p3bot install a b",
				ExitCode: fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "transient with no retry command falls back to the shared fix",
			rollup:    fault.Rollup{Summary: "stores not synced"},
			requested: 2,
			failures:  []fault.ItemFailure{{"a", rateLimited("")}, {"b", rateLimited("")}},
			want: fault.ErrorPayload{
				Code:     "RATE_LIMITED",
				Message:  "2 of 2 stores not synced: a (RATE_LIMITED), b (RATE_LIMITED)",
				Fix:      "for a, b: wait",
				ExitCode: fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "shared exit-78 code with no rule is PARTIAL_FAILURE",
			rollup:    tools,
			requested: 2,
			failures: []fault.ItemFailure{
				{"a", fault.CodeConfigInvalid.New("bad config", "fix config.cue")},
				{"b", fault.CodeConfigInvalid.New("bad config", "fix config.cue")},
			},
			want: fault.ErrorPayload{
				Code:     "PARTIAL_FAILURE",
				Message:  "2 of 2 tools failed: a (CONFIG_INVALID), b (CONFIG_INVALID)",
				Fix:      "for a, b: fix config.cue",
				ExitCode: fault.ExitFailure,
			},
			exit: fault.ExitFailure,
		},
		{
			name:      "caller rule keeps a shared canonical exit-78 code",
			rollup:    p3bot,
			requested: 2,
			failures: []fault.ItemFailure{
				{"a", fault.CodeConfigInvalid.New("bad config", "fix config.cue")},
				{"b", fault.CodeConfigInvalid.New("bad config", "fix config.cue")},
			},
			want: fault.ErrorPayload{
				Code:     "CONFIG_INVALID",
				Message:  "2 of 2 tools failed: a (CONFIG_INVALID), b (CONFIG_INVALID)",
				Fix:      "for a, b: fix config.cue",
				ExitCode: fault.ExitConfig,
			},
			exit: fault.ExitConfig,
		},
		{
			name:      "caller rule keeps a shared undeclared exit-78 code",
			rollup:    p3bot,
			requested: 3,
			failures:  []fault.ItemFailure{{"a", undeclared78{}}, {"b", undeclared78{}}},
			want: fault.ErrorPayload{
				Code:     "GO_MISSING",
				Message:  "2 of 3 tools failed: a (GO_MISSING), b (GO_MISSING)",
				Fix:      "for a, b: install go",
				ExitCode: fault.ExitConfig,
			},
			exit: fault.ExitConfig,
		},
		{
			name:      "caller rule holds a declared code",
			rollup:    p3bot,
			requested: 2,
			failures: []fault.ItemFailure{
				{"a", codeShadowed.New("a is shadowed", "remove /usr/bin/a")},
				{"b", codeNotOnPath.New("b is not on PATH", "add ~/go/bin to PATH")},
			},
			want: fault.ErrorPayload{
				Code:     "SHADOWED",
				Message:  "2 of 2 tools failed: a (SHADOWED), b (NOT_ON_PATH)",
				Fix:      "follow the fix shown for each of: a, b",
				ExitCode: fault.ExitConfig,
			},
			exit: fault.ExitConfig,
		},
		{
			name:      "declined caller rules fall back to PARTIAL_FAILURE",
			rollup:    fault.Rollup{Summary: "tools failed", Rules: []fault.RollupRule{declines, p3botRule}},
			requested: 2,
			failures: []fault.ItemFailure{
				{"a", codeShadowed.New("a is shadowed", "x")},
				{"b", fault.CodeNotFound.New("b not found", "x")},
			},
			want: fault.ErrorPayload{
				Code:     "PARTIAL_FAILURE",
				Message:  "2 of 2 tools failed: a (SHADOWED), b (NOT_FOUND)",
				Fix:      "for a, b: x",
				ExitCode: fault.ExitFailure,
			},
			exit: fault.ExitFailure,
		},
		{
			name:      "keeping an unshared code decides PARTIAL_FAILURE",
			rollup:    fault.Rollup{Summary: "tools failed", Rules: []fault.RollupRule{keepUnshared, holdConflict}},
			requested: 2,
			failures: []fault.ItemFailure{
				{"a", fault.CodeNotFound.New("a not found", "")},
				{"b", fault.CodeAuthExpired.New("b expired", "")},
			},
			want: fault.ErrorPayload{
				Code:     "PARTIAL_FAILURE",
				Message:  "2 of 2 tools failed: a (NOT_FOUND), b (AUTH_EXPIRED)",
				Fix:      "follow the fix shown for each of: a, b",
				ExitCode: fault.ExitFailure,
			},
			exit: fault.ExitFailure,
		},
		{
			name:      "caller rules do not override the transient rules",
			rollup:    fault.Rollup{Rules: []fault.RollupRule{holdConflict}},
			requested: 2,
			failures:  []fault.ItemFailure{{"a", rateLimited("")}, {"b", rateLimited("")}},
			want: fault.ErrorPayload{
				Code:     "RATE_LIMITED",
				Message:  "2 of 2 items failed: a (RATE_LIMITED), b (RATE_LIMITED)",
				Fix:      "for a, b: wait",
				ExitCode: fault.ExitTransient,
			},
			exit: fault.ExitTransient,
		},
		{
			name:      "one failure of several items rolls up",
			rollup:    fault.Rollup{Summary: "posts not deleted"},
			requested: 2,
			failures:  []fault.ItemFailure{{"post_b", fault.CodePermissionDenied.New("not yours", "ask the owner")}},
			want: fault.ErrorPayload{
				Code:     "PARTIAL_FAILURE",
				Message:  "1 of 2 posts not deleted: post_b (PERMISSION_DENIED)",
				Fix:      "for post_b: ask the owner",
				ExitCode: fault.ExitFailure,
			},
			exit: fault.ExitFailure,
		},
		{
			name:      "an item failing twice is named once in the fix",
			rollup:    tools,
			requested: 2,
			failures: []fault.ItemFailure{
				{"a", fault.CodeNotFound.New("gone", "")},
				{"a", fault.CodeConflict.New("busy", "")},
				{"b", errors.New("plain")},
			},
			want: fault.ErrorPayload{
				Code:     "PARTIAL_FAILURE",
				Message:  "3 of 3 tools failed: a (NOT_FOUND), a (CONFLICT), b (UNKNOWN)",
				Fix:      "follow the fix shown for each of: a, b",
				ExitCode: fault.ExitFailure,
			},
			exit: fault.ExitFailure,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.rollup.Err(tt.requested, tt.failures)
			got := fault.Payload(err)
			if got == nil {
				t.Fatal("Err returned nil")
			}
			want := tt.want
			if got.Code != want.Code || got.Message != want.Message || got.Fix != want.Fix ||
				got.RetryAfter != want.RetryAfter || got.ExitCode != want.ExitCode {
				t.Errorf("payload = %+v, want %+v", *got, want)
			}
			if exit := fault.ExitCode(err); exit != tt.exit {
				t.Errorf("exit = %d, want %d", exit, tt.exit)
			}
			for _, f := range tt.failures {
				if !errors.Is(err, f.Err) {
					t.Errorf("errors.Is does not reach %s's error", f.Item)
				}
			}
		})
	}
}

func TestRollupErrPassesThrough(t *testing.T) {
	own := fault.CodeAuthExpired.New("token expired", "a auth refresh")
	tests := []struct {
		name      string
		requested int
		failures  []fault.ItemFailure
		want      error
	}{
		{"no failures", 3, nil, nil},
		{"only nil errors", 2, []fault.ItemFailure{{"a", nil}, {"b", nil}}, nil},
		{"one of one", 1, []fault.ItemFailure{{"a", own}}, own},
		{"nil errors are skipped", 1, []fault.ItemFailure{{"a", nil}, {"b", own}}, own},
		{"requested below the failures", 0, []fault.ItemFailure{{"a", own}}, own},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (fault.Rollup{Rules: []fault.RollupRule{p3botRule}}).Err(tt.requested, tt.failures); got != tt.want { //nolint:errorlint // identity is the contract
				t.Errorf("Err = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRollupErrReachesCauses(t *testing.T) {
	err := fault.Rollup{}.Err(2, []fault.ItemFailure{
		{"a", fault.CodeNotFound.New("a missing", "").WithCause(fs.ErrNotExist)},
		{"b", codeShadowed.New("b shadowed", "")},
	})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Error("errors.Is does not reach a's cause")
	}
	var e *fault.Error
	if !errors.As(err, &e) || e.Code() != "NOT_FOUND" {
		t.Errorf("errors.As found %v", e)
	}

	carrier := fault.WithResult(err, []string{"c"})
	if got, want := *fault.Payload(carrier), *fault.Payload(err); got.Code != want.Code || got.Message != want.Message {
		t.Errorf("WithResult payload = %+v, want %+v", got, want)
	}
	if v, _, ok := fault.Result(carrier); !ok || !slices.Equal(v.([]string), []string{"c"}) {
		t.Errorf("Result = %v, %v", v, ok)
	}
}

func TestRollupRuleSeesCopies(t *testing.T) {
	mutate := func(failures []fault.ErrorPayload) (fault.Code, bool) {
		failures[0].Code = "CHANGED"
		failures[0].Fix = "changed"
		return fault.Code{}, false
	}
	err := fault.Rollup{Rules: []fault.RollupRule{mutate}}.Err(2, []fault.ItemFailure{
		{"a", fault.CodeNotFound.New("gone", "same")},
		{"b", fault.CodeNotFound.New("gone", "same")},
	})
	p := fault.Payload(err)
	if p.Message != "2 of 2 items failed: a (NOT_FOUND), b (NOT_FOUND)" || p.Fix != "for a, b: same" {
		t.Errorf("payload = %+v", *p)
	}
}

// labelled is a non-marker wrapper with a single cause.
type labelled struct {
	label string
	err   error
}

func (e *labelled) Error() string { return e.label + ": " + e.err.Error() }
func (e *labelled) Unwrap() error { return e.err }

func TestRollupErrOmitsMarkers(t *testing.T) {
	marked := func(err error) error {
		return fault.MarkPrinted(fault.WithFinalExit(130, fault.WithResult(err, "item result")))
	}
	tests := []struct {
		name string
		wrap func(error) error
	}{
		{"markers at the top", marked},
		{"markers under fmt.Errorf", func(err error) error { return fmt.Errorf("installing: %w", marked(err)) }},
		{"markers under a custom wrapper", func(err error) error { return &labelled{"syncing", marked(err)} }},
		{"markers under errors.Join", func(err error) error { return errors.Join(errors.New("context"), marked(err)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := fault.CodeNotFound.New("a missing", "").WithCause(fs.ErrNotExist)
			b := codeShadowed.New("b shadowed", "")
			err := fault.Rollup{}.Err(3, []fault.ItemFailure{
				{"a", tt.wrap(a)},
				{"b", tt.wrap(b)},
				{"c", fault.WithFinalExit(130, nil)},
			})

			p := fault.Payload(err)
			if p.Code != "PARTIAL_FAILURE" || p.Message != "3 of 3 items failed: a (NOT_FOUND), b (SHADOWED), c (UNKNOWN)" {
				t.Errorf("payload = %+v", *p)
			}
			if got := fault.ExitCode(err); got != fault.ExitFailure {
				t.Errorf("ExitCode = %d, want %d", got, fault.ExitFailure)
			}
			if fault.IsPrinted(err) {
				t.Error("IsPrinted = true, want false")
			}
			if v, _, ok := fault.Result(err); ok {
				t.Errorf("Result = %v, want none", v)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				t.Error("errors.Is does not reach a's cause")
			}
			var e *fault.Error
			if !errors.As(err, &e) || e.Code() != "NOT_FOUND" {
				t.Errorf("errors.As found %v", e)
			}
			if !errors.Is(err, b) {
				t.Error("errors.Is does not reach b's error")
			}
		})
	}
}

func TestRollupErrKeepsUnmarkedCauses(t *testing.T) {
	a := fmt.Errorf("installing: %w", fault.CodeNotFound.New("a missing", ""))
	b := &labelled{"syncing", codeShadowed.New("b shadowed", "")}
	err := fault.Rollup{}.Err(2, []fault.ItemFailure{{"a", a}, {"b", b}})
	var l *labelled
	if !errors.As(err, &l) || l != b {
		t.Errorf("errors.As found %v, want b's own wrapper", l)
	}
	if !errors.Is(err, a) || !errors.Is(err, b) {
		t.Error("errors.Is does not reach an unmarked failure unchanged")
	}

	carrier := fault.MarkPrinted(fault.WithFinalExit(2, fault.WithResult(err, "report")))
	if fault.ExitCode(carrier) != 2 || !fault.IsPrinted(carrier) {
		t.Error("markers on the rolled-up error itself are lost")
	}
	if v, _, ok := fault.Result(carrier); !ok || v != "report" {
		t.Errorf("Result = %v, %v, want report", v, ok)
	}
}
