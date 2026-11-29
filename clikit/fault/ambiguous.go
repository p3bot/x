package fault

import (
	"fmt"
	"strconv"
)

// MaxCandidates is the most candidates an AMBIGUOUS error lists, per the
// p3bot CLI design.
const MaxCandidates = 10

// Ambiguous returns the AMBIGUOUS error for an input that matched more than
// one item. what names the kind of item, such as "document"; candidates are
// every match, best first, each in a form the CLI accepts as that input and
// resolves to exactly that item.
//
// Up to MaxCandidates are listed as valid values, with pickFix. More are
// reported only as a matches detail, with narrowFix, because valid values are
// always the complete set and a truncated list would read as one.
func Ambiguous(what, input string, candidates []string, pickFix, narrowFix string) *Error {
	message := fmt.Sprintf("ambiguous %s %q: %d matches", what, input, len(candidates))
	if len(candidates) > MaxCandidates {
		return New(CodeAmbiguous, message, narrowFix).
			WithDetails([2]string{"matches", strconv.Itoa(len(candidates))})
	}
	return New(CodeAmbiguous, message, pickFix).WithValidValues(candidates...)
}
