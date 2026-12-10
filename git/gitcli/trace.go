package gitcli

import (
	"strings"
	"time"
)

// Event is one git invocation, as a trace hook receives it. Redaction covers
// http.extraHeader values, and the userinfo of any URL in an argument or in a
// config key or value: the password after a username, else the whole
// userinfo. A secret anywhere else is still visible. The commit identity is
// left out.
type Event struct {
	// Args are git's arguments, redacted.
	Args []string
	// Dir is the working directory; "" is the process's own.
	Dir string
	// Config is every config entry git received, redacted.
	Config   []ConfigEntry
	Start    time.Time
	Duration time.Duration
	// ExitCode is git's exit status, or -1 when git did not run to an exit,
	// such as when it could not start or was killed.
	ExitCode int
}

// Redacted replaces a redacted value, the part after a header's colon, or
// the secret part of a URL's userinfo.
const Redacted = "REDACTED"

func (g *Git) emit(e Event) {
	if g.trace != nil {
		g.trace(e)
	}
}

// redact returns a copy of entries with every credential replaced.
func redact(entries []ConfigEntry) []ConfigEntry {
	if entries == nil {
		return nil
	}
	out := make([]ConfigEntry, len(entries))
	for i, e := range entries {
		// Read the original key: redacting it comes after.
		if isCredentialKey(e.Key) {
			e.Value = redactHeader(e.Value)
		}
		e.Key, e.Value = redactURLs(e.Key), redactURLs(e.Value)
		out[i] = e
	}
	return out
}

// redactArgs returns a copy of args with the userinfo of every URL redacted.
func redactArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = redactURLs(a)
	}
	return out
}

// redactURLs redacts the userinfo of every URL in s, found by "://" so an
// email address or an scp-style git@host path stays. The authority ends at
// the first "/", "?", or "#", and the userinfo at its last "@", so an
// unencoded "@" in a password is covered.
func redactURLs(s string) string {
	var b strings.Builder
	for {
		before, rest, found := strings.Cut(s, "://")
		b.WriteString(before)
		if !found {
			return b.String()
		}
		b.WriteString("://")
		authority := rest
		if end := strings.IndexAny(rest, "/?#"); end >= 0 {
			authority = rest[:end]
		}
		if at := strings.LastIndexByte(authority, '@'); at > 0 {
			if user, _, ok := strings.Cut(rest[:at], ":"); ok {
				b.WriteString(user + ":")
			}
			b.WriteString(Redacted)
			rest = rest[at:]
		}
		s = rest
	}
}

// isCredentialKey reports whether key is http.extraHeader, with or without
// a URL subsection. Section and variable names are case-insensitive.
func isCredentialKey(key string) bool {
	lower := strings.ToLower(key)
	return strings.HasPrefix(lower, "http.") && strings.HasSuffix(lower, ".extraheader")
}

// redactHeader keeps a header's name, so a trace still shows which header
// was sent.
func redactHeader(value string) string {
	if name, _, ok := strings.Cut(value, ":"); ok {
		return name + ": " + Redacted
	}
	return Redacted
}
