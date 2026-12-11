package githost

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// RefValue is a ref's state: absent, or at an object id. The zero RefValue
// is neither; it means not known, and no update accepts it.
type RefValue struct {
	id    string
	known bool
}

// Absent is the state of a ref that does not exist.
func Absent() RefValue { return RefValue{known: true} }

// At is the state of a ref at the object id, in lowercase hex.
func At(id string) RefValue { return RefValue{id: id, known: true} }

// Known reports whether v is a state rather than the zero RefValue.
func (v RefValue) Known() bool { return v.known }

// IsAbsent reports whether v is Absent.
func (v RefValue) IsAbsent() bool { return v.known && v.id == "" }

// ID returns the object id, or "" when v is absent or not known.
func (v RefValue) ID() string { return v.id }

func (v RefValue) String() string {
	switch {
	case !v.known:
		return "unknown"
	case v.id == "":
		return "absent"
	}
	return v.id
}

func (v RefValue) validate() error {
	if !v.known {
		return errors.New("value is not known")
	}
	if v.id != "" {
		return validateID(v.id)
	}
	return nil
}

// Ref is a ref that exists.
type Ref struct {
	Name string
	ID   string
}

// RefUpdate moves the ref Name from Old to New. Either may be Absent: from
// Absent creates the ref, to Absent deletes it. Old and New differ.
type RefUpdate struct {
	Name string
	Old  RefValue
	New  RefValue
}

// Transaction is one atomic write: Send, when set, then every update or
// none.
type Transaction struct {
	Send    *Send
	Updates []RefUpdate
}

// Send is a commit to transfer to the host with a transaction, with every
// object it needs. A commit already on the host, such as one CreateCommit
// wrote, needs no Send.
type Send struct {
	// From is the local repository that holds the commit.
	From   string
	Commit string
}

// FirstPush pushes a commit and its history from a local repository to Ref,
// with a lease: Ref must be at Expected, Absent or the head last fetched.
type FirstPush struct {
	From     string
	Ref      string
	Commit   string
	Expected RefValue
}

func (tx Transaction) validate() error {
	if len(tx.Updates) == 0 {
		return errors.New("githost: a transaction needs at least one ref update")
	}
	seen := make(map[string]bool, len(tx.Updates))
	for _, u := range tx.Updates {
		if seen[u.Name] {
			return fmt.Errorf("githost: ref %s is updated twice", u.Name)
		}
		seen[u.Name] = true
		if err := u.validate(); err != nil {
			return err
		}
	}
	if tx.Send != nil {
		if !filepath.IsAbs(tx.Send.From) {
			return fmt.Errorf("githost: send repository %q is not an absolute path", tx.Send.From)
		}
		if err := validateID(tx.Send.Commit); err != nil {
			return fmt.Errorf("githost: send commit: %w", err)
		}
	}
	return nil
}

func (u RefUpdate) validate() error {
	if err := validateRefName(u.Name); err != nil {
		return err
	}
	if err := u.Old.validate(); err != nil {
		return fmt.Errorf("githost: ref %s old %w", u.Name, err)
	}
	if err := u.New.validate(); err != nil {
		return fmt.Errorf("githost: ref %s new %w", u.Name, err)
	}
	if u.Old == u.New {
		return fmt.Errorf("githost: ref %s has the same old and new value", u.Name)
	}
	return nil
}

func (p FirstPush) validate() error {
	if !filepath.IsAbs(p.From) {
		return fmt.Errorf("githost: first push repository %q is not an absolute path", p.From)
	}
	if !strings.HasPrefix(p.Ref, "refs/heads/") {
		return fmt.Errorf("githost: first push ref %q is not a branch", p.Ref)
	}
	return p.update().validate()
}

// update is the ref update a first push makes, for its read-back.
func (p FirstPush) update() RefUpdate {
	return RefUpdate{Name: p.Ref, Old: p.Expected, New: At(p.Commit)}
}

// ValidateObjectID reports whether id is a SHA-1 or SHA-256 object id in
// lowercase hex that names an object rather than absence, the form every ref
// value and commit id takes.
func ValidateObjectID(id string) error { return validateID(id) }

// ValidateRefName reports whether name is a full ref name under refs/ that
// git's check-ref-format accepts.
func ValidateRefName(name string) error { return validateRefName(name) }

// validateID accepts a SHA-1 or SHA-256 object id in lowercase hex. The
// all-zero id is git's spelling of absent, which RefValue spells Absent.
func validateID(id string) error {
	if len(id) != 40 && len(id) != 64 {
		return fmt.Errorf("object id %q is not 40 or 64 hex digits", id)
	}
	zero := true
	for i := range len(id) {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("object id %q is not lowercase hex", id)
		}
		zero = zero && c == '0'
	}
	if zero {
		return fmt.Errorf("object id %q is all zeros; use Absent", id)
	}
	return nil
}

// validateRefName accepts a full ref name under refs/ that git's
// check-ref-format accepts.
func validateRefName(name string) error {
	bad := func(why string) error { return fmt.Errorf("githost: ref name %q %s", name, why) }
	rest, ok := strings.CutPrefix(name, "refs/")
	if !ok {
		return bad("is not under refs/")
	}
	if strings.ContainsAny(name, " ~^:?*[\\\x7f") || strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return bad("holds a character or sequence git forbids")
	}
	for _, r := range name {
		if r < 0x20 {
			return bad("holds a control character")
		}
	}
	if strings.HasSuffix(name, ".") {
		return bad("ends in a dot")
	}
	for c := range strings.SplitSeq(rest, "/") {
		if c == "" || strings.HasPrefix(c, ".") || strings.HasSuffix(c, ".lock") {
			return bad("has an empty component, one starting with a dot, or one ending in .lock")
		}
	}
	return nil
}

// validateRefPrefix accepts a ref name prefix that ends in "/".
func validateRefPrefix(prefix string) error {
	name, ok := strings.CutSuffix(prefix, "/")
	if !ok {
		return fmt.Errorf("githost: ref prefix %q does not end in /", prefix)
	}
	return validateRefName(name)
}
