// Package gittest makes the process environment hermetic for production
// code that runs git, and runs test-side git and fixtures in an isolated
// environment of their own.
//
// Hermetic changes the process environment with t.Setenv, so a test that
// calls it must not call t.Parallel, unless its package's TestMain calls Main,
// which makes the environment hermetic once. The helpers never change the process
// environment: whatever a test sets, before or after Hermetic, cannot reach
// their git or be undone by them.
package gittest

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// Branch is the default branch of every fixture repository.
const Branch = "main"

// Commit identity and date of fixture commits, fixed so object ids repeat.
const (
	CommitName  = "gittest"
	CommitEmail = "gittest@example.com"
	CommitDate  = "1700000000 +0000"
)

// Hermetic makes the process environment hermetic for git until t ends:
// every inherited GIT_ variable unset, then the isolation variables set (no
// global or system config, no system attributes, an empty template
// directory, and GIT_NO_LAZY_FETCH=1, so a read of a blob a partial clone
// lacks fails instead of fetching it). Some git versions the module supports
// ignore that variable and still fetch; BloblessClone skips the test on one.
// It skips t when git is not on PATH, and changes nothing when the process
// environment is already hermetic, as it is under Main.
//
// gitcli strips every GIT_ variable from its runs but two, so only these
// reach production git: GIT_NO_LAZY_FETCH on every run, and
// GIT_CONFIG_GLOBAL, the null device, for the reads of the global config.
// The rest apply to any other git the test process starts; gitcli's own
// isolation is set by gitcli, not here.
func Hermetic(t testing.TB) {
	t.Helper()
	requireGit(t)
	if isHermetic() {
		return
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if isGitVariable(name) {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatalf("unset %s: %v", name, err)
			}
		}
	}
	for _, kv := range isolation(t.TempDir()) {
		name, value, _ := strings.Cut(kv, "=")
		t.Setenv(name, value)
	}
}

// Main runs a package's tests in a process environment that is hermetic from
// the start, so that they can call t.Parallel. Call it as the whole of TestMain.
// A test that changes the process environment itself must still be serial.
func Main(m *testing.M) {
	if err := runHermetic(m.Run); err != nil {
		fmt.Fprintln(os.Stderr, "gittest:", err)
		os.Exit(1)
	}
}

func runHermetic(run func() int) (err error) {
	templates, err := os.MkdirTemp("", "gittest-templates-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(templates)) }()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); isGitVariable(name) {
			if err := os.Unsetenv(name); err != nil {
				return err
			}
		}
	}
	for _, kv := range isolation(templates) {
		name, value, _ := strings.Cut(kv, "=")
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	run()
	return nil
}

// isHermetic reports whether the GIT_ variables of the process environment are
// the isolation variables and no others.
func isHermetic() bool {
	templates := os.Getenv("GIT_TEMPLATE_DIR")
	if entries, err := os.ReadDir(templates); err != nil || len(entries) != 0 {
		return false
	}
	var have []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); isGitVariable(name) {
			have = append(have, kv)
		}
	}
	want := isolation(templates)
	slices.Sort(have)
	slices.Sort(want)
	return slices.Equal(have, want)
}

// LocalZone makes the process's local time zone +05:45 until t ends, so a test
// can tell a local time from a UTC one on any machine. Call it before starting
// anything that reads the time, and never in a test that calls t.Parallel.
func LocalZone(t testing.TB) {
	t.Helper()
	old := time.Local
	t.Cleanup(func() { time.Local = old })
	time.Local = time.FixedZone("", 5*60*60+45*60)
}

func requireGit(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
}

func isGitVariable(name string) bool { return strings.HasPrefix(strings.ToUpper(name), "GIT_") }

// isolation is the hermetic git environment. templates is an empty directory,
// not an empty value, since Windows may drop an empty variable.
func isolation(templates string) []string {
	return []string{
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TEMPLATE_DIR=" + templates,
		"GIT_NO_LAZY_FETCH=1",
	}
}

// helperEnv is the environment of a helper's git: the process environment
// without any GIT_ variable, the isolation variables, the default
// attributes and excludes files nulled, and the fixture identity.
func helperEnv(t testing.TB) []string {
	var env []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !isGitVariable(name) {
			env = append(env, kv)
		}
	}
	env = append(env, isolation(t.TempDir())...)
	return append(env,
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=core.attributesFile", "GIT_CONFIG_VALUE_0="+os.DevNull,
		"GIT_CONFIG_KEY_1=core.excludesFile", "GIT_CONFIG_VALUE_1="+os.DevNull,
		"GIT_AUTHOR_NAME="+CommitName, "GIT_AUTHOR_EMAIL="+CommitEmail, "GIT_AUTHOR_DATE="+CommitDate,
		"GIT_COMMITTER_NAME="+CommitName, "GIT_COMMITTER_EMAIL="+CommitEmail, "GIT_COMMITTER_DATE="+CommitDate,
	)
}

