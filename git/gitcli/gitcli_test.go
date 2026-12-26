package gitcli_test

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/internal/gittest"
)

// newGit returns a Git over the process environment as the test has set it.
func newGit(t *testing.T, opts gitcli.Options) *gitcli.Git {
	t.Helper()
	opts.Env = gitcli.ProcessEnv()
	g, err := gitcli.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func run(t *testing.T, g *gitcli.Git, dir string, args ...string) string {
	t.Helper()
	out, err := g.Run(t.Context(), gitcli.Command{Dir: dir, Args: args})
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// plainGit runs git as a program would without gitcli, to show a fixture
// would change git's behaviour.
func plainGit(t *testing.T, dir, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// fakeGit makes the PATH hold only a git that prints versionLine, and
// returns a count of the times it has started.
func fakeGit(t *testing.T, versionLine string) (runs func() int) {
	t.Helper()
	return installFakeGit(t, "echo '"+versionLine+"'\n", "@echo "+versionLine+"\r\n")
}

// stallingGit makes the PATH hold only a git that never answers, and returns
// a count of the times it has started. On unix it becomes the sleep, so a
// kill ends it at once instead of orphaning a child that holds its output.
func stallingGit(t *testing.T) (runs func() int) {
	t.Helper()
	sleep := "sleep"
	if runtime.GOOS != "windows" {
		var err error
		if sleep, err = exec.LookPath("sleep"); err != nil {
			t.Fatal(err)
		}
	}
	return installFakeGit(t, "exec '"+sleep+"' 30\n", "@ping -n 31 127.0.0.1 >nul\r\n")
}

func installFakeGit(t *testing.T, shBody, batBody string) (runs func() int) {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	if runtime.GOOS == "windows" {
		writeFile(t, filepath.Join(dir, "git.bat"), "@echo run>>\""+calls+"\"\r\n"+batBody)
	} else {
		writeFile(t, filepath.Join(dir, "git"), "#!/bin/sh\necho run >>'"+calls+"'\n"+shBody)
		if err := os.Chmod(filepath.Join(dir, "git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	return func() int {
		t.Helper()
		data, err := os.ReadFile(calls)
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "run")
	}
}

func assertUnavailable(t *testing.T, err error, details [][2]string) {
	t.Helper()
	p := fault.Payload(err)
	if p == nil || p.Code != "GIT_UNAVAILABLE" || p.Exit() != fault.ExitConfig {
		t.Fatalf("payload %+v, want GIT_UNAVAILABLE exiting %d", p, fault.ExitConfig)
	}
	if p.Fix != "Install git 2.31 or later and put it on PATH" {
		t.Errorf("fix = %q", p.Fix)
	}
	for _, d := range details {
		if !slices.Contains(p.Details, d) {
			t.Errorf("details %v lack %v", p.Details, d)
		}
	}
}

func TestRunIgnoresUserGlobalConfig(t *testing.T) {
	gittest.Hermetic(t)
	remote, head := gittest.BareWithTree(t, map[string]string{"a.txt": "a\n"})
	home := t.TempDir()
	marker := filepath.Join(home, "helper-ran")
	global := filepath.Join(home, ".gitconfig")
	writeFile(t, global, `[url "file:///nonexistent/"]
	insteadOf = `+gitcli.FileURL(remote)+`
[credential]
	helper = "!f() { touch '`+filepath.ToSlash(marker)+`'; echo username=u; echo password=p; }; f"
`)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	work := t.TempDir()
	credentialQuery := "protocol=https\nhost=example.com\n\n"

	// Without gitcli the fixture redirects the remote and answers credentials.
	if out, err := plainGit(t, work, "", "ls-remote", gitcli.FileURL(remote)); err == nil {
		t.Fatalf("plain ls-remote succeeded despite insteadOf: %s", out)
	}
	if out, err := plainGit(t, work, credentialQuery, "credential", "fill"); err != nil || !strings.Contains(out, "password=p") {
		t.Fatalf("plain credential fill = %q, %v; want the helper's answer", out, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatalf("helper marker: %v", err)
	}

	g := newGit(t, gitcli.Options{})
	if out := run(t, g, work, "ls-remote", gitcli.FileURL(remote)); !strings.HasPrefix(out, head) {
		t.Errorf("ls-remote = %q, want the remote's head %s", out, head)
	}
	out, err := g.Run(t.Context(), gitcli.Command{Dir: work, Args: []string{"credential", "fill"}, Stdin: strings.NewReader(credentialQuery)})
	if _, ok := errors.AsType[*gitcli.ExitError](err); !ok {
		t.Errorf("credential fill = %q, %v; want an exit error with no helper and no prompt", out, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("credential helper ran: %v", err)
	}
}

func TestRunIgnoresNetrc(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps HOME, so the netrc file is still read")
	}
	gittest.Hermetic(t)
	var mu sync.Mutex
	var sent []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if auth := r.Header.Get("Authorization"); auth != "" {
			sent = append(sent, auth)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	sentCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(sent)
	}
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".netrc"), "machine 127.0.0.1\nlogin netrcuser\npassword netrcpass\n")
	t.Setenv("HOME", home)
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("SSH_ASKPASS", "")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	work := t.TempDir()
	url := server.URL + "/r.git"

	// Without gitcli the netrc user answers the 401.
	if out, err := plainGit(t, work, "", "ls-remote", url); err == nil || sentCount() == 0 {
		t.Fatalf("plain ls-remote = %q, %v, sent %d; want the netrc credential refused", out, err, sentCount())
	}
	before := sentCount()

	_, err := newGit(t, gitcli.Options{}).Run(t.Context(), gitcli.Command{Dir: work, Args: []string{"ls-remote", url}})
	if _, ok := errors.AsType[*gitcli.ExitError](err); !ok {
		t.Errorf("ls-remote: %v, want an exit error", err)
	}
	if n := sentCount() - before; n != 0 {
		t.Errorf("gitcli sent a credential %d times, want none", n)
	}
}

func TestCredentialStaysOffArgsAndTrace(t *testing.T) {
	gittest.Hermetic(t)
	const secret = "s3cret-token"
	var events []gitcli.Event
	g := newGit(t, gitcli.Options{
		Config: []gitcli.ConfigEntry{{Key: "http.extraHeader", Value: "Authorization: Bearer " + secret}},
		Trace:  func(e gitcli.Event) { events = append(events, e) },
	})
	work := t.TempDir()
	if got := run(t, g, work, "config", "--get", "http.extraHeader"); got != "Authorization: Bearer "+secret {
		t.Fatalf("git received header %q", got)
	}
	if len(events) == 0 {
		t.Fatal("no trace events")
	}
	last := events[len(events)-1]
	if !slices.Equal(last.Args, []string{"config", "--get", "http.extraHeader"}) || last.Dir != work || last.ExitCode != 0 || last.Duration <= 0 {
		t.Errorf("last event = %+v", last)
	}
	if !slices.Contains(last.Config, gitcli.ConfigEntry{Key: "http.extraHeader", Value: "Authorization: " + gitcli.Redacted}) {
		t.Errorf("event config %v lacks the redacted header", last.Config)
	}
	for _, e := range events {
		for _, arg := range e.Args {
			if strings.Contains(arg, secret) {
				t.Errorf("argument %q holds the token", arg)
			}
		}
		for _, c := range e.Config {
			if strings.Contains(c.Value, secret) {
				t.Errorf("traced config %v holds the token", c)
			}
		}
	}
}

func TestTraceRedactsURLArguments(t *testing.T) {
	gittest.Hermetic(t)
	var events []gitcli.Event
	g := newGit(t, gitcli.Options{
		Config: []gitcli.ConfigEntry{{Key: "http.https://example.invalid/.sslVerify", Value: "false"}},
		Trace:  func(e gitcli.Event) { events = append(events, e) },
	})
	args := []string{"config", "--get-urlmatch", "http.sslVerify", "https://user:s3cret@example.invalid/r.git"}
	if got := run(t, g, t.TempDir(), args...); got != "false" {
		t.Fatalf("urlmatch = %q, want false", got)
	}
	last := events[len(events)-1]
	if got := last.Args[len(last.Args)-1]; got != "https://user:"+gitcli.Redacted+"@example.invalid/r.git" {
		t.Errorf("traced argument = %q, want the password redacted", got)
	}
	if !strings.Contains(args[len(args)-1], "s3cret") {
		t.Error("redaction changed the caller's arguments")
	}
}

func TestOldGitIsUnavailable(t *testing.T) {
	fakeGit(t, "git version 2.30.9")
	g := newGit(t, gitcli.Options{})
	ctx := t.Context()

	_, err := g.Run(ctx, gitcli.Command{Dir: t.TempDir(), Args: []string{"status"}})
	assertUnavailable(t, err, [][2]string{{"version", "2.30.9"}, {"minimum", "2.31.0"}})
	v, err := g.CheckVersion(ctx)
	assertUnavailable(t, err, nil)
	if v != (gitcli.Version{Major: 2, Minor: 30, Patch: 9}) {
		t.Errorf("CheckVersion version = %v, want 2.30.9", v)
	}
	_, err = g.GlobalIdentity(ctx)
	assertUnavailable(t, err, nil)
}

func TestVersionCheckedOncePerBinary(t *testing.T) {
	runs := fakeGit(t, "git version 2.40.0")
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	first := newGit(t, gitcli.Options{})
	if _, err := first.CheckVersion(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled check: %v, want context.Canceled", err)
	}
	if n := runs(); n != 0 {
		t.Fatalf("cancelled check ran git %d times", n)
	}

	want := gitcli.Version{Major: 2, Minor: 40}
	for i, g := range []*gitcli.Git{first, first, newGit(t, gitcli.Options{})} {
		if v, err := g.CheckVersion(t.Context()); err != nil || v != want {
			t.Fatalf("check %d = %v, %v; want %v", i, v, err, want)
		}
	}
	if n := runs(); n != 1 {
		t.Errorf("git --version ran %d times, want once for the binary", n)
	}
}

func TestVersionWaiterKeepsItsDeadline(t *testing.T) {
	runs := stallingGit(t)
	g := newGit(t, gitcli.Options{})
	holderCtx, stopHolder := context.WithCancel(t.Context())
	holderDone := make(chan error, 1)
	go func() {
		_, err := g.CheckVersion(holderCtx)
		holderDone <- err
	}()
	defer func() {
		stopHolder()
		if err := <-holderDone; !errors.Is(err, context.Canceled) {
			t.Errorf("stalled check: %v, want context.Canceled", err)
		}
	}()
	for start := time.Now(); runs() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("the stalled check never started git")
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := g.CheckVersion(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("waiter returned %v after %v, want its own deadline", err, time.Since(start))
	}
}

func TestUnrecognisedGitIsUnavailable(t *testing.T) {
	fakeGit(t, "not git at all")
	_, err := newGit(t, gitcli.Options{}).CheckVersion(t.Context())
	assertUnavailable(t, err, [][2]string{{"minimum", "2.31.0"}})
}

func TestMissingGitIsUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := newGit(t, gitcli.Options{}).Run(t.Context(), gitcli.Command{Dir: t.TempDir(), Args: []string{"status"}})
	assertUnavailable(t, err, [][2]string{{"minimum", "2.31.0"}})

	zero, err := gitcli.New(gitcli.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = zero.CheckVersion(t.Context())
	assertUnavailable(t, err, nil)
}

func TestRunInAMissingDirectoryNamesIt(t *testing.T) {
	gittest.Hermetic(t)
	dir := filepath.Join(t.TempDir(), "gone")
	_, err := newGit(t, gitcli.Options{}).Run(t.Context(), gitcli.Command{Dir: dir, Args: []string{"status"}})
	if pe, ok := errors.AsType[*fs.PathError](err); !ok || pe.Op != "chdir" || pe.Path != dir || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want a chdir to %s that finds nothing", err, dir)
	}
}

func TestCheckVersion(t *testing.T) {
	gittest.Hermetic(t)
	v, err := newGit(t, gitcli.Options{}).CheckVersion(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if v.Less(gitcli.MinVersion) {
		t.Errorf("version %v is below the minimum yet passed", v)
	}
}

func TestRunStripsProcessEnv(t *testing.T) {
	gittest.Hermetic(t)
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "--quiet")
	config := filepath.Join(t.TempDir(), "config")
	writeFile(t, filepath.Join(config, "git", "attributes"), "* eol=crlf\n")
	t.Setenv("XDG_CONFIG_HOME", config)
	if out, _ := plainGit(t, repo, "", "check-attr", "eol", "--", "a.txt"); out != "a.txt: eol: crlf" {
		t.Fatalf("plain check-attr = %q, want the user attributes file applied", out)
	}

	elsewhere := gittest.EmptyBare(t)
	t.Setenv("GIT_DIR", elsewhere)
	t.Setenv("GIT_CONFIG_PARAMETERS", "'user.name'='Leak'")
	t.Setenv("HTTPS_PROXY", "http://leak.invalid:3128")
	g := newGit(t, gitcli.Options{Config: []gitcli.ConfigEntry{{Key: "alias.printenv", Value: "!env"}}})

	gitDir, err := filepath.EvalSymlinks(run(t, g, repo, "rev-parse", "--absolute-git-dir"))
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(filepath.Join(repo, ".git")); gitDir != want {
		t.Errorf("git dir = %q, want %q", gitDir, want)
	}
	if out, err := g.Run(t.Context(), gitcli.Command{Dir: repo, Args: []string{"config", "--get", "user.name"}}); err == nil {
		t.Errorf("user.name = %q, want unset", out)
	}
	if out := run(t, g, repo, "check-attr", "eol", "--", "a.txt"); out != "a.txt: eol: unspecified" {
		t.Errorf("check-attr = %q, want eol unspecified", out)
	}

	env := strings.Split(run(t, g, repo, "printenv"), "\n")
	if !slices.Contains(env, "GIT_NO_LAZY_FETCH=1") {
		t.Error("GIT_NO_LAZY_FETCH=1 did not reach git")
	}
	for _, kv := range env {
		if strings.Contains(kv, "leak.invalid") || strings.Contains(kv, "Leak") || strings.Contains(kv, elsewhere) {
			t.Errorf("git inherited %q", kv)
		}
	}
}

func TestGlobalIdentity(t *testing.T) {
	gittest.Hermetic(t)
	ctx := t.Context()

	id, err := newGit(t, gitcli.Options{}).GlobalIdentity(ctx)
	if err != nil || id != (gitcli.Identity{}) {
		t.Errorf("hermetic identity = %+v, %v; want none", id, err)
	}

	fixture := filepath.Join(t.TempDir(), "gitconfig")
	writeFile(t, fixture, "[user]\n\tname = Fixture\n\temail = fixture@example.com\n")
	t.Setenv("GIT_CONFIG_GLOBAL", fixture)
	id, err = newGit(t, gitcli.Options{}).GlobalIdentity(ctx)
	if want := (gitcli.Identity{Name: "Fixture", Email: "fixture@example.com"}); err != nil || id != want {
		t.Errorf("fixture identity = %+v, %v; want %+v", id, err, want)
	}
}

func TestGlobalHTTPSettings(t *testing.T) {
	gittest.Hermetic(t)
	const repo = "https://github.com/acme/repo.git"
	got, err := newGit(t, gitcli.Options{}).GlobalHTTPSettings(t.Context(), repo)
	if err != nil || got != nil {
		t.Errorf("hermetic settings = %+v, %v; want none", got, err)
	}

	dir := t.TempDir()
	included := filepath.Join(dir, "included")
	writeFile(t, included, "[http]\n\tsslCAPath = /etc/certs\n")
	fixture := filepath.Join(dir, "gitconfig")
	writeFile(t, fixture, "[include]\n\tpath = "+filepath.ToSlash(included)+"\n"+
		"[http]\n\tproxy = http://u:secret@proxy:3128\n\tsslCAInfo = /etc/ca.pem\n\tproxySSLCAInfo = /etc/proxy.pem\n"+
		"\tproxyAuthMethod = basic\n\tsslVerify = false\n"+
		"[http \"https://github.com/acme/\"]\n\tproxy = \"\"\n"+
		"[http \"https://*.github.com\"]\n\tsslCAInfo = /etc/api.pem\n"+
		"[http \"https://Inside.Example/\"]\n\tsslCAInfo = /etc/inside.pem\n"+
		"[https]\n\tproxy = http://other\n")
	t.Setenv("GIT_CONFIG_GLOBAL", fixture)
	g := newGit(t, gitcli.Options{})
	for target, want := range map[string][]gitcli.ConfigEntry{
		repo: {
			{Key: "http.proxy", Value: ""},
			{Key: "http.proxysslcainfo", Value: "/etc/proxy.pem"},
			{Key: "http.sslcainfo", Value: "/etc/ca.pem"},
			{Key: "http.sslcapath", Value: "/etc/certs"},
		},
		"https://api.github.com/repos/acme/repo": {
			{Key: "http.proxy", Value: "http://u:secret@proxy:3128"},
			{Key: "http.proxysslcainfo", Value: "/etc/proxy.pem"},
			{Key: "http.sslcainfo", Value: "/etc/api.pem"},
			{Key: "http.sslcapath", Value: "/etc/certs"},
		},
	} {
		got, err := g.GlobalHTTPSettings(t.Context(), target)
		slices.SortFunc(got, func(a, b gitcli.ConfigEntry) int { return strings.Compare(a.Key, b.Key) })
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("settings for %s = %+v, %v; want %+v", target, got, err, want)
		}
	}
}

func TestGlobalIdentityPartial(t *testing.T) {
	gittest.Hermetic(t)
	fixture := filepath.Join(t.TempDir(), "gitconfig")
	writeFile(t, fixture, "[user]\n\temail = only@example.com\n")
	t.Setenv("GIT_CONFIG_GLOBAL", fixture)
	id, err := newGit(t, gitcli.Options{}).GlobalIdentity(t.Context())
	if want := (gitcli.Identity{Email: "only@example.com"}); err != nil || id != want {
		t.Errorf("identity = %+v, %v; want %+v", id, err, want)
	}
}

func TestGlobalIdentityReadsBothGlobalFiles(t *testing.T) {
	gittest.Hermetic(t)
	home := t.TempDir()
	xdg := filepath.Join(home, ".config")
	writeFile(t, filepath.Join(xdg, "git", "config"), "[user]\n\tname = Xdg\n\temail = xdg@example.com\n")
	writeFile(t, filepath.Join(home, ".gitconfig"), "[user]\n\temail = home@example.com\n")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if err := os.Unsetenv("GIT_CONFIG_GLOBAL"); err != nil {
		t.Fatal(err)
	}

	id, err := newGit(t, gitcli.Options{}).GlobalIdentity(t.Context())
	if want := (gitcli.Identity{Name: "Xdg", Email: "home@example.com"}); err != nil || id != want {
		t.Errorf("identity = %+v, %v; want %+v", id, err, want)
	}
}

func TestGlobalIdentityIgnoresIncludeIfGitdir(t *testing.T) {
	gittest.Hermetic(t)
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "--quiet")
	gittest.Run(t, repo, "config", "user.name", "Local")
	home := t.TempDir()
	override := filepath.Join(home, "override.gitconfig")
	writeFile(t, override, "[user]\n\tname = Override\n\temail = override@example.com\n")
	writeFile(t, filepath.Join(home, ".gitconfig"), `[user]
	name = Global
	email = global@example.com
[includeIf "gitdir:`+filepath.ToSlash(repo)+`/"]
	path = `+filepath.ToSlash(override)+`
[includeIf "gitdir:**"]
	path = `+filepath.ToSlash(override)+`
`)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if err := os.Unsetenv("GIT_CONFIG_GLOBAL"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	// A git linked inside the repository puts the read's working directory
	// there too, so only GIT_DIR keeps the override and the repository's own
	// name out.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(repo, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realGit, filepath.Join(bin, "git")); err != nil {
		t.Skipf("cannot link git into the repository: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Without GIT_DIR the override and the local name apply here.
	if out, err := plainGit(t, repo, "", "config", "--global", "--includes", "--get", "user.name"); err != nil || out != "Override" {
		t.Fatalf("plain read in the repository = %q, %v; want Override", out, err)
	}
	if out, err := plainGit(t, repo, "", "config", "--includes", "--get", "user.name"); err != nil || out != "Local" {
		t.Fatalf("plain effective read = %q, %v; want Local", out, err)
	}

	id, err := newGit(t, gitcli.Options{}).GlobalIdentity(t.Context())
	if want := (gitcli.Identity{Name: "Global", Email: "global@example.com"}); err != nil || id != want {
		t.Errorf("identity = %+v, %v; want %+v", id, err, want)
	}
}

func TestGlobalIdentityFromDeletedWorkingDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot remove the working directory of a running process")
	}
	gittest.Hermetic(t)
	fixture := filepath.Join(t.TempDir(), "gitconfig")
	writeFile(t, fixture, "[user]\n\tname = Fixture\n\temail = fixture@example.com\n")
	t.Setenv("GIT_CONFIG_GLOBAL", fixture)
	gone := filepath.Join(t.TempDir(), "gone")
	writeFile(t, filepath.Join(gone, "f"), "")
	t.Chdir(gone)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	id, err := newGit(t, gitcli.Options{}).GlobalIdentity(t.Context())
	if want := (gitcli.Identity{Name: "Fixture", Email: "fixture@example.com"}); err != nil || id != want {
		t.Errorf("identity = %+v, %v; want %+v", id, err, want)
	}
}

