//go:build unix

package githost_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// Windows allows few of these characters in a name.
func TestLocalSendToAnAwkwardPath(t *testing.T) {
	for _, name := range []string{"with space", "co:lon", `qu"ote`, "apos'trophe", `back\slash`, "$HOME"} {
		t.Run(name, func(t *testing.T) {
			gittest.Hermetic(t)
			src, first := gittest.BareWithTree(t, gittest.ContractFiles)
			host := filepath.Join(t.TempDir(), name)
			if err := os.CopyFS(host, os.DirFS(src)); err != nil {
				t.Fatal(err)
			}
			head := extend(t, host, first, "main", "README.md", "rewritten\n")
			h := githost.New(newLocal(t, host, githost.LocalOptions{}))
			dir := mustClone(t, h)
			commit := naming(t, dir, head, map[string]string{"README.md": first + ":README.md"})
			mustApply(t, h, githost.Transaction{
				Send:    &githost.Send{From: dir, Commit: commit},
				Updates: []githost.RefUpdate{{Name: "refs/heads/main", Old: githost.At(head), New: githost.At(commit)}},
			})
		})
	}
}

// processesNaming returns the command lines of processes that hold text.
func processesNaming(t *testing.T, text string) []string {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "args=").Output()
	if err != nil {
		t.Skipf("ps: %v", err)
	}
	var found []string
	for line := range strings.Lines(string(out)) {
		if strings.Contains(line, text) {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("%s: still not so after 5s", what)
}

func TestGitHubCancelledCloneAndFetchLeaveNoProcess(t *testing.T) {
	for _, op := range []string{"clone", "fetch"} {
		t.Run(op, func(t *testing.T) {
			fake := gittest.SeededFakeGitHub(t)
			host := githost.New(fake.Driver(nil))
			dir := t.TempDir()
			run := func(ctx context.Context) error { return host.Clone(ctx, dir) }
			if op == "fetch" {
				dir = mustClone(t, host)
				id := gittest.Run(t, fake.Dir(), "rev-parse", "main:README.md")
				run = func(ctx context.Context) error { return host.FetchObjects(ctx, dir, []string{id}) }
			}
			fake.Delay("GET "+fake.GitPath(), time.Minute)
			asked := fake.Count("GET " + fake.GitPath())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(ctx) }()
			within(t, "the host holds the request", func() bool { return fake.Count("GET "+fake.GitPath()) > asked })
			// The remote helper names the host, whose port is this test's alone.
			if len(processesNaming(t, fake.GitURL())) == 0 {
				t.Error("no git process names the host, so this test proves nothing")
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) || codeOf(err) != "" {
				t.Errorf("error = %v, want the context's, uncoded", err)
			}
			within(t, "every git process is gone", func() bool { return len(processesNaming(t, fake.GitURL())) == 0 })
			if entries, err := os.ReadDir(dir); op == "clone" && (err != nil || len(entries) != 0) {
				t.Errorf("the cancelled clone left %v, %v", entries, err)
			}
		})
	}
}

func TestFetchIntoAnUnwritableCloneIsCloneUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a directory whatever its mode")
	}
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		dir := mustClone(t, r.host)
		first := gittest.Run(t, r.dir, "rev-parse", "main")
		head := extend(t, r.dir, first, "main", "docs/new.md", "new\n")
		pack := filepath.Join(dir, "objects", "pack")
		if err := os.Chmod(pack, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(pack, 0o755) })
		before := len(r.trace.names())

		err := r.host.FetchCommits(t.Context(), dir, []string{head})
		wantCode(t, err, "CLONE_UNWRITABLE")
		p := fault.Payload(err)
		if p.RetryAfter != "" || !strings.Contains(p.Message, pack) || fault.ExitCode(err) != fault.ExitConfig {
			t.Errorf("payload = %+v, exit %d; want git's message naming %s, exit %d, and no retry", p, fault.ExitCode(err), pack, fault.ExitConfig)
		}
		if runs := r.trace.names()[before:]; len(runs) != 1 {
			t.Errorf("git runs = %v, want one", runs)
		}
	})
}

func TestCloneIntoAnUnwritableDirectoryIsCloneUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a directory whatever its mode")
	}
	eachRemote(t, gittest.ContractFiles, func(t *testing.T, r remote) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		err := r.host.Clone(t.Context(), dir)
		wantCode(t, err, "CLONE_UNWRITABLE")
		if p := fault.Payload(err); p.RetryAfter != "" {
			t.Errorf("payload = %+v, want no retry", p)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("the clone directory holds %v, %v; want it empty", entries, err)
		}
	})
}
