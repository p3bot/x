//go:build unix

package docstore

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
)

func makePipe(t *testing.T) string {
	t.Helper()
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	return pipe
}

// writePipe gives pipe one writer, which writes content and closes it.
func writePipe(t *testing.T, pipe, content string) {
	t.Helper()
	wrote := make(chan error, 1)
	go func() { wrote <- os.WriteFile(pipe, []byte(content), 0) }()
	t.Cleanup(func() {
		select {
		case err := <-wrote:
			if err != nil {
				t.Errorf("write the pipe: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("nothing read the pipe")
		}
	})
}

func TestAttachFromPipe(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", "config.cue": configWith("scratch", docformat.PolicyExclusive, "")})
		co := checkOut(t, s, "plan")
		dir := filepath.Dir(co.Path)
		before := filesIn(t, dir)

		interrupted := func(name, pipe string) {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := s.Attach(ctx, co.Path, pipe, "x.txt"); done <- err }()
			select {
			case err := <-done:
				t.Fatalf("%s: Attach returned %v before it was cancelled", name, err)
			case <-time.After(500 * time.Millisecond):
			}
			cancel()
			select {
			case err := <-done:
				if _, coded := errors.AsType[*fault.Error](err); coded || !errors.Is(err, context.Canceled) {
					t.Errorf("%s: error = %v, want the context's, uncoded", name, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: Attach did not end with its context", name)
			}
			if got := filesIn(t, dir); !maps.Equal(got, before) {
				t.Errorf("%s: the checkout holds %v, want %v", name, got, before)
			}
		}

		unwritten := makePipe(t)
		interrupted("no writer", unwritten)
		// Opened for both, so that this open does not wait. It also lets the open
		// that the cancelled call left behind end.
		writer, err := os.OpenFile(unwritten, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writer.Close() }()
		interrupted("a silent writer", unwritten)

		written := makePipe(t)
		writePipe(t, written, "piped")
		got, err := s.Attach(t.Context(), co.Path, written, "x.txt")
		if err != nil || filesIn(t, dir)[filepath.Base(got.Path)] != "piped" {
			t.Errorf("Attach = %+v, %v", got, err)
		}
	})
}

func TestHostedAttachReadsAPipeOnce(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, map[string]string{docformat.ConfigFile: cappedConfig(docformat.PolicyExclusive, "1KiB")})
	co := checkOut(t, s, "team:notes/plan")
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: cappedConfig(docformat.PolicyExclusive, "4KiB")})
	want := strings.Repeat("a", 1000) + strings.Repeat("b", 1000)
	pipe := makePipe(t)
	writePipe(t, pipe, want)
	// A second open of the pipe would find no writer and wait.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, err := s.Attach(ctx, co.Path, pipe, "big.txt")
	if err != nil {
		t.Fatal(err)
	}
	if held := filesIn(t, filepath.Dir(co.Path))[filepath.Base(got.Path)]; held != want {
		t.Errorf("attached %d bytes, want the %d written", len(held), len(want))
	}
}
