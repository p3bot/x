package fault

import (
	"fmt"
	"slices"
	"sync"
)

// DomainCode is a domain error code bound to the exit code a failure with it
// ends in. The package that raises the condition owns the code: a CLI's own
// package, or a shared module the CLI returns errors from unchanged.
type DomainCode struct {
	name string
	exit int
}

// domainExits are the exit codes a domain code may take: the taxonomy
// without success.
var domainExits = []int{ExitFailure, ExitUsage, ExitNotFound, ExitPermission, ExitConflict, ExitTransient, ExitConfig}

// declared holds every domain code declared in the process, so two packages
// linked into one binary cannot both own a name. It is written only while
// packages initialise.
var (
	declaredMu sync.Mutex
	declared   = map[string]bool{}
)

// MustDomain declares the domain code name with its exit code, and panics
// when name is not UPPER_SNAKE_CASE, is canonical, was declared before in
// this process, or exit is outside the taxonomy. Call it only in a
// package-level declaration, so a bad code fails every run and test at start
// instead of reaching an agent with the wrong exit code.
func MustDomain(name string, exit int) DomainCode {
	if err := declareDomain(name, exit); err != nil {
		panic(err)
	}
	return DomainCode{name: name, exit: exit}
}

func declareDomain(name string, exit int) error {
	switch {
	case !upperSnake(name):
		return fmt.Errorf("fault: domain code %q is not UPPER_SNAKE_CASE", name)
	case IsCanonical(name):
		return fmt.Errorf("fault: domain code %q shadows a canonical code", name)
	case !slices.Contains(domainExits, exit):
		return fmt.Errorf("fault: domain code %q has exit code %d, want one of %v", name, exit, domainExits)
	}
	declaredMu.Lock()
	defer declaredMu.Unlock()
	if declared[name] {
		return fmt.Errorf("fault: domain code %q is declared twice", name)
	}
	declared[name] = true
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
func (c DomainCode) New(message, fix string) *Error {
	return New(c.name, message, fix).WithDomainExitCode(c.exit)
}

// String returns the code as it appears in an error payload.
func (c DomainCode) String() string { return c.name }

// Exit returns the process exit code of an error with c.
func (c DomainCode) Exit() int { return c.exit }
