package gitcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// globalRun returns a run of git config that reads the user's own global
// config, following includes: what git reads outside any repository, with
// the system config off, which is the XDG file and then ~/.gitconfig, or only
// the file an inherited GIT_CONFIG_GLOBAL names. --global is not passed, as it
// reads just one of the two files. GIT_DIR names the null device, which git
// reads as no repository, so neither a repository's config nor an includeIf
// condition on one applies wherever the process is. found is false when no key
// matched.
func (g *Git) globalRun(ctx context.Context) (func(args ...string) (out []byte, found bool, err error), error) {
	if _, err := g.CheckVersion(ctx); err != nil {
		return nil, err
	}
	// Without --global git also reads config from the environment. g.base
	// holds none, and g.config must never be added to this run.
	env := append([]string(nil), g.base...)
	if g.configGlobal != "" {
		env = append(env, g.configGlobal)
	}
	env = append(env, "GIT_DIR="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	// git reads its working directory first; the binary's own always exists.
	dir := filepath.Dir(g.path)
	return func(args ...string) ([]byte, bool, error) {
		out, err := g.exec(ctx, invocation{dir: dir, args: append([]string{"config", "--includes"}, args...), env: env})
		if exit, ok := errors.AsType[*ExitError](err); ok && exit.ExitCode == 1 && exit.Stderr == "" {
			return nil, false, nil
		}
		return out, err == nil, err
	}, nil
}

// GlobalHTTPSettings returns the proxy and CA settings that the user's global
// git config applies to a request to target, read as GlobalIdentity reads that
// config, and matched to target by git's own rules for http.<url>.* keys. It
// returns http.proxy, http.sslcainfo, http.sslcapath, and http.proxysslcainfo,
// each as git prints it: lower case, with no <url> part. A run ignores them, so
// a caller can tell the user what to set instead. A key set empty is returned
// with an empty value; a proxy value can hold a password.
func (g *Git) GlobalHTTPSettings(ctx context.Context, target string) ([]ConfigEntry, error) {
	run, err := g.globalRun(ctx)
	if err != nil {
		return nil, err
	}
	out, found, err := run("--null", "--get-urlmatch", "http", target)
	if err != nil || !found {
		return nil, err
	}
	var entries []ConfigEntry
	for item := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		key, value, _ := strings.Cut(item, "\n")
		if key == "" {
			return nil, fmt.Errorf("gitcli: git config printed %q", item)
		}
		switch key {
		case "http.proxy", "http.sslcainfo", "http.sslcapath", "http.proxysslcainfo":
			entries = append(entries, ConfigEntry{Key: key, Value: value})
		}
	}
	return entries, nil
}
