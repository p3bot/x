package githost_test

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/git/githost"
)

// forbiddenHelper fails the test when a credential helper runs.
func forbiddenHelper(t *testing.T) func(context.Context, string, ...string) ([]byte, error) {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Errorf("ran helper %s %v", name, args)
		return nil, errors.New("not allowed")
	}
}

func TestEnvZeroValueIsHermetic(t *testing.T) {
	var env githost.Env
	for name, token := range map[string]func(context.Context) (string, error){"GitHub": env.GitHubToken, "GitLab": env.GitLabToken} {
		if got, err := token(t.Context()); got != "" || codeOf(err) != "UNAUTHENTICATED" {
			t.Errorf("%s token = %q, %v; want UNAUTHENTICATED", name, got, err)
		}
	}
	client, err := env.HTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	if proxy := client.Transport.(*http.Transport).Proxy; proxy != nil {
		t.Error("the zero Env's client has a proxy")
	}
	if n := env.GitNetwork(); n.HTTPSProxy != "" || n.NoProxy != "" || n.SSLCAInfo != "" {
		t.Errorf("network = %+v, want none", n)
	}
	if ge := env.GitEnv(); ge.LookPath != nil || len(ge.Environ) != 0 {
		t.Errorf("the zero Env's git environment = %+v, want none", ge)
	}
}

func TestEnvTokenSources(t *testing.T) {
	helper := func(out string, err error) func(context.Context, string, ...string) ([]byte, error) {
		return func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "gh" || strings.Join(args, " ") != "auth token --hostname github.com" {
				t.Errorf("ran %s %v", name, args)
			}
			return []byte(out), err
		}
	}
	cases := []struct {
		name string
		env  githost.Env
		want string
		code string
	}{
		{"variable", githost.Env{Environ: []string{"GITHUB_TOKEN=abc"}, Output: forbiddenHelper(t)}, "abc", ""},
		{"the last variable wins", githost.Env{Environ: []string{"GITHUB_TOKEN=old", "GITHUB_TOKEN=new"}}, "new", ""},
		{"helper", githost.Env{Output: helper("from-gh\n", nil)}, "from-gh", ""},
		{"empty variable falls back", githost.Env{Environ: []string{"GITHUB_TOKEN="}, Output: helper("from-gh\n", nil)}, "from-gh", ""},
		{"helper fails", githost.Env{Output: helper("", errors.New("not logged in"))}, "", "UNAUTHENTICATED"},
		{"helper runs out of time", githost.Env{Output: helper("", fmt.Errorf("gh: %w", context.DeadlineExceeded))}, "", "UPSTREAM_ERROR"},
		{"helper prints nothing", githost.Env{Output: helper("\n", nil)}, "", "UNAUTHENTICATED"},
		{"token with a space", githost.Env{Environ: []string{"GITHUB_TOKEN=a b"}}, "", "CONFIG_INVALID"},
		{"token with a newline from the helper", githost.Env{Output: helper("a\nb\n", nil)}, "", "CONFIG_INVALID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.env.GitHubToken(t.Context())
			if got != tc.want || codeOf(err) != tc.code {
				t.Errorf("token = %q, %v; want %q, code %q", got, err, tc.want, tc.code)
			}
		})
	}
	t.Run("GitLab", func(t *testing.T) {
		env := githost.Env{Environ: []string{"GITLAB_TOKEN=glpat"}, Output: forbiddenHelper(t)}
		if got, err := env.GitLabToken(t.Context()); got != "glpat" || err != nil {
			t.Errorf("token = %q, %v", got, err)
		}
		env = githost.Env{Output: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "glab" || strings.Join(args, " ") != "config get token --host gitlab.com" {
				t.Errorf("ran %s %v", name, args)
			}
			return []byte("from-glab\n"), nil
		}}
		if got, err := env.GitLabToken(t.Context()); got != "from-glab" || err != nil {
			t.Errorf("token = %q, %v", got, err)
		}
	})
	t.Run("a cancelled context stops the helper wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		env := githost.Env{Output: func(ctx context.Context, _ string, _ ...string) ([]byte, error) { return nil, ctx.Err() }}
		if _, err := env.GitHubToken(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want the context's", err)
		}
	})
}

