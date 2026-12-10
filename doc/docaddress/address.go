package docaddress

import (
	"fmt"
	"strings"

	"github.com/p3bot/x/clikit/fault"
)

// Address is a document address: store:path, or store@rev:path when pinned
// to a revision. An empty path is the store root. Every non-zero Address
// passed the grammar in New or Parse. The zero Address is no address and
// formats as "".
type Address struct {
	store string
	rev   string
	path  string
}

// AddressReason is why an address was refused.
type AddressReason int

// The reasons an address is refused.
const (
	AddressMissingColon AddressReason = iota + 1
	AddressBadStore
	AddressBadRev
	AddressBadPath
	AddressNotExact
)

// String returns the reason's name, such as "bad-path".
func (r AddressReason) String() string {
	switch r {
	case AddressMissingColon:
		return "missing-colon"
	case AddressBadStore:
		return "bad-store"
	case AddressBadRev:
		return "bad-rev"
	case AddressBadPath:
		return "bad-path"
	case AddressNotExact:
		return "not-exact"
	}
	return fmt.Sprintf("AddressReason(%d)", int(r))
}

// AddressError is an address refused by New, Parse, or CheckExact. It carries
// no error code: Parse and CheckExact wrap it as INVALID_ARGUMENT because
// their input is the user's, and a caller of New decides which code its own
// data deserves. It wraps the *NameError behind a bad store or segment.
type AddressError struct {
	// Address is the address refused, as written or as formatted from parts.
	Address string
	Reason  AddressReason
	msg     string
	cause   error
}

func (e *AddressError) Error() string { return e.msg }

// Unwrap returns the *NameError behind the refusal, or nil.
func (e *AddressError) Unwrap() error { return e.cause }

func addressError(address string, reason AddressReason, cause *NameError, format string, args ...any) *AddressError {
	e := &AddressError{
		Address: address,
		Reason:  reason,
		msg:     fmt.Sprintf("invalid address %q: ", address) + fmt.Sprintf(format, args...),
	}
	if cause != nil {
		e.cause = cause
	}
	return e
}

// New returns the address store:path, or store@rev:path when rev is not
// empty, checked as Parse checks it. A refused address is an *AddressError.
func New(store, rev, path string) (Address, error) {
	a := Address{store: store, rev: rev, path: path}
	if e := a.check(a.String(), rev != ""); e != nil {
		return Address{}, e
	}
	return a, nil
}

// Parse parses s as store:path or store@rev:path. It splits at the first ":",
// then the left side at the first "@". The store must pass CheckStoreName. A
// rev is non-empty, does not start with "-" or ".", uses only A to Z, a to z,
// 0 to 9, ".", "_", "/", and "-", and contains no "..". The path is empty or
// "/"-separated non-empty segments, none "." or "..", and no byte below 0x20
// or equal to 0x7F.
//
// Parse is syntactic: it keeps the path's case and partial segments, so a
// fragment such as p3bot:GO parses. CheckExact applies the name grammar.
// A malformed address is a *fault.Error with code INVALID_ARGUMENT wrapping
// an *AddressError.
func Parse(s string) (Address, error) {
	left, path, ok := strings.Cut(s, ":")
	if !ok {
		return Address{}, invalidArgument(addressError(s, AddressMissingColon, nil, "it has no \":\""))
	}
	store, rev, pinned := strings.Cut(left, "@")
	a := Address{store: store, rev: rev, path: path}
	if e := a.check(s, pinned); e != nil {
		return Address{}, invalidArgument(e)
	}
	return a, nil
}

// check applies the grammar of every slot and names text in a refusal.
// pinned is whether a rev slot was written, so Parse refuses "store@:path"
// while New reads an empty rev as the head.
func (a Address) check(text string, pinned bool) *AddressError {
	if e := checkGrammar(a.store, StoreNameMax); e != nil {
		return addressError(text, AddressBadStore, e, "invalid store: %s", e.msg)
	}
	if pinned {
		if reason := revProblem(a.rev); reason != "" {
			return addressError(text, AddressBadRev, nil, "%s", reason)
		}
	}
	if reason := pathProblem(a.path); reason != "" {
		return addressError(text, AddressBadPath, nil, "%s", reason)
	}
	return nil
}

