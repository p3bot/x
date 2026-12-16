package gitcli

import (
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// strippedNames are the non-GIT_ variables a git child never inherits,
// upper-cased; every GIT_ variable is stripped too. Proxy names match in
// either case, as curl reads both.
var strippedNames = map[string]bool{
	"SSH_ASKPASS":   true,
	"SSL_CERT_FILE": true,
	"SSL_CERT_DIR":  true,
	"HTTP_PROXY":    true,
	"HTTPS_PROXY":   true,
	"NO_PROXY":      true,
	"ALL_PROXY":     true,
	"LC_ALL":        true,
}

// keptGitVariable reaches git from the process so a test guard applies to
// production runs; gitcli never sets it.
const keptGitVariable = "GIT_NO_LAZY_FETCH"

// strippedEnviron returns environ without the variables gitcli strips.
// Every variable gitcli sets afterwards is in the stripped set, or removed
// where it is set, so no name appears twice.
func strippedEnviron(environ []string) []string {
	kept := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if upper != keptGitVariable && (strings.HasPrefix(upper, "GIT_") || strippedNames[upper]) {
			continue
		}
		kept = append(kept, kv)
	}
	return kept
}

// isolationConfig is gitcli's own config, ahead of the caller's: the default
// attributes and excludes files live outside the global config file, so
// nulling that file alone does not keep them out. The hooks path is nulled
// so no hook in the repository git runs in executes, including one copied
// from git's compiled-in template directory at init. A hook on a remote,
// such as post-receive in a repository pushed to, still runs: that is
// another git's process.
func isolationConfig() []ConfigEntry {
	return []ConfigEntry{
		{Key: "core.attributesFile", Value: os.DevNull},
		{Key: "core.excludesFile", Value: os.DevNull},
		{Key: "core.hooksPath", Value: os.DevNull},
	}
}

// isolatedEnv is the environment of a run: the stripped base, the isolation
// variables, the config entries, the network values, and the identity. The
// system attributes file has its own switch, apart from the system config's.
// LC_ALL=C keeps git's messages in English, over LANG and LANGUAGE.
func (g *Git) isolatedEnv(config []ConfigEntry, author, committer *Signature) []string {
	env := append([]string(nil), g.base...)
	env = append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	)
	env = nullHome(env)
	env = appendConfig(env, config)
	env = g.network.append(env)
	env = author.append(env, "AUTHOR")
	return committer.append(env, "COMMITTER")
}

// nullHome replaces HOME with the null device, where git's HTTP library then
// finds no netrc file; git has no setting that turns that lookup off. HOME is
// set even when env lacks it, because the library otherwise falls back to the
// account's home. ssh finds ~/.ssh without HOME. Windows keeps HOME, as Git
// for Windows' ssh may find its keys through it.
func nullHome(env []string) []string {
	if runtime.GOOS == "windows" {
		return env
	}
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "HOME=") })
	return append(env, "HOME="+os.DevNull)
}

func appendConfig(env []string, entries []ConfigEntry) []string {
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(entries)))
	for i, e := range entries {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+e.Key, "GIT_CONFIG_VALUE_"+n+"="+e.Value)
	}
	return env
}

func (n Network) append(env []string) []string {
	for _, v := range []struct{ name, value string }{
		{"http_proxy", n.HTTPProxy},
		{"https_proxy", n.HTTPSProxy},
		{"all_proxy", n.AllProxy},
		{"no_proxy", n.NoProxy},
	} {
		if v.value != "" {
			env = append(env, v.name+"="+v.value, strings.ToUpper(v.name)+"="+v.value)
		}
	}
	if n.SSLCAInfo != "" {
		env = append(env, "GIT_SSL_CAINFO="+n.SSLCAInfo)
	}
	return env
}

func (s *Signature) append(env []string, role string) []string {
	if s == nil {
		return env
	}
	env = append(env, "GIT_"+role+"_NAME="+s.Name, "GIT_"+role+"_EMAIL="+s.Email)
	if !s.When.IsZero() {
		env = append(env, "GIT_"+role+"_DATE="+gitDate(s.When))
	}
	return env
}

// gitDate formats t in git's raw date format, which keeps the offset. The "@"
// makes git read the seconds as a timestamp whatever their size; without it a
// number below 100000000 is parsed as a calendar date. git takes no negative
// seconds, so Signature.validate refuses a time before the Unix epoch.
func gitDate(t time.Time) string {
	return "@" + strconv.FormatInt(t.Unix(), 10) + " " + t.Format("-0700")
}

// FileURL returns the file:// URL of the absolute path, on every OS.
func FileURL(path string) string {
	p := filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}
