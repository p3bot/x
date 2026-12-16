package gitcli

import (
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseVersion(t *testing.T) {
	tests := []struct {
		out  string
		want Version
		ok   bool
	}{
		{"git version 2.45.1\n", Version{2, 45, 1}, true},
		{"git version 2.39.3 (Apple Git-146)", Version{2, 39, 3}, true},
		{"git version 2.45.1.windows.1", Version{2, 45, 1}, true},
		{"git version 2.31.0.rc1", Version{2, 31, 0}, true},
		{"git version 2.31", Version{2, 31, 0}, true},
		{"git version 3", Version{}, false},
		{"git version x.y", Version{}, false},
		{"git version ", Version{}, false},
		{"hub version 2.31.0", Version{}, false},
	}
	for _, tt := range tests {
		got, ok := parseVersion(tt.out)
		if got != tt.want || ok != tt.ok {
			t.Errorf("parseVersion(%q) = %v, %v; want %v, %v", tt.out, got, ok, tt.want, tt.ok)
		}
	}
}

func TestVersionLess(t *testing.T) {
	tests := []struct {
		v, w Version
		want bool
	}{
		{Version{2, 30, 9}, MinVersion, true},
		{Version{2, 31, 0}, MinVersion, false},
		{Version{1, 99, 0}, MinVersion, true},
		{Version{3, 0, 0}, MinVersion, false},
		{Version{2, 31, 1}, Version{2, 31, 2}, true},
	}
	for _, tt := range tests {
		if got := tt.v.Less(tt.w); got != tt.want {
			t.Errorf("%v.Less(%v) = %v, want %v", tt.v, tt.w, got, tt.want)
		}
	}
}

func TestIsolatedEnv(t *testing.T) {
	g, err := New(Options{
		Env: Env{Environ: []string{
			"PATH=/bin",
			"HOME=/home/u",
			"GIT_DIR=/elsewhere",
			"GIT_CONFIG_PARAMETERS='user.name'='leak'",
			"git_trace=1",
			"HTTPS_PROXY=http://inherited",
			"http_proxy=http://inherited",
			"Ssl_Cert_File=/inherited.pem",
			"SSH_ASKPASS=/bin/askpass",
			"GIT_NO_LAZY_FETCH=1",
			"LC_ALL=de_DE.UTF-8",
		}},
		Network: Network{HTTPSProxy: "http://proxy:3128", NoProxy: "localhost", SSLCAInfo: "/ca.pem"},
		Config:  []ConfigEntry{{Key: "http.extraHeader", Value: "Authorization: Bearer t"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 12, 10, 17, 0, 0, 0, time.FixedZone("AEST", 10*3600))
	got := g.isolatedEnv(g.config,
		&Signature{Name: "A", Email: "a@example.com", When: when},
		&Signature{Name: "C", Email: "c@example.com"},
	)
	want := []string{
		"PATH=/bin",
		"HOME=/home/u",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_0=core.attributesFile",
		"GIT_CONFIG_VALUE_0=" + os.DevNull,
		"GIT_CONFIG_KEY_1=core.excludesFile",
		"GIT_CONFIG_VALUE_1=" + os.DevNull,
		"GIT_CONFIG_KEY_2=core.hooksPath",
		"GIT_CONFIG_VALUE_2=" + os.DevNull,
		"GIT_CONFIG_KEY_3=http.extraHeader",
		"GIT_CONFIG_VALUE_3=Authorization: Bearer t",
		"https_proxy=http://proxy:3128",
		"HTTPS_PROXY=http://proxy:3128",
		"no_proxy=localhost",
		"NO_PROXY=localhost",
		"GIT_SSL_CAINFO=/ca.pem",
		"GIT_AUTHOR_NAME=A",
		"GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_AUTHOR_DATE=@1796886000 +1000",
		"GIT_COMMITTER_NAME=C",
		"GIT_COMMITTER_EMAIL=c@example.com",
	}
	if runtime.GOOS != "windows" {
		// The inherited HOME is replaced after the isolation variables.
		want = slices.DeleteFunc(want, func(kv string) bool { return kv == "HOME=/home/u" })
		want = slices.Insert(want, slices.Index(want, "LC_ALL=C")+1, "HOME="+os.DevNull)
	}
	if !slices.Equal(got, want) {
		t.Errorf("isolatedEnv =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	assertUniqueNames(t, got)
}

func assertUniqueNames(t *testing.T, env []string) {
	t.Helper()
	seen := map[string]bool{}
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if seen[name] {
			t.Errorf("%s appears twice", name)
		}
		seen[name] = true
	}
}

func TestRedact(t *testing.T) {
	entries := []ConfigEntry{
		{Key: "http.extraHeader", Value: "Authorization: Bearer secret"},
		{Key: "HTTP.https://github.com/.EXTRAHEADER", Value: "Authorization: Basic secret"},
		{Key: "http.extraheader", Value: "secret"},
		{Key: "core.excludesFile", Value: "/dev/null"},
		{Key: "http.proxy", Value: "http://u:s3cret@proxy:1"},
		{Key: "url.https://tok@host/.insteadOf", Value: "gh:"},
		{Key: "http.https://u:p@host/.extraHeader", Value: "Authorization: Basic secret"},
	}
	got := redact(entries)
	want := []ConfigEntry{
		{Key: "http.extraHeader", Value: "Authorization: " + Redacted},
		{Key: "HTTP.https://github.com/.EXTRAHEADER", Value: "Authorization: " + Redacted},
		{Key: "http.extraheader", Value: Redacted},
		{Key: "core.excludesFile", Value: "/dev/null"},
		{Key: "http.proxy", Value: "http://u:" + Redacted + "@proxy:1"},
		{Key: "url.https://" + Redacted + "@host/.insteadOf", Value: "gh:"},
		{Key: "http.https://u:" + Redacted + "@host/.extraHeader", Value: "Authorization: " + Redacted},
	}
	if !slices.Equal(got, want) {
		t.Errorf("redact = %v, want %v", got, want)
	}
	if entries[0].Value != "Authorization: Bearer secret" {
		t.Error("redact changed its input")
	}
}

func TestRedactURLs(t *testing.T) {
	for in, want := range map[string]string{
		"https://ghs_xxx@host/repo":       "https://REDACTED@host/repo",
		"http://u:p@ss:w@proxy:1":         "http://u:REDACTED@proxy:1",
		"--repo=https://u:p@host":         "--repo=https://u:REDACTED@host",
		"https://a@h1/x https://b:c@h2/y": "https://REDACTED@h1/x https://b:REDACTED@h2/y",
		"https://host/path@ref":           "https://host/path@ref",
		"https://host?q=a@b":              "https://host?q=a@b",
		"https://host#a@b":                "https://host#a@b",
		"someone@example.com":             "someone@example.com",
		"git@host:org/repo.git":           "git@host:org/repo.git",
		"file:///tmp/a@b":                 "file:///tmp/a@b",
		"":                                "",
	} {
		if got := redactURLs(in); got != want {
			t.Errorf("redactURLs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNewRejectsUndeliverableConfig(t *testing.T) {
	for _, e := range []ConfigEntry{
		{Key: "nosection", Value: "v"},
		{Key: "a.b\nc", Value: "v"},
		{Key: "a.b", Value: "v\x00"},
	} {
		if _, err := New(Options{Config: []ConfigEntry{e}}); err == nil {
			t.Errorf("New with %q accepted it", e)
		}
	}
}

func TestLimitedBuffer(t *testing.T) {
	tests := []struct {
		name   string
		limit  int
		writes []string
		want   string
	}{
		{"under the limit", 8, []string{"abc", "de"}, "abcde"},
		{"cut between characters", 4, []string{"abcdef"}, "abcd"},
		{"cut inside a two-byte character", 4, []string{"abcé"}, "abc"},
		{"cut inside a four-byte character", 5, []string{"ab😀"}, "ab"},
		{"character split across writes", 4, []string{"abc", "é!"}, "abc"},
		{"whole character at the limit", 5, []string{"abcé!"}, "abcé"},
		{"git's own invalid byte untruncated", 8, []string{"ab\xc3"}, "ab\xc3"},
	}
	for _, tt := range tests {
		b := limitedBuffer{limit: tt.limit}
		for _, w := range tt.writes {
			if n, err := b.Write([]byte(w)); n != len(w) || err != nil {
				t.Fatalf("%s: Write(%q) = %d, %v; want every byte accepted", tt.name, w, n, err)
			}
		}
		if got := b.String(); got != tt.want {
			t.Errorf("%s: String() = %q, want %q", tt.name, got, tt.want)
		}
	}
}
