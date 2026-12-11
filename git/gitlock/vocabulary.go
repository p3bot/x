package gitlock

import (
	"fmt"
	"strings"
)

// Template is a command with one place for a target label: Words, the
// label, then Flags, joined by spaces. The label is substituted verbatim.
type Template struct {
	Words []string
	Flags []string
}

func (t Template) isZero() bool { return len(t.Words) == 0 }

func (t Template) expand(label string) string {
	parts := make([]string, 0, len(t.Words)+1+len(t.Flags))
	parts = append(parts, t.Words...)
	parts = append(parts, label)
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
	if !v.Release.isZero() {
		do = "run " + v.Release.expand(label)
	}
	return "Report the holder to the user; only the user decides whether to " + do
}

func (v Vocabulary) fencedFix(label string) string {
	first := "Read the current content"
	if !v.Get.isZero() {
		first = "Run " + v.Get.expand(label)
	}
	return fmt.Sprintf("%s first, because an interrupted write may already have saved the edit; "+
		"if it has not, take the lock again once it is free, apply the edit to the new copy, and discard this one", first)
}
