package gitlock

import (
	"fmt"
	"strings"
)

// Template is a command with one place for a target label: Words, the
// label, then Flags, joined by spaces. The zero Template is a command the
// caller's tool does not have.
type Template struct {
	Words []string
	Flags []string
}

// IsZero reports whether t names no command.
func (t Template) IsZero() bool { return len(t.Words) == 0 }

// Expand returns the command with label substituted verbatim. An empty label
// takes no place, for a command run without a target.
func (t Template) Expand(label string) string {
	parts := make([]string, 0, len(t.Words)+1+len(t.Flags))
	parts = append(parts, t.Words...)
	if label != "" {
		parts = append(parts, label)
	}
	parts = append(parts, t.Flags...)
	return strings.Join(parts, " ")
}

// Vocabulary is the commands a caller's tool has, for the fix of an error.
// The zero Vocabulary gives tool-neutral wording that names no command.
type Vocabulary struct {
	// Release force-releases a lock, such as kb lock release <label> --force.
	Release Template
	// Get reads a target's current content, such as kb get <label>.
	Get Template
}

func (v Vocabulary) lockedFix(label string) string {
	do := "force-release the lock"
	if !v.Release.IsZero() {
		do = "run " + v.Release.Expand(label)
	}
	return "Report the holder to the user; only the user decides whether to " + do
}

func (v Vocabulary) fencedFix(label string) string {
	first := "Read the current content"
	if !v.Get.IsZero() {
		first = "Run " + v.Get.Expand(label)
	}
	return fmt.Sprintf("%s first, because an interrupted write may already have saved the edit; "+
		"if it has not, take the lock again once it is free, apply the edit to the new copy, and discard this one", first)
}
