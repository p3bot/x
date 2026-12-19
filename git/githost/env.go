package githost

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
)

const (
	// helperTimeout bounds a credential helper such as gh.
	helperTimeout = 10 * time.Second
	// helperWaitDelay bounds the wait for a helper's children to release its
	// output after the helper exits or is killed.
	helperWaitDelay = 2 * time.Second
)

// Env is the process state a driver reads: the environment, the lookup of
// git, the file reads of a CA bundle, and the credential helpers. The zero
// Env is hermetic: no token, no proxy, no CA bundle, no git, and no helper
// ever runs. ProcessEnv returns the running process's.
//
// One Env produces both the HTTP client and the git environment of a
// driver, so API calls and git take one network path.
type Env struct {
	// Environ is the environment, as os.Environ returns it.
	Environ []string
	// LookPath finds the git binary, as exec.LookPath does. Nil finds
	// nothing.
	LookPath func(file string) (string, error)
	// ReadFile reads the CA bundle SSL_CERT_FILE names. Nil reads nothing.
	ReadFile func(name string) ([]byte, error)
	// Output runs a credential helper and returns its standard output. Nil
	// runs no helper. A helper that ran out of time returns an error matching
	// context.DeadlineExceeded.
	Output func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ProcessEnv returns the Env of the running process. It reads and runs
// nothing until a method asks.
func ProcessEnv() Env {
	return Env{
		Environ:  os.Environ(),
		LookPath: exec.LookPath,
		ReadFile: os.ReadFile,
		Output: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return runHelper(ctx, helperTimeout, helperWaitDelay, name, args...)
		},
	}
}

// runHelper runs a credential helper for at most timeout, then waits at most
// waitDelay more for its output.
func runHelper(ctx context.Context, timeout, waitDelay time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = waitDelay
	out, err := cmd.Output()
	switch {
	// ErrWaitDelay means the helper exited 0 and a child of it still held its
	// output. It succeeded, even when ctx ended during that wait, so this is
	// decided before ctx is.
	case err == nil || errors.Is(err, exec.ErrWaitDelay):
		return out, nil
	case ctx.Err() != nil:
		return nil, fmt.Errorf("%s: %w", name, ctx.Err())
	}
	return out, err
}

// getenv returns the last value of name in e.Environ, as a process sees it.
// Windows names are case-insensitive.
func (e Env) getenv(name string) string {
	var value string
	for _, kv := range e.Environ {
		k, v, ok := strings.Cut(kv, "=")
		if ok && (k == name || runtime.GOOS == "windows" && strings.EqualFold(k, name)) {
			value = v
		}
	}
	return value
}

// getenvAny returns the first non-empty value among names.
func (e Env) getenvAny(names ...string) string {
	for _, n := range names {
		if v := e.getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// GitHubToken returns the GitHub token: GITHUB_TOKEN, else the token gh holds
// for github.com. The host is named, as gh's default may be another, whose
// token must not be sent to github.com. No token is UNAUTHENTICATED, a helper that ran out of time
// is UPSTREAM_ERROR, and a token that is not a single printable word is
// CONFIG_INVALID. It reaches no host.
func (e Env) GitHubToken(ctx context.Context) (string, error) {
	return e.token(ctx, "GITHUB_TOKEN", "gh", []string{"auth", "token", "--hostname", "github.com"},
		"Set GITHUB_TOKEN, or run gh auth login --hostname github.com")
}

// GitLabToken returns the GitLab token: GITLAB_TOKEN, else the token glab
// holds for gitlab.com. Its errors are GitHubToken's.
func (e Env) GitLabToken(ctx context.Context) (string, error) {
	return e.token(ctx, "GITLAB_TOKEN", "glab", []string{"config", "get", "token", "--host", "gitlab.com"},
		"Set GITLAB_TOKEN, or run glab auth login")
}

func (e Env) token(ctx context.Context, name, helper string, args []string, fix string) (string, error) {
	token := strings.TrimSpace(e.getenv(name))
	if token == "" && e.Output != nil {
		// A helper that is missing, not logged in, or failing holds no token.
		// One that ran out of time may hold one.
		out, err := e.Output(ctx, helper, args...)
		switch {
		case err == nil:
			token = strings.TrimSpace(string(out))
		case ctx.Err() != nil:
			return "", fmt.Errorf("githost: %s: %w", helper, context.Cause(ctx))
		case errors.Is(err, context.DeadlineExceeded):
			return "", fault.CodeUpstreamError.New(
				fmt.Sprintf("%s did not answer within %s", helper, helperTimeout),
				"Set "+name+", or run "+helper+" by hand to see what it waits for",
			).WithCause(err)
		}
	}
	if token == "" {
		return "", fault.CodeUnauthenticated.New("no "+name+" is set and no "+helper+" login holds a token", fix)
	}
	if strings.IndexFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", fault.CodeConfigInvalid.New("the token is not a single word without whitespace or control characters",
			"Check "+name+" or the "+helper+" login")
	}
	return token, nil
}

// GitEnv returns the environment the git runs of a driver start from.
func (e Env) GitEnv() gitcli.Env {
	return gitcli.Env{Environ: e.Environ, LookPath: e.LookPath}
}

// GitNetwork returns the network values git runs with: HTTPS_PROXY,
// NO_PROXY, and SSL_CERT_FILE as the CA bundle.
func (e Env) GitNetwork() gitcli.Network {
	return gitcli.Network{
		HTTPSProxy: e.getenvAny("HTTPS_PROXY", "https_proxy"),
		NoProxy:    e.getenvAny("NO_PROXY", "no_proxy"),
		SSLCAInfo:  e.getenv("SSL_CERT_FILE"),
	}
}