func TestRunRefusesLazyFetch(t *testing.T) {
	gittest.Hermetic(t)
	remote, head := gittest.BareWithTree(t, map[string]string{"a.txt": "a\n"})
	clone := gittest.BloblessClone(t, remote)
	_, err := newGit(t, gitcli.Options{}).Run(t.Context(), gitcli.Command{Dir: clone, Args: []string{"cat-file", "blob", head + ":a.txt"}})
	if _, ok := errors.AsType[*gitcli.ExitError](err); !ok {
		t.Errorf("reading a missing blob: %v, want an exit error", err)
	}
}

func TestRunCommitIdentity(t *testing.T) {
	gittest.Hermetic(t)
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "--quiet")
	when := time.Date(2026, 12, 10, 17, 0, 0, 0, time.FixedZone("", 10*3600))
	_, err := newGit(t, gitcli.Options{}).Run(t.Context(), gitcli.Command{
		Dir:       repo,
		Args:      []string{"commit", "--quiet", "--allow-empty", "-m", "c"},
		Author:    &gitcli.Signature{Name: "Ann", Email: "ann@example.com", When: when},
		Committer: &gitcli.Signature{Name: "Cy", Email: "cy@example.com", When: when.Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := gittest.Run(t, repo, "log", "-1", "--format=%an|%ae|%ad|%cn|%ce|%cd", "--date=raw")
	if want := "Ann|ann@example.com|1796886000 +1000|Cy|cy@example.com|1796889600 +1000"; got != want {
		t.Errorf("commit = %q, want %q", got, want)
	}
}

func TestRunIndexFile(t *testing.T) {
	gittest.Hermetic(t)
	repo, head := gittest.BareWithTree(t, map[string]string{"a": "a"})
	index := filepath.Join(t.TempDir(), "index")
	// An inherited index never reaches git; only the command's does.
	inherited := filepath.Join(t.TempDir(), "inherited")
	t.Setenv("GIT_INDEX_FILE", inherited)
	g := newGit(t, gitcli.Options{})
	if _, err := g.Run(t.Context(), gitcli.Command{Dir: repo, Args: []string{"read-tree", head}, IndexFile: index}); err != nil {
		t.Fatal(err)
	}
	out, err := g.Run(t.Context(), gitcli.Command{Dir: repo, Args: []string{"ls-files", "--cached"}, IndexFile: index})
	if err != nil || string(out) != "a\n" {
		t.Errorf("ls-files = %q, %v", out, err)
	}
	for _, p := range []string{inherited, filepath.Join(repo, "index")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v, want no index there", p, err)
		}
	}
}

func TestRunCommitEarlyDate(t *testing.T) {
	gittest.Hermetic(t)
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "--quiet")
	sig := &gitcli.Signature{Name: "Ann", Email: "ann@example.com", When: time.Unix(1000, 0).UTC()}
	_, err := newGit(t, gitcli.Options{}).Run(t.Context(), gitcli.Command{
		Dir:       repo,
		Args:      []string{"commit", "--quiet", "--allow-empty", "-m", "c"},
		Author:    sig,
		Committer: sig,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := gittest.Run(t, repo, "log", "-1", "--format=%ad|%cd", "--date=raw"); got != "1000 +0000|1000 +0000" {
		t.Errorf("dates = %q, want 1000 +0000 for both", got)
	}
}

func TestRunSkipsRepositoryHooks(t *testing.T) {
	gittest.Hermetic(t)
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "--quiet")
	hook := filepath.Join(repo, ".git", "hooks", "pre-commit")
	if err := os.MkdirAll(filepath.Dir(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := gittest.RunErr(t, repo, "commit", "--quiet", "--allow-empty", "-m", "plain"); err == nil {
		t.Fatal("the failing pre-commit hook did not stop a plain git commit")
	}
	sig := &gitcli.Signature{Name: "Ann", Email: "ann@example.com"}
	_, err := newGit(t, gitcli.Options{}).Run(t.Context(), gitcli.Command{
		Dir:       repo,
		Args:      []string{"commit", "--quiet", "--allow-empty", "-m", "c"},
		Author:    sig,
		Committer: sig,
	})
	if err != nil {
		t.Fatalf("commit with a failing pre-commit hook: %v", err)
	}
}

func TestRunSucceedsWhileAChildHoldsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the alias needs a unix shell to leave a child running")
	}
	gittest.Hermetic(t)
	g := newGit(t, gitcli.Options{Config: []gitcli.ConfigEntry{{Key: "alias.bg", Value: "!sleep 10 & echo done"}}})
	if _, err := g.CheckVersion(t.Context()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := g.Run(t.Context(), gitcli.Command{Dir: t.TempDir(), Args: []string{"bg"}})
	if err != nil || string(out) != "done\n" {
		t.Errorf("Run = %q, %v; want git's output and no error", out, err)
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Errorf("Run took %v, want the wait delay, not the child's lifetime", d)
	}
}

func TestRunConfigAppliesToOneRun(t *testing.T) {
	gittest.Hermetic(t)
	var traced [][]gitcli.ConfigEntry
	g := newGit(t, gitcli.Options{
		Config: []gitcli.ConfigEntry{{Key: "x.y", Value: "every run"}},
		Trace:  func(e gitcli.Event) { traced = append(traced, e.Config) },
	})
	cmd := gitcli.Command{Dir: t.TempDir(), Args: []string{"config", "--get", "x.y"}}
	withConfig := cmd
	withConfig.Config = []gitcli.ConfigEntry{{Key: "x.y", Value: "this run"}}
	for _, tt := range []struct {
		cmd  gitcli.Command
		want string
	}{{withConfig, "this run\n"}, {cmd, "every run\n"}} {
		if out, err := g.Run(t.Context(), tt.cmd); err != nil || string(out) != tt.want {
			t.Errorf("x.y = %q, %v; want %q", out, err, tt.want)
		}
		if last := traced[len(traced)-1]; last[len(last)-1].Value+"\n" != tt.want {
			t.Errorf("traced config %v, want it to end in %q", last, tt.want)
		}
	}
	withConfig.Config = []gitcli.ConfigEntry{{Key: "nosection", Value: "v"}}
	if _, err := g.Run(t.Context(), withConfig); err == nil {
		t.Error("Run accepted a config key with no section")
	}
}

func TestRunStdinAndFailure(t *testing.T) {
	gittest.Hermetic(t)
	g := newGit(t, gitcli.Options{})
	work := t.TempDir()

	out, err := g.Run(t.Context(), gitcli.Command{Dir: work, Args: []string{"hash-object", "--stdin"}, Stdin: strings.NewReader("hi\n")})
	if err != nil || strings.TrimSpace(string(out)) != "45b983be36b73c0788dc9cbcb76cbb80fc7bb057" {
		t.Errorf("hash-object = %q, %v", out, err)
	}

	_, err = g.Run(t.Context(), gitcli.Command{Dir: work, Args: []string{"rev-parse", "--verify", "no-such-ref"}})
	exit, ok := errors.AsType[*gitcli.ExitError](err)
	if !ok {
		t.Fatalf("err = %v, want *ExitError", err)
	}
	if exit.ExitCode != 128 || !strings.Contains(exit.Stderr, "not a git repository") ||
		!slices.Equal(exit.Args, []string{"rev-parse", "--verify", "no-such-ref"}) {
		t.Errorf("exit error = %+v", exit)
	}
	if !strings.HasPrefix(err.Error(), "git rev-parse: exit status 128: ") {
		t.Errorf("message = %q", err)
	}
	if p := fault.Payload(err); p.Code != fault.CodeUnknown.String() {
		t.Errorf("payload code = %q, want UNKNOWN for an unclassified git failure", p.Code)
	}
}

func TestRunCancelled(t *testing.T) {
	gittest.Hermetic(t)
	g := newGit(t, gitcli.Options{})
	if _, err := g.CheckVersion(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(r.Close(), w.Close()); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = g.Run(ctx, gitcli.Command{Dir: t.TempDir(), Args: []string{"hash-object", "--stdin"}, Stdin: r})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context deadline", err)
	}
}

func TestRunKeepsExitErrorWhenContextEndsAfterExit(t *testing.T) {
	gittest.Hermetic(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g := newGit(t, gitcli.Options{Trace: func(e gitcli.Event) {
		if e.Args[0] == "rev-parse" {
			cancel() // git has exited; the result is not yet classified
		}
	}})
	_, err := g.Run(ctx, gitcli.Command{Dir: t.TempDir(), Args: []string{"rev-parse", "--verify", "no-such-ref"}})
	if exit, ok := errors.AsType[*gitcli.ExitError](err); !ok || exit.ExitCode != 128 {
		t.Errorf("err = %v, want git's own exit error", err)
	}
	if ctx.Err() == nil {
		t.Fatal("the trace hook did not end the context")
	}
}

func TestRunRejectsBadCommands(t *testing.T) {
	gittest.Hermetic(t)
	g := newGit(t, gitcli.Options{})
	dir := t.TempDir()
	for name, cmd := range map[string]gitcli.Command{
		"no dir":         {Args: []string{"status"}},
		"no args":        {Dir: dir},
		"author email":   {Dir: dir, Args: []string{"status"}, Author: &gitcli.Signature{Name: "A"}},
		"committer name": {Dir: dir, Args: []string{"status"}, Committer: &gitcli.Signature{Email: "c@example.com"}},
		"angle bracket":  {Dir: dir, Args: []string{"status"}, Author: &gitcli.Signature{Name: "A <x>", Email: "a@example.com"}},
		"before 1970":    {Dir: dir, Args: []string{"status"}, Author: &gitcli.Signature{Name: "A", Email: "a@example.com", When: time.Unix(-1000, 0)}},
		"relative index": {Dir: dir, Args: []string{"version"}, IndexFile: "index"},
	} {
		if _, err := g.Run(t.Context(), cmd); err == nil {
			t.Errorf("%s: Run accepted %+v", name, cmd)
		}
	}
}

func TestFileURL(t *testing.T) {
	gittest.Hermetic(t)
	dir := t.TempDir()
	url := gitcli.FileURL(dir)
	if !strings.HasPrefix(url, "file:///") {
		t.Errorf("FileURL(%q) = %q, want a file:/// URL", dir, url)
	}
	gittest.Run(t, dir, "init", "--quiet", "--bare", "remote.git")
	gittest.Run(t, dir, "ls-remote", gitcli.FileURL(filepath.Join(dir, "remote.git")))
}