func TestRunHelper(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("no sh: %v", err)
	}
	const timeout, waitDelay = 2 * time.Second, time.Second
	for name, tc := range map[string]struct {
		script, want   string
		fails, expires bool
	}{
		"hangs":                              {script: "exec sleep 10", fails: true, expires: true},
		"exits non-zero":                     {script: "exit 1", fails: true},
		"succeeds with a child left running": {script: "sleep 10 & echo tok", want: "tok\n"},
		"succeeds as the time runs out":      {script: "sleep 1.5; sleep 10 & echo tok", want: "tok\n"},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			out, err := githost.RunHelper(t.Context(), timeout, waitDelay, sh, "-c", tc.script)
			if (err != nil) != tc.fails || errors.Is(err, context.DeadlineExceeded) != tc.expires || string(out) != tc.want {
				t.Errorf("run = %q, %v; want %q, fails %t, expires %t", out, err, tc.want, tc.fails, tc.expires)
			}
			if took := time.Since(start); took > 8*time.Second {
				t.Errorf("took %s, past the timeout and the wait delay", took)
			}
		})
	}
}

func TestProcessEnvReadsNothingUntilAsked(t *testing.T) {
	env := githost.ProcessEnv()
	if env.Environ == nil || env.LookPath == nil || env.ReadFile == nil || env.Output == nil {
		t.Errorf("ProcessEnv = %+v, want every field set", env)
	}
}

func TestEnvProxyAndNoProxy(t *testing.T) {
	mk := func(environ ...string) func(string) string {
		client, err := githost.Env{Environ: environ}.HTTPClient()
		if err != nil {
			t.Fatal(err)
		}
		proxy := client.Transport.(*http.Transport).Proxy
		return func(target string) string {
			u, err := url.Parse(target)
			if err != nil {
				t.Fatal(err)
			}
			if proxy == nil {
				return ""
			}
			p, err := proxy(&http.Request{URL: u})
			if err != nil {
				t.Fatal(err)
			}
			if p == nil {
				return ""
			}
			return p.String()
		}
	}
	const proxy = "http://proxy.example:3128"
	environ := []string{"HTTPS_PROXY=" + proxy, "NO_PROXY=skip.example, .sub.example,10.0.0.0/8,db.example:5432"}
	via := mk(environ...)
	for target, want := range map[string]string{
		"https://api.github.com/x":   proxy,
		"http://api.github.com/x":    "",
		"https://skip.example/":      "",
		"https://deep.skip.example/": "",
		"https://a.sub.example/":     "",
		"https://sub.example/":       "",
		"https://10.1.2.3/":          "",
		"https://11.1.2.3/":          proxy,
		"https://db.example:5432/":   proxy,
		"https://db.example:443/":    proxy,
		"https://localhost/":         "",
		"https://127.0.0.1:8443/":    "",
		"https://notskip.example/":   proxy,
		"https://SKIP.example/":      "",
	} {
		if got := via(target); got != want {
			t.Errorf("proxy for %s = %q, want %q", target, got, want)
		}
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := (githost.Env{Environ: environ}).ProxyFor(u); err != nil || got != want {
			t.Errorf("ProxyFor(%s) = %q, %v; want %q", target, got, err, want)
		}
	}
	// The rules of curl, which git reads NO_PROXY with.
	for _, tc := range []struct {
		noProxy, host string
		direct        bool
	}{
		{"*", "x.example", true},
		{" * ", "x.example", false},
		{"a.example,*", "x.example", false},
		{"*,a.example", "x.example", false},
		{"*.sub.example", "a.sub.example", false},
		{".sub.example", "sub.example", true},
		{".sub.example", "a.sub.example", true},
		{"..sub.example", "a.sub.example", false},
		{"sub.example.", "sub.example", true},
		{"sub.example", "sub.example.", true},
		{"sub.example..", "sub.example", false},
		{"sub.example:443", "sub.example", false},
		{"sub.example:443", "sub.example:443", false},
		{"db.example:5432", "db.example:5432", false},
		{"  sub.example\t", "sub.example", true},
		{"sub.example a.example", "sub.example", true},
		{"sub.example a.example", "a.example", false},
		{"sub.example x,c.example", "c.example", false},
		{"x.example y,c.example", "c.example", false},
		{"sub.example , c.example", "c.example", true},
		{"sub.example, ,c.example", "c.example", true},
		{"192.0.2.5", "192.0.2.5", true},
		{"192.0.2.5.", "192.0.2.5", false},
		{"2.5", "192.0.2.5", false},
		{"192.0.2.0/24", "192.0.2.5", true},
		{"192.0.2.0/24.", "192.0.2.5", false},
		{"2001:db8::1", "[2001:db8::1]", true},
		{"[2001:db8::1]", "[2001:db8::1]", false},
		{"2001:db8::/32", "[2001:db8::1]", true},
	} {
		want := proxy
		if tc.direct {
			want = ""
		}
		if got := mk("HTTPS_PROXY="+proxy, "NO_PROXY="+tc.noProxy)("https://" + tc.host + "/"); got != want {
			t.Errorf("NO_PROXY=%q: proxy for %s = %q, want %q", tc.noProxy, tc.host, got, want)
		}
	}
	if got := mk("https_proxy=proxy.example:3128")("https://api.github.com/"); got != "http://proxy.example:3128" {
		t.Errorf("a lower-case variable with no scheme = %q", got)
	}
	if got := mk("HTTP_PROXY=" + proxy)("https://api.github.com/"); got != "" {
		t.Errorf("HTTP_PROXY proxied an https request: %q", got)
	}
	ftp := githost.Env{Environ: []string{"HTTPS_PROXY=ftp://x"}}
	if _, err := ftp.HTTPClient(); codeOf(err) != "CONFIG_INVALID" {
		t.Errorf("an ftp proxy = %v, want CONFIG_INVALID", err)
	}
	if _, err := ftp.ProxyFor(&url.URL{Scheme: "https", Host: "api.github.com"}); codeOf(err) != "CONFIG_INVALID" {
		t.Errorf("ProxyFor with an ftp proxy = %v, want CONFIG_INVALID", err)
	}
	if got, err := (githost.Env{}).ProxyFor(&url.URL{Scheme: "https", Host: "api.github.com"}); err != nil || got != "" {
		t.Errorf("hermetic ProxyFor = %q, %v; want none", got, err)
	}
	n := githost.Env{Environ: []string{"HTTPS_PROXY=" + proxy, "NO_PROXY=a.example", "SSL_CERT_FILE=/ca.pem"}}.GitNetwork()
	if n.HTTPSProxy != proxy || n.NoProxy != "a.example" || n.SSLCAInfo != "/ca.pem" {
		t.Errorf("git network = %+v", n)
	}
}