// HTTPClient returns an HTTP client on the same network path as git: the
// HTTPS_PROXY proxy unless NO_PROXY or a loopback address bypasses it, and,
// when SSL_CERT_FILE is set, that bundle alone as its root certificates, on
// every OS, as git takes it as GIT_SSL_CAINFO. The client has no overall
// timeout; callers bound each request with a context.
func (e Env) HTTPClient() (*http.Client, error) {
	n := e.GitNetwork()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if n.HTTPSProxy != "" {
		proxy, err := parseProxy(n.HTTPSProxy)
		if err != nil {
			return nil, err
		}
		bypass := parseNoProxy(n.NoProxy)
		transport.Proxy = func(r *http.Request) (*url.URL, error) {
			if !bypass.proxies(r.URL) {
				return nil, nil
			}
			return proxy, nil
		}
	} else {
		transport.Proxy = nil
	}
	if n.SSLCAInfo != "" {
		if e.ReadFile == nil {
			return nil, fault.CodeConfigInvalid.New("SSL_CERT_FILE is set but the environment cannot read files", "Unset SSL_CERT_FILE")
		}
		pem, err := e.ReadFile(n.SSLCAInfo)
		if err != nil {
			return nil, fault.CodeConfigInvalid.New("cannot read SSL_CERT_FILE "+n.SSLCAInfo, "Fix or unset SSL_CERT_FILE").WithCause(err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fault.CodeConfigInvalid.New("SSL_CERT_FILE "+n.SSLCAInfo+" holds no PEM certificate", "Fix or unset SSL_CERT_FILE")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: transport}, nil
}

// ProxyFor returns the proxy that a driver's HTTP client and git use for a
// request to target, as HTTPS_PROXY names it, or "" for none. An HTTPS_PROXY
// that does not parse is CONFIG_INVALID, as HTTPClient finds it.
func (e Env) ProxyFor(target *url.URL) (string, error) {
	n := e.GitNetwork()
	if n.HTTPSProxy == "" || !parseNoProxy(n.NoProxy).proxies(target) {
		return "", nil
	}
	if _, err := parseProxy(n.HTTPSProxy); err != nil {
		return "", err
	}
	return n.HTTPSProxy, nil
}

func parseProxy(raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil, fault.CodeConfigInvalid.New("HTTPS_PROXY is not a proxy URL", "Fix or unset HTTPS_PROXY")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	}
	return nil, fault.CodeConfigInvalid.New("HTTPS_PROXY has the unsupported scheme "+u.Scheme, "Use an http, https, or socks5 proxy")
}

// noProxy is a parsed NO_PROXY list.
type noProxy struct {
	all      bool
	names    []string // lower case, no leading or trailing dot
	addrs    []netip.Addr
	prefixes []netip.Prefix
}

// blanks are the characters that end or pad a NO_PROXY entry.
const blanks = " \t"

// parseNoProxy reads NO_PROXY as curl, which git uses, reads it, so that the
// API client and git bypass the proxy for the same hosts:
//
//   - a list that is exactly "*" matches every host; "*" has no meaning
//     inside a longer list, and "*.name" matches nothing
//   - entries are separated by commas and padded by blanks; an entry that
//     still holds a blank is cut there, and every later entry is ignored
//   - a host name matches itself and its subdomains; one leading and one
//     trailing dot of the entry, and one trailing dot of the host, are ignored
//   - an IP address or CIDR range matches only a host that is an IP address,
//     and is written without brackets or a trailing dot
//   - an entry with a port matches nothing
//
// The one difference from curl is that a loopback host always bypasses the
// proxy, listed or not.
func parseNoProxy(list string) noProxy {
	if list == "*" {
		return noProxy{all: true}
	}
	var np noProxy
	for raw := range strings.SplitSeq(list, ",") {
		entry := strings.ToLower(strings.Trim(raw, blanks))
		end := strings.IndexAny(entry, blanks)
		if end >= 0 {
			entry = entry[:end]
		}
		if p, err := netip.ParsePrefix(entry); err == nil {
			np.prefixes = append(np.prefixes, p)
		} else if a, err := netip.ParseAddr(entry); err == nil {
			np.addrs = append(np.addrs, a)
		} else if name := strings.TrimSuffix(strings.TrimPrefix(entry, "."), "."); name != "" {
			np.names = append(np.names, name)
		}
		if end >= 0 {
			break
		}
	}
	return np
}

// proxies reports whether a request to u goes through HTTPS_PROXY: one over
// https to a host that does not bypass it.
func (np noProxy) proxies(u *url.URL) bool {
	return u.Scheme == "https" && !np.matches(u.Hostname())
}

// matches reports whether a request to host bypasses the proxy.
func (np noProxy) matches(host string) bool {
	host = strings.ToLower(host)
	addr, err := netip.ParseAddr(host)
	isAddr := err == nil
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || addr.IsLoopback() || np.all {
		return true
	}
	if isAddr {
		return slices.Contains(np.addrs, addr) ||
			slices.ContainsFunc(np.prefixes, func(p netip.Prefix) bool { return p.Contains(addr) })
	}
	host = strings.TrimSuffix(host, ".")
	return slices.ContainsFunc(np.names, func(name string) bool {
		return host == name || strings.HasSuffix(host, "."+name)
	})
}
