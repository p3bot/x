package githost

import (
	"errors"
	"fmt"
)

// PushVerdict is whether the host's rules let the token push directly to a
// branch.
type PushVerdict int

// Push verdicts, from the weakest to the one that wins over the others. The
// zero PushVerdict is not one.
const (
	VerdictAllowed PushVerdict = iota + 1
	// VerdictUnknown: the rules cannot be read, or what they do to a push is
	// not known.
	VerdictUnknown
	// VerdictBlocked: a rule on the branch stops the push. A token that
	// cannot write at all is not this, as ProbeWrite shows that.
	VerdictBlocked
)

func (v PushVerdict) String() string {
	switch v {
	case VerdictAllowed:
		return "allowed"
	case VerdictUnknown:
		return "unknown"
	case VerdictBlocked:
		return "blocked"
	}
	return fmt.Sprintf("PushVerdict(%d)", int(v))
}

// PushRule is the host's answer on direct pushes to one branch: a verdict,
// with a reason whenever it is not allowed. The zero PushRule is no answer.
type PushRule struct {
	verdict PushVerdict
	reason  string
}

// PushAllowed is the answer that no rule stops the push.
func PushAllowed() PushRule { return PushRule{verdict: VerdictAllowed} }

// PushUnknown is the answer that cannot be told, and why.
func PushUnknown(why string) PushRule { return PushRule{verdict: VerdictUnknown, reason: why} }

// PushBlocked is the answer that the rule reason names stops the push.
func PushBlocked(reason string) PushRule { return PushRule{verdict: VerdictBlocked, reason: reason} }

// Verdict returns whether a push is allowed.
func (r PushRule) Verdict() PushVerdict { return r.verdict }

// Reason names the rules that block the push, or says why the answer is
// unknown. It is "" for an allowed push.
func (r PushRule) Reason() string { return r.reason }

func (r PushRule) String() string {
	if r.reason == "" {
		return r.verdict.String()
	}
	return r.verdict.String() + ": " + r.reason
}

func (r PushRule) validate() error {
	switch r.verdict {
	case VerdictAllowed:
		return nil
	case VerdictUnknown, VerdictBlocked:
		if r.reason == "" {
			return fmt.Errorf("%s push rule has no reason", r.verdict)
		}
		return nil
	}
	return errors.New("push rule has no verdict")
}

// strictest is the answer of several rules on one branch: the strongest
// verdict, with the reason of every rule that gave it.
func strictest(rules ...PushRule) PushRule {
	out := PushAllowed()
	for _, r := range rules {
		switch {
		case r.verdict > out.verdict:
			out = r
		case r.verdict == out.verdict && r.reason != "":
			out.reason += "; " + r.reason
		}
	}
	return out
}
