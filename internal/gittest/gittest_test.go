package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHermeticReplacesInheritedGitEnv(t *testing.T) {
	hostile := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(hostile, []byte("[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = /nonexistent/gpg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", hostile)
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "elsewhere.git"))
	t.Setenv("GIT_NO_LAZY_FETCH", "0")

	Hermetic(t)

	for name, want := range map[string]string{
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_ATTR_NOSYSTEM":   "1",
		"GIT_NO_LAZY_FETCH":   "1",
	} {
		if got := os.Getenv(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if v, ok := os.LookupEnv("GIT_DIR"); ok {
		t.Errorf("GIT_DIR = %q, want unset", v)
	}
	entries, err := os.ReadDir(os.Getenv("GIT_TEMPLATE_DIR"))
	if err != nil || len(entries) != 0 {
		t.Errorf("GIT_TEMPLATE_DIR %q: entries %v, err %v; want an empty directory", os.Getenv("GIT_TEMPLATE_DIR"), entries, err)
	}

	// A signed commit would fail on the missing gpg program.
	repo := t.TempDir()
	Run(t, repo, "init", "--quiet")
	Run(t, repo, "commit", "--quiet", "--allow-empty", "-m", "unsigned")
}

func TestMainEnvironmentLetsHermeticTestsRunInParallel(t *testing.T) {
	Hermetic(t) // restores what runHermetic changes
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "elsewhere.git"))
	t.Setenv("GIT_CONFIG_GLOBAL", "hostile")
	if isHermetic() {
		t.Error("a hostile environment is taken as hermetic")
	}
	var templates string
	err := runHermetic(func() int {
		templates = os.Getenv("GIT_TEMPLATE_DIR")
		if !isHermetic() {
			t.Error("the environment is not hermetic")
		}
		Hermetic(t)
		if got := os.Getenv("GIT_TEMPLATE_DIR"); got != templates {
			t.Errorf("Hermetic changed the environment: templates in %q, want %q", got, templates)
		}
		return 0
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(templates); !os.IsNotExist(err) {
		t.Errorf("template directory left behind: %v", err)
	}
}

func TestHelpersIgnoreProcessGitEnv(t *testing.T) {
	Hermetic(t)
	repo := t.TempDir()
	Run(t, repo, "init", "--quiet")
	hostile := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(hostile, []byte("[user]\n\tname = Hostile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := t.TempDir()
	if err := os.MkdirAll(filepath.Join(config, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "git", "attributes"), []byte("* eol=crlf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "elsewhere.git"))
	t.Setenv("GIT_CONFIG_GLOBAL", hostile)
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	t.Setenv("XDG_CONFIG_HOME", config)

	if got := Run(t, repo, "rev-parse", "--git-dir"); got != ".git" {
		t.Errorf("git dir = %q, want the repository's own", got)
	}
	if got, err := RunErr(t, repo, "config", "--get", "user.name"); err == nil {
		t.Errorf("user.name = %q, want unset", got)
	}
	if got := Run(t, repo, "check-attr", "eol", "--", "a.txt"); got != "a.txt: eol: unspecified" {
		t.Errorf("check-attr = %q, want eol unspecified", got)
	}
	if got := Run(t, repo, "var", "GIT_AUTHOR_IDENT"); got != CommitName+" <"+CommitEmail+"> "+CommitDate {
		t.Errorf("author = %q, want the fixture identity", got)
	}
	if got := os.Getenv("GIT_CONFIG_GLOBAL"); got != hostile {
		t.Errorf("GIT_CONFIG_GLOBAL = %q after helper runs, want the test's %q kept", got, hostile)
	}
}

func TestHelpersKeepLazyFetchGuard(t *testing.T) {
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	// BloblessClone skips when a helper fetches, so check the guard is set
	// for the helpers here, where losing it fails.
	if !slices.Contains(helperEnv(t), "GIT_NO_LAZY_FETCH=1") {
		t.Fatal("the helpers' environment lacks GIT_NO_LAZY_FETCH=1")
	}
	remote, head := BareWithTree(t, map[string]string{"a.txt": "alpha\n"})
	clone := BloblessClone(t, remote)
	if _, err := RunErr(t, clone, "cat-file", "blob", head+":a.txt"); err == nil {
		t.Error("a helper fetched a missing blob despite the guard")
	}
}

func TestEmptyBare(t *testing.T) {
	dir := EmptyBare(t)
	if got := Run(t, dir, "rev-parse", "--is-bare-repository"); got != "true" {
		t.Errorf("bare = %q, want true", got)
	}
	if got := Run(t, dir, "symbolic-ref", "HEAD"); got != "refs/heads/"+Branch {
		t.Errorf("HEAD = %q, want refs/heads/%s", got, Branch)
	}
	if _, err := RunErr(t, dir, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		t.Error("HEAD resolves, want no commits")
	}
}

func TestBareWithTree(t *testing.T) {
	files := map[string]string{"a.txt": "alpha\n", "dir/b.txt": "beta\n", "empty": ""}
	dir, head := BareWithTree(t, files)
	if got := Run(t, dir, "rev-parse", Branch); got != head {
		t.Errorf("%s = %q, want head %q", Branch, got, head)
	}
	if got := Run(t, dir, "ls-tree", "-r", "--name-only", head); got != "a.txt\ndir/b.txt\nempty" {
		t.Errorf("tree paths = %q", got)
	}
	for path, want := range files {
		if got := Run(t, dir, "cat-file", "blob", head+":"+path); got != strings.TrimSpace(want) {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if _, again := BareWithTree(t, files); again != head {
		t.Errorf("second fixture head %q, want the same id %q", again, head)
	}
}

func TestBloblessCloneRefusesLazyFetch(t *testing.T) {
	remote, head := BareWithTree(t, map[string]string{"a.txt": "alpha\n"})
	clone := BloblessClone(t, remote)

	if got := Run(t, clone, "rev-parse", Branch); got != head {
		t.Fatalf("clone %s = %q, want %q", Branch, got, head)
	}
	if got := Run(t, clone, "config", "remote.origin.partialclonefilter"); got != "blob:none" {
		t.Errorf("partial clone filter = %q, want blob:none", got)
	}
	if _, err := RunErr(t, clone, "cat-file", "blob", head+":a.txt"); err == nil {
		t.Fatal("reading a missing blob succeeded, want the lazy fetch refused")
	}

	// The same read succeeds with the guard off, so the guard is what refused.
	cmd := exec.Command("git", "cat-file", "blob", head+":a.txt")
	cmd.Dir = clone
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=0")
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "alpha\n" {
		t.Errorf("lazy fetch with the guard off: %q, %v; want alpha", out, err)
	}
}

func TestBloblessCloneOfRemoteWithoutBlobs(t *testing.T) {
	clone := BloblessClone(t, EmptyBare(t))
	if got := Run(t, clone, "rev-parse", "--is-bare-repository"); got != "true" {
		t.Errorf("bare = %q, want true", got)
	}
}
