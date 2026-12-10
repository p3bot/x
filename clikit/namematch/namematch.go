// Package namematch matches a fragment against named candidates,
// case-insensitively, in three tiers: exact, then prefix, then substring.
//
// A candidate carries several match keys, such as a full path and its last
// segment. The package knows nothing of where candidates come from, how a
// caller ranks them, or what an ambiguous match means.
package namematch

import "strings"

// Matches holds the candidates that matched a fragment, grouped by the best
// tier any of their keys reached. Each candidate appears at most once, and
// candidates within a tier keep their input order.
type Matches[T any] struct {
	Exact     []T
	Prefix    []T
	Substring []T
}

// Best returns the first non-empty tier, or nil when nothing matched.
func (m Matches[T]) Best() []T {
	switch {
	case len(m.Exact) > 0:
		return m.Exact
	case len(m.Prefix) > 0:
		return m.Prefix
	default:
		return m.Substring
	}
}

// Match matches fragment against each candidate's keys and returns the
// candidates by tier. A key matches exactly when it equals the fragment, by
// prefix when it starts with it, and by substring when it contains it, all
// compared after lower-casing both, so a "/" in a key is an ordinary
// character. An empty fragment matches every candidate by prefix, and exactly
// any candidate with an empty key.
func Match[T any](fragment string, candidates []T, keys func(T) []string) Matches[T] {
	f := strings.ToLower(fragment)
	var m Matches[T]
	for _, c := range candidates {
		switch best(f, keys(c)) {
		case tierExact:
			m.Exact = append(m.Exact, c)
		case tierPrefix:
			m.Prefix = append(m.Prefix, c)
		case tierSubstring:
			m.Substring = append(m.Substring, c)
		case tierNone:
		}
	}
	return m
}

type tier int

const (
	tierNone tier = iota
	tierSubstring
	tierPrefix
	tierExact
)

// best returns the best tier any key reaches for the lower-cased fragment f.
func best(f string, keys []string) tier {
	t := tierNone
	for _, k := range keys {
		k = strings.ToLower(k)
		switch {
		case k == f:
			return tierExact
		case strings.HasPrefix(k, f):
			t = max(t, tierPrefix)
		case strings.Contains(k, f):
			t = max(t, tierSubstring)
		}
	}
	return t
}
