package gitcli_test

import (
	"testing"

	"github.com/p3bot/x/git/gitcli"
)

func TestNextObject(t *testing.T) {
	out := []byte("abc blob 4\na\nb\n\nrev:a path missing\nabc commit 0\n\n")
	for _, want := range []struct{ kind, body string }{{"blob", "a\nb\n"}, {"", ""}, {"commit", ""}} {
		got, rest, err := gitcli.NextObject(out)
		if err != nil || got.Kind != want.kind || string(got.Body) != want.body {
			t.Fatalf("NextObject(%q) = %+v, %v; want %+v", out, got, err, want)
		}
		out = rest
	}
	for _, bad := range []string{"", "abc blob\n", "abc blob x\n", "abc blob -1\n", "abc blob 4\nabcd", "abc blob 9\nabc\n"} {
		if got, _, err := gitcli.NextObject([]byte(bad)); err == nil {
			t.Errorf("NextObject(%q) = %+v, want an error", bad, got)
		}
	}
}