func TestEnvSSLCertFileIsTheOnlyRootPool(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	t.Cleanup(srv.Close)
	bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	get := func(env githost.Env) error {
		client, err := env.HTTPClient()
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	if err := get(githost.Env{}); err == nil {
		t.Fatal("a client with the system roots trusted the test server")
	} else if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Fatalf("error = %v, want an unknown authority", err)
	}
	read := func(name string) ([]byte, error) {
		if name != "/ca.pem" {
			t.Errorf("read %s", name)
		}
		return bundle, nil
	}
	if err := get(githost.Env{Environ: []string{"SSL_CERT_FILE=/ca.pem"}, ReadFile: read}); err != nil {
		t.Errorf("a client with the bundle: %v", err)
	}
	for name, env := range map[string]githost.Env{
		"unreadable":      {Environ: []string{"SSL_CERT_FILE=/ca.pem"}, ReadFile: func(string) ([]byte, error) { return nil, errors.New("denied") }},
		"no certificate":  {Environ: []string{"SSL_CERT_FILE=/ca.pem"}, ReadFile: func(string) ([]byte, error) { return []byte("junk"), nil }},
		"no file reading": {Environ: []string{"SSL_CERT_FILE=/ca.pem"}},
	} {
		if _, err := env.HTTPClient(); codeOf(err) != "CONFIG_INVALID" {
			t.Errorf("%s: error = %v, want CONFIG_INVALID", name, err)
		}
	}
}

func TestEnvGitEnvLooksUpGit(t *testing.T) {
	env := githost.Env{Environ: []string{"A=b"}, LookPath: exec.LookPath}.GitEnv()
	if len(env.Environ) != 1 || env.LookPath == nil {
		t.Errorf("git env = %+v", env)
	}
}
