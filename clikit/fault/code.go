package fault

import (
	"fmt"
	"slices"
)

// Code is an error code bound to the exit code a failure with it ends in. It is
// one of the canonical codes, or a domain code declared with MustDomain. The
// package that raises a domain condition owns its code: a CLI's own package, or
// a shared module the CLI returns errors from unchanged. The zero Code reads as
// CodeUnknown in a payload.
type Code struct {
	name string
	exit int
}

// domainExits are the exit codes a domain code may take: the taxonomy
// without success.
var domainExits = []int{ExitFailure, ExitUsage, ExitNotFound, ExitPermission, ExitConflict, ExitTransient, ExitConfig}

func isDomainExit(exit int) bool { return slices.Contains(domainExits, exit) }

// MustDomain returns the domain code name bound to exit, and panics when name
// is not UPPER_SNAKE_CASE, is canonical, or exit is outside the taxonomy. Call
// it only in a package-level declaration, so a bad code fails every run and
// test at start instead of reaching an agent with the wrong exit code.
//
// A name declared twice is not detected. Single ownership of a code is a rule
// each author keeps, and a repeat with a different exit code is not reported.
func MustDomain(name string, exit int) Code {
	if err := validateDomain(name, exit); err != nil {
		panic(err)
	}
	return Code{name: name, exit: exit}
}

func validateDomain(name string, exit int) error {
	switch {
	case !upperSnake(name):
		return fmt.Errorf("fault: domain code %q is not UPPER_SNAKE_CASE", name)
	case IsCanonical(name):
		return fmt.Errorf("fault: domain code %q shadows a canonical code", name)
	case !isDomainExit(exit):
		return fmt.Errorf("fault: domain code %q has exit code %d, want one of %v", name, exit, domainExits)
	}
	return nil
}

func upperSnake(s string) bool {
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_' && s[i-1] != '_' && i < len(s)-1:
		default:
			return false
		}
	}
	return true
}

// New returns an error with c's code and exit code, message, and fix.
func (c Code) New(message, fix string) *Error {
	return &Error{code: c, message: message, fix: fix}
}

// String returns the code as it appears in an error payload.
func (c Code) String() string { return c.name }

// Exit returns the process exit code of an error with c.
func (c Code) Exit() int { return c.exit }
