package githost_test

import (
	"strings"
	"testing"

	"github.com/p3bot/x/git/githost"
)

func TestValidateObjectID(t *testing.T) {
	tests := map[string]bool{
		strings.Repeat("a", 40): true,
		strings.Repeat("1", 64): true,
		"":                      false,
		strings.Repeat("a", 39): false,
		strings.Repeat("A", 40): false,
		strings.Repeat("g", 40): false,
		strings.Repeat("0", 40): false,
	}
	for id, ok := range tests {
		if err := githost.ValidateObjectID(id); (err == nil) != ok {
			t.Errorf("ValidateObjectID(%q) = %v, want ok=%v", id, err, ok)
		}
	}
}

func TestValidateRefName(t *testing.T) {
	tests := map[string]bool{
		"refs/heads/main":    true,
		"refs/locks/doc-1":   true,
		"heads/main":         false,
		"refs/locks/a..b":    false,
		"refs/locks/x.lock":  false,
		"refs/locks/a b":     false,
		"refs/locks//a":      false,
		"refs/locks/.hidden": false,
		"refs/locks/a.":      false,
	}
	for name, ok := range tests {
		if err := githost.ValidateRefName(name); (err == nil) != ok {
			t.Errorf("ValidateRefName(%q) = %v, want ok=%v", name, err, ok)
		}
	}
}