// Run runs git in dir in the helpers' isolated environment and returns its trimmed standard
// output. A non-zero exit fails t with git's standard error.
func Run(t testing.TB, dir string, args ...string) string {
	t.Helper()
	return RunInput(t, dir, "", args...)
}

// RunInput is Run with stdin as git's standard input.
func RunInput(t testing.TB, dir, stdin string, args ...string) string {
	t.Helper()
	out, err := run(t, dir, stdin, args)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// RunErr runs git in dir in the helpers' isolated environment and returns its trimmed standard
// output and, for a failed run, an error that holds git's standard error.
// Use it when a test expects git to fail.
func RunErr(t testing.TB, dir string, args ...string) (string, error) {
	t.Helper()
	return run(t, dir, "", args)
}

func run(t testing.TB, dir, stdin string, args []string) (string, error) {
	t.Helper()
	requireGit(t)
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = helperEnv(t)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(stdout.String()), fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// EmptyBare returns a new bare repository with no commits, whose HEAD names
// Branch.
func EmptyBare(t testing.TB) string {
	t.Helper()
	parent := t.TempDir()
	dir := filepath.Join(parent, "remote.git")
	Run(t, parent, "init", "--quiet", "--bare", "--initial-branch="+Branch, dir)
	return dir
}

// LocalDriver returns a githost.Local over a new empty bare repository, run
// with the process environment under Hermetic. now is its host clock; nil is
// time.Now.
func LocalDriver(t testing.TB, now func() time.Time) *githost.Local {
	t.Helper()
	Hermetic(t)
	l, err := githost.NewLocal(EmptyBare(t), githost.LocalOptions{Env: gitcli.ProcessEnv(), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// BareWithTree returns a new bare repository whose Branch holds one commit
// of files, keyed by slash-separated path, and the commit's id.
func BareWithTree(t testing.TB, files map[string]string) (dir, head string) {
	t.Helper()
	dir = EmptyBare(t)
	RunInput(t, dir, fastImport(files), "fast-import", "--quiet")
	return dir, Run(t, dir, "rev-parse", "refs/heads/"+Branch)
}

// fastImport is a git fast-import stream committing files to Branch.
func fastImport(files map[string]string) string {
	var b strings.Builder
	data := func(s string) { fmt.Fprintf(&b, "data %d\n%s\n", len(s), s) }
	fmt.Fprintf(&b, "commit refs/heads/%s\ncommitter %s <%s> %s\n", Branch, CommitName, CommitEmail, CommitDate)
	data("gittest fixture")
	for _, path := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&b, "M 100644 inline %s\n", path)
		data(files[path])
	}
	return b.String()
}

// BloblessClone enables filtered fetches on the bare repository remote and
// returns a new bare blobless clone of it, made over a file:// URL so the
// filter applies. Its blobs are absent until fetched explicitly.
//
// It checks that by reading one absent blob: t is skipped when the read
// succeeds, as this git then ignores GIT_NO_LAZY_FETCH, and fails when the
// filter left blobs in the clone. A remote without blobs has nothing to
// check.
func BloblessClone(t testing.TB, remote string) string {
	t.Helper()
	Run(t, remote, "config", "uploadpack.allowFilter", "true")
	parent := t.TempDir()
	dir := filepath.Join(parent, "clone.git")
	Run(t, parent, "clone", "--quiet", "--bare", "--filter=blob:none", gitcli.FileURL(remote), dir)
	checkBlobless(t, dir)
	return dir
}

// checkBlobless holds BloblessClone's promise for the clone in dir. It asks
// git what it does rather than reading its version, as the guard against
// lazy fetches was backported.
func checkBlobless(t testing.TB, dir string) {
	t.Helper()
	if got := Run(t, dir, "config", "remote.origin.partialclonefilter"); got != "blob:none" {
		t.Fatalf("partial clone filter = %q, want blob:none", got)
	}
	var present strings.Builder
	// --missing=print lists an absent object as "?<id>", without fetching it.
	for line := range strings.Lines(Run(t, dir, "rev-list", "--objects", "--all", "--missing=print")) {
		id, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if missing, ok := strings.CutPrefix(id, "?"); ok {
			if _, err := RunErr(t, dir, "cat-file", "blob", missing); err == nil {
				t.Skip("git ignores GIT_NO_LAZY_FETCH: reading an absent blob fetched it")
			}
			return
		}
		present.WriteString(id + "\n")
	}
	if types := RunInput(t, dir, present.String(), "cat-file", "--batch-check=%(objecttype)"); slices.Contains(strings.Fields(types), "blob") {
		t.Fatal("the blobless clone holds blobs: the filter did not apply")
	}
}