// addressFix returns the next action for a refusal, so that following it never
// reproduces the same refusal.
func addressFix(reason AddressReason) string {
	switch reason {
	case AddressMissingColon:
		return "write the address as store:path or store@rev:path"
	case AddressBadStore:
		return fmt.Sprintf("use a store name of lowercase letters and digits in hyphen-separated words, "+
			"1 to %d characters", StoreNameMax)
	case AddressBadRev:
		return `use a non-empty revision that does not start with "-" or ".", contains no "..", ` +
			`and uses only letters, digits, ".", "_", "/", and "-", or drop the "@"`
	case AddressBadPath:
		return `use an empty path or "/"-separated segments, none empty, ".", or "..", and no control characters`
	case AddressNotExact:
		return fmt.Sprintf("name a document with a full path of lowercase, hyphen-separated names, "+
			"each 1 to %d characters and not starting with %q (for example store:roles/golang)",
			NameMax, ReservedPrefix)
	}
	return ""
}

func invalidArgument(e *AddressError) *fault.Error {
	return fault.CodeInvalidArgument.New(e.msg, addressFix(e.Reason)).
		WithDetails([2]string{"address", oneLineAddress(e.Address)}).
		WithCause(e)
}

// oneLineAddress replaces bytes below 0x20 and 0x7F with "?", so a detail
// value stays one line. The Address field keeps the input as written.
func oneLineAddress(s string) string {
	needs := false
	for i := 0; i < len(s); i++ {
		if isControlByte(s[i]) {
			needs = true
			break
		}
	}
	if !needs {
		return s
	}
	b := []byte(s)
	for i, c := range b {
		if isControlByte(c) {
			b[i] = '?'
		}
	}
	return string(b)
}

func isControlByte(c byte) bool {
	return c < 0x20 || c == 0x7F
}

// Store returns the store name.
func (a Address) Store() string { return a.store }

// Rev returns the tag or commit the address is pinned to, or "" for the head.
func (a Address) Rev() string { return a.rev }

// Path returns the path, or "" for the store root.
func (a Address) Path() string { return a.path }

// Pinned reports whether a names a revision rather than the head.
func (a Address) Pinned() bool { return a.rev != "" }

// String formats a as store:path, or store@rev:path when pinned. It is the
// inverse of Parse, and returns "" for the zero Address.
func (a Address) String() string {
	switch {
	case a == Address{}:
		return ""
	case a.rev == "":
		return a.store + ":" + a.path
	default:
		return a.store + "@" + a.rev + ":" + a.path
	}
}

// MarshalText returns String, so an Address encodes as its canonical text.
func (a Address) MarshalText() ([]byte, error) { return []byte(a.String()), nil }

// UnmarshalText parses text with Parse, and sets the zero Address for empty
// text.
func (a *Address) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		*a = Address{}
		return nil
	}
	parsed, err := Parse(string(text))
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}

// CheckExact returns nil when a names an exact document path: at least one
// segment, each passing CheckName. A new address and a pinned address must
// pass it; a fragment need not. Otherwise it returns a *fault.Error with code
// INVALID_ARGUMENT wrapping an *AddressError, which wraps the segment's
// *NameError when one failed.
func (a Address) CheckExact() error {
	if a.path == "" {
		return invalidArgument(addressError(a.String(), AddressNotExact, nil, "it names no document path"))
	}
	for seg := range strings.SplitSeq(a.path, "/") {
		if e := checkName(seg); e != nil {
			return invalidArgument(addressError(a.String(), AddressNotExact, e, "not an exact path: %s", e.msg))
		}
	}
	return nil
}

func revProblem(rev string) string {
	switch {
	case rev == "":
		return "the revision after \"@\" is empty"
	case rev[0] == '-' || rev[0] == '.':
		return fmt.Sprintf("revision %q starts with %q", rev, rev[:1])
	case strings.Contains(rev, ".."):
		return fmt.Sprintf("revision %q contains \"..\"", rev)
	}
	for i := 0; i < len(rev); i++ {
		if !isRevByte(rev[i]) {
			return fmt.Sprintf("revision %q contains %q", rev, rev[i:i+1])
		}
	}
	return ""
}

func isRevByte(c byte) bool {
	return isLowerAlnum(c) || (c >= 'A' && c <= 'Z') || strings.IndexByte("._/-", c) >= 0
}

func pathProblem(path string) string {
	if path == "" {
		return ""
	}
	for seg := range strings.SplitSeq(path, "/") {
		switch seg {
		case "":
			return fmt.Sprintf("path %q has an empty segment", path)
		case ".", "..":
			return fmt.Sprintf("path %q has a %q segment", path, seg)
		}
		if hasControlByte(seg) {
			return fmt.Sprintf("path %q contains a control character", path)
		}
	}
	return ""
}

func hasControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if isControlByte(s[i]) {
			return true
		}
	}
	return false
}
