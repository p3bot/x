//go:build unix

package gitcli_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/internal/gittest"
)

// startsChild is a git whose alias "bg" starts a child that outlives it unless
// killed, writes the child's id to the returned file, and then runs then.
func startsChild(t *testing.T, then string) (g *gitcli.Git, pidFile string) {
	t.Helper()
	gittest.Hermetic(t)
	pidFile = filepath.Join(t.TempDir(), "pid")
	g = newGit(t, gitcli.Options{Config: []gitcli.ConfigEntry{
		{Key: "alias.bg", Value: "!sleep 60 & echo $! >'" + pidFile + ".new'; mv '" + pidFile + ".new' '" + pidFile + "'; " + then},
	}})
	if _, err := g.CheckVersion(t.Context()); err != nil {
		t.Fatal(err)
	}
	return g, pidFile
}

func readPID(t *testing.T, file string) int {
	t.Helper()
	for range 500 {
		if data, err := os.ReadFile(file); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the child never started")
	return 0
}

// wantGone waits for a killed process to be reaped by its new parent.
func wantGone(t *testing.T, pid int) {
	t.Helper()
	for range 200 {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Errorf("child %d of git outlived the run", pid)
}

func TestRunCancelledKillsTheWholeGroup(t *testing.T) {
	g, pidFile := startsChild(t, "wait")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := g.Run(ctx, gitcli.Command{Dir: t.TempDir(), Args: []string{"bg"}})
		done <- err
	}()
	pid := readPID(t, pidFile)
	start := time.Now()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's", err)
	}
	// The child held git's output, so Run waits out its delay unless it died.
	if d := time.Since(start); d > time.Second {
		t.Errorf("Run took %v to end after the cancel", d)
	}
	wantGone(t, pid)
}

// git exits by itself and its child holds the output when the context ends.
func TestRunFailureKillsWhatIsLeftAndKeepsItsResult(t *testing.T) {
	g, pidFile := startsChild(t, "echo broken >&2; exit 3")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := g.Run(ctx, gitcli.Command{Dir: t.TempDir(), Args: []string{"bg"}})
	if exit, ok := errors.AsType[*gitcli.ExitError](err); !ok || exit.ExitCode != 3 || exit.Stderr != "broken" {
		t.Errorf("err = %v, want git's own exit status 3", err)
	}
	if ctx.Err() == nil {
		t.Error("the context did not end during the run")
	}
	wantGone(t, readPID(t, pidFile))
}

func TestRunSuccessKillsAChildThatHoldsOutput(t *testing.T) {
	g, pidFile := startsChild(t, "echo done")
	out, err := g.Run(t.Context(), gitcli.Command{Dir: t.TempDir(), Args: []string{"bg"}})
	if err != nil || string(out) != "done\n" {
		t.Errorf("Run = %q, %v; want git's output and no error", out, err)
	}
	wantGone(t, readPID(t, pidFile))
}
