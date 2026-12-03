package fault_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
)

var testLocked = fault.MustDomain("TEST_LOCKED", fault.ExitConflict)

func TestCode(t *testing.T) {
	err := fmt.Errorf("checkout: %w", testLocked.New("store is locked", "wait"))
	p := fault.Payload(err)
	if p.Code != "TEST_LOCKED" || p.Fix != "wait" || p.Exit() != fault.ExitConflict {
		t.Errorf("Payload() = %+v, exit %d", *p, p.Exit())
	}
	if testLocked.String() != "TEST_LOCKED" || testLocked.Exit() != fault.ExitConflict {
		t.Errorf("String() = %q, Exit() = %d", testLocked.String(), testLocked.Exit())
	}
}

func TestMustDomainRejects(t *testing.T) {
	tests := []struct {
		name, code string
		exit       int
		want       string
	}{
		{"canonical name", fault.CodeConflict.String(), fault.ExitConflict, "shadows a canonical code"},
		{"lowercase", "test_lower", fault.ExitUsage, "UPPER_SNAKE_CASE"},
		{"double underscore", "TEST__X", fault.ExitUsage, "UPPER_SNAKE_CASE"},
		{"trailing underscore", "TEST_X_", fault.ExitUsage, "UPPER_SNAKE_CASE"},
		{"leading digit", "9TEST", fault.ExitUsage, "UPPER_SNAKE_CASE"},
		{"empty", "", fault.ExitUsage, "UPPER_SNAKE_CASE"},
		{"success exit", "TEST_SUCCESS", fault.ExitSuccess, "exit code 0"},
		{"exit outside the taxonomy", "TEST_ODD_EXIT", 42, "exit code 42"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				r := recover()
				err, ok := r.(error)
				if !ok || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("MustDomain(%q, %d) panicked with %v, want an error containing %q", tt.code, tt.exit, r, tt.want)
				}
			}()
			fault.MustDomain(tt.code, tt.exit)
		})
	}
}
