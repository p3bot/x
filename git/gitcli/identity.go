package gitcli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Identity is a commit name and email. An empty field is not configured.
type Identity struct {
	Name  string
	Email string
}

// GlobalIdentity reads user.name and user.email from the user's global git
// config, following includes. It is the one run that reads the user's own
// config: what git reads outside any repository, with the system config off,
// which is the XDG file and then ~/.gitconfig, or only the file an inherited
// GIT_CONFIG_GLOBAL names. --global is not passed, as it reads just one of
// the two files. GIT_DIR names the null device, which git reads as no
// repository, so neither a repository's config nor an includeIf condition on
// one applies wherever the process is.
func (g *Git) GlobalIdentity(ctx context.Context) (Identity, error) {
	if _, err := g.CheckVersion(ctx); err != nil {
		return Identity{}, err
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
	var id Identity
	for _, field := range []struct {
		key string
		dst *string
	}{{"user.name", &id.Name}, {"user.email", &id.Email}} {
		out, err := g.exec(ctx, invocation{dir: dir, args: []string{"config", "--includes", "--get", field.key}, env: env})
		if exit, ok := errors.AsType[*ExitError](err); ok && exit.ExitCode == 1 && exit.Stderr == "" {
			continue // the key is not set
		}
		if err != nil {
			return Identity{}, err
		}
		*field.dst = strings.TrimSpace(string(out))
	}
	return id, nil
}

// inheritedConfigGlobal returns the last GIT_CONFIG_GLOBAL entry of environ,
// as git would read it, or "". Windows names are case-insensitive.
func inheritedConfigGlobal(environ []string) string {
	var found string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if name == "GIT_CONFIG_GLOBAL" || runtime.GOOS == "windows" && strings.EqualFold(name, "GIT_CONFIG_GLOBAL") {
			found = kv
		}
	}
	return found
}
