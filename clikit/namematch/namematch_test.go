package namematch_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/namematch"
)

type doc struct {
	path string
}

// docKeys mirrors docstore's keys: the full path and its last segment.
func docKeys(d doc) []string {
	return []string{d.path, d.path[strings.LastIndexByte(d.path, '/')+1:]}
}

func paths(ds []doc) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.path)
	}
	return out
}

func TestMatchTiers(t *testing.T) {
	candidates := []doc{
		{"roles/golang"},
		{"golang"},
		{"roles/golang-assistant"},
		{"tasks/review/go"},
		{"notes/mongo"},
		{"GoLang/Extra"},
		{"python"},
	}
	tests := []struct {
		name      string
		fragment  string
		exact     []string
		prefix    []string
		substring []string
	}{
		{
			name:      "last segment equal is exact, full path prefix is prefix",
			fragment:  "golang",
			exact:     []string{"roles/golang", "golang"},
			prefix:    []string{"roles/golang-assistant", "GoLang/Extra"},
			substring: nil,
		},
		{
			name:      "case is ignored on fragment and keys",
			fragment:  "GO",
			exact:     []string{"tasks/review/go"},
			prefix:    []string{"roles/golang", "golang", "roles/golang-assistant", "GoLang/Extra"},
			substring: []string{"notes/mongo"},
		},
		{
			name:     "full path exact",
			fragment: "Roles/Golang",
			exact:    []string{"roles/golang"},
			prefix:   []string{"roles/golang-assistant"},
		},
		{
			name:      "slash is an ordinary character",
			fragment:  "s/go",
			substring: []string{"roles/golang", "roles/golang-assistant"},
		},
		{
			name:     "no match",
			fragment: "rust",
		},
		{
			name:     "empty fragment matches everything by prefix",
			fragment: "",
			prefix:   paths(candidates),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := namematch.Match(tt.fragment, candidates, docKeys)
			check := func(tier string, got []doc, want []string) {
				t.Helper()
				if g := paths(got); !slices.Equal(g, want) {
					t.Errorf("%s = %q, want %q", tier, g, want)
				}
			}
			check("Exact", got.Exact, tt.exact)
			check("Prefix", got.Prefix, tt.prefix)
			check("Substring", got.Substring, tt.substring)
		})
	}
}

func TestMatchCandidateInBestTierOnly(t *testing.T) {
	candidates := []doc{{"roles/golang"}}
	tests := []struct {
		fragment string
		want     string
	}{
		{"GO", "prefix"},
		{"GOLANG", "exact"},
		{"LANG", "substring"},
	}
	for _, tt := range tests {
		t.Run(tt.fragment, func(t *testing.T) {
			got := namematch.Match(tt.fragment, candidates, docKeys)
			counts := map[string]int{
				"exact":     len(got.Exact),
				"prefix":    len(got.Prefix),
				"substring": len(got.Substring),
			}
			for tier, n := range counts {
				want := 0
				if tier == tt.want {
					want = 1
				}
				if n != want {
					t.Errorf("tier %s holds %d candidates, want %d", tier, n, want)
				}
			}
		})
	}
}

// TestMatchPerKeySemantics locks each tier to start's modules.NameMatches:
// lower-case both operands, then ==, strings.HasPrefix, or strings.Contains.
func TestMatchPerKeySemantics(t *testing.T) {
	tests := []struct {
		fragment, key string
		want          string
	}{
		{"abc", "abc", "exact"},
		{"ABC", "abc", "exact"},
		{"abc", "ABC", "exact"},
		{"ab", "abc", "prefix"},
		{"bc", "abc", "substring"},
		{"abcd", "abc", "none"},
		{"", "", "exact"},
		{"", "abc", "prefix"},
		{"ä", "Ä", "exact"},
	}
	for _, tt := range tests {
		t.Run(tt.fragment+"|"+tt.key, func(t *testing.T) {
			got := namematch.Match(tt.fragment, []string{tt.key}, func(s string) []string { return []string{s} })
			tier := "none"
			switch {
			case len(got.Exact) == 1:
				tier = "exact"
			case len(got.Prefix) == 1:
				tier = "prefix"
			case len(got.Substring) == 1:
				tier = "substring"
			}
			if tier != tt.want {
				t.Errorf("tier = %s, want %s", tier, tt.want)
			}
		})
	}
}

func TestBest(t *testing.T) {
	tests := []struct {
		name string
		m    namematch.Matches[string]
		want []string
	}{
		{"exact wins", namematch.Matches[string]{Exact: []string{"a"}, Prefix: []string{"b"}, Substring: []string{"c"}}, []string{"a"}},
		{"prefix before substring", namematch.Matches[string]{Prefix: []string{"b"}, Substring: []string{"c"}}, []string{"b"}},
		{"substring last", namematch.Matches[string]{Substring: []string{"c"}}, []string{"c"}},
		{"nothing", namematch.Matches[string]{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.m.Best(); !slices.Equal(got, tt.want) {
				t.Errorf("Best() = %q, want %q", got, tt.want)
			}
		})
	}
}
