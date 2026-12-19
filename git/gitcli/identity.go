package gitcli

import (
	"context"
	"runtime"
	"strings"
)

// Identity is a commit name and email. An empty field is not configured.
type Identity struct {
	Name  string
	Email string
}

// GlobalIdentity reads user.name and user.email from the user's global git
// config, following includes, as globalRun reads it.
func (g *Git) GlobalIdentity(ctx context.Context) (Identity, error) {
	run, err := g.globalRun(ctx)
	if err != nil {
		return Identity{}, err
	}
	var id Identity
	for _, field := range []struct {
		key string
		dst *string
	}{{"user.name", &id.Name}, {"user.email", &id.Email}} {
		out, found, err := run("--get", field.key)
		if err != nil {
			return Identity{}, err
		}
		if found {
			*field.dst = strings.TrimSpace(string(out))
		}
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
