package gitlock

import (
	"fmt"
	"strings"
	"unicode"
)

// Template is a command with one place for its arguments: Words, the
// arguments, then Flags, joined by spaces. Words and Flags are written as they
// are. The zero Template is a command the caller's tool does not have.
type Template struct {
	Words []string
	Flags []string
}

// Arg is an argument of a Template: a Literal or a Placeholder.
type Arg struct{ text string }

// Literal is the argument text, quoted when a POSIX shell would not read it as
// one word that is exactly text. It is safe for text that others committed.
func Literal(text string) Arg {
	if text != "" && !strings.ContainsFunc(text, special) {
		return Arg{text}
	}
	return Arg{"'" + strings.ReplaceAll(text, "'", `'\''`) + "'"}
}

// Placeholder stands for an argument that the reader chooses, such as <path>.
// It is written as it is, so it never holds text from outside the program.
func Placeholder(text string) Arg { return Arg{text} }

// Pair is the one argument name=value.
func Pair(name, value Arg) Arg { return Arg{name.text + "=" + value.text} }

func special(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_-./:@,+", r)
}

// IsZero reports whether t names no command.
func (t Template) IsZero() bool { return len(t.Words) == 0 }

// Expand returns the command with args in their place.
func (t Template) Expand(args ...Arg) string {
	parts := make([]string, 0, len(t.Words)+len(args)+len(t.Flags))
	parts = append(parts, t.Words...)
	for _, a := range args {
		parts = append(parts, a.text)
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
		do = "run " + v.Release.Expand(Literal(label))
	}
	return "Report the holder to the user, and do not wait or retry; only the user decides whether to " + do
}

func (v Vocabulary) fencedFix(label string) string {
	first := "Read the current content"
	if !v.Get.IsZero() {
		first = "Run " + v.Get.Expand(Literal(label))
	}
	return fmt.Sprintf("%s first, because an interrupted write may already have saved the edit; "+
		"if it has not, take the lock again once it is free, apply the edit to the new copy, never copying the old file over it, and discard the old copy once the edit is saved", first)
}
