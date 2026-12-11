// Package docaddress holds every grammar of the document store: content,
// directory, store, and attachment names, attachment name normalisation, the
// id alphabet and the id and ckid shape tests, the store:path and
// store@rev:path address, and the classification of a command argument.
//
// It does no I/O and knows nothing of the stores on a machine.
package docaddress

import (
	"fmt"
	"strings"
)

const (
	// NameMax is the longest content or directory name, and the longest
	// attachment stem. The whole stem.ext attachment name is at most
	// AttachmentNameMax. Store names use StoreNameMax, not NameMax.
	NameMax = 64
	// StoreNameMax is the longest store name.
	StoreNameMax = 32
	// ExtensionMax is the longest attachment extension.
	ExtensionMax = 16
	// AttachmentNameMax is the longest whole attachment name, stem.ext.
	AttachmentNameMax = NameMax + 1 + ExtensionMax
	// ReservedPrefix starts no content, directory, or attachment name, because
	// it marks an attachment in a stored filename.
	ReservedPrefix = "att-"
)

// Reason is why a name was refused.
type Reason int

// The reasons a name is refused.
const (
	ReasonEmpty Reason = iota + 1
	ReasonTooLong
	ReasonReservedPrefix
	ReasonGrammar
	ReasonNoExtension
	ReasonBadExtension
)

// String returns the reason's name, such as "too-long".
func (r Reason) String() string {
	switch r {
	case ReasonEmpty:
		return "empty"
	case ReasonTooLong:
		return "too-long"
	case ReasonReservedPrefix:
		return "reserved-prefix"
	case ReasonGrammar:
		return "grammar"
	case ReasonNoExtension:
		return "no-extension"
	case ReasonBadExtension:
		return "bad-extension"
	}
	return fmt.Sprintf("Reason(%d)", int(r))
}

// NameError is a name refused by CheckName, CheckStoreName, or
// AttachmentName. It carries no error code: the caller decides which code a
// refused name is.
type NameError struct {
	// Name is the name checked, or the source file name for AttachmentName.
	Name   string
	Reason Reason
	msg    string
}

func (e *NameError) Error() string { return e.msg }

func nameError(name string, reason Reason, format string, args ...any) *NameError {
	return &NameError{Name: name, Reason: reason, msg: fmt.Sprintf(format, args...)}
}

// CheckName returns nil when name is a valid content, directory, or attachment
// name: ^[a-z0-9]+(-[a-z0-9]+)*$, 1 to NameMax characters, not starting with
// ReservedPrefix. Otherwise it returns a *NameError.
func CheckName(name string) error {
	return asError(checkName(name))
}

// CheckStoreName returns nil when name is a valid store name: the name
// grammar at 1 to StoreNameMax characters. ReservedPrefix is allowed, since a
// store name never appears in a filename. Otherwise it returns a *NameError.
func CheckStoreName(name string) error {
	return asError(checkGrammar(name, StoreNameMax))
}

// asError keeps a nil *NameError from becoming a non-nil error.
func asError(e *NameError) error {
	if e == nil {
		return nil
	}
	return e
}

func checkName(name string) *NameError {
	if e := checkGrammar(name, NameMax); e != nil {
		return e
	}
	if strings.HasPrefix(name, ReservedPrefix) {
		return nameError(name, ReasonReservedPrefix, "name %q starts with %q", name, ReservedPrefix)
	}
	return nil
}

func checkGrammar(name string, maxLen int) *NameError {
	switch {
	case name == "":
		return nameError(name, ReasonEmpty, "name is empty")
	case len(name) > maxLen:
		return nameError(name, ReasonTooLong, "name %q is longer than %d characters", name, maxLen)
	case !isGrammar(name):
		return nameError(name, ReasonGrammar,
			"name %q is not lowercase letters and digits in hyphen-separated words", name)
	}
	return nil
}

func isGrammar(s string) bool {
	if s == "" || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case isLowerAlnum(c):
		case c == '-' && s[i-1] != '-':
		default:
			return false
		}
	}
	return true
}

func isLowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

// AttachmentName normalises the base name of a source file into an
// attachment name, stem.ext. The extension follows the last dot. Both parts
// have A to Z lower-cased, and nothing else: every run of bytes other than a
// to z and 0 to 9 in the stem becomes one hyphen, and hyphens are trimmed
// from its ends, so
// "archive.tar.gz" becomes "archive-tar.gz" and "_README.txt" becomes
// "readme.txt". The stem is 1 to NameMax characters, and the result is at
// most AttachmentNameMax characters. A missing extension, one that is not
// [a-z0-9]{1,16}, or a stem that fails CheckName is a *NameError whose Name
// is filename.
func AttachmentName(filename string) (string, error) {
	dot := strings.LastIndexByte(filename, '.')
	if dot < 0 || dot == len(filename)-1 {
		return "", nameError(filename, ReasonNoExtension, "file name %q has no extension", filename)
	}
	ext := lowerASCII(filename[dot+1:])
	if len(ext) > ExtensionMax || !allLowerAlnum(ext) {
		return "", nameError(filename, ReasonBadExtension,
			"file name %q has extension %q, want 1 to %d lowercase letters or digits", filename, ext, ExtensionMax)
	}
	stem := hyphenate(lowerASCII(filename[:dot]))
	if e := checkName(stem); e != nil {
		return "", nameError(filename, e.Reason, "file name %q normalises to an invalid name: %s", filename, e.msg)
	}
	return stem + "." + ext, nil
}

// CheckAttachmentName returns nil when name is a valid attachment name,
// stem.ext, as AttachmentName produces: the extension follows the last dot
// and is [a-z0-9]{1,16}, and the stem passes CheckName. Otherwise it returns
// a *NameError whose Name is name.
func CheckAttachmentName(name string) error {
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 || dot == len(name)-1 {
		return nameError(name, ReasonNoExtension, "attachment name %q has no extension", name)
	}
	if ext := name[dot+1:]; len(ext) > ExtensionMax || !allLowerAlnum(ext) {
		return nameError(name, ReasonBadExtension,
			"attachment name %q has extension %q, want 1 to %d lowercase letters or digits", name, ext, ExtensionMax)
	}
	if e := checkName(name[:dot]); e != nil {
		return nameError(name, e.Reason, "attachment name %q has an invalid stem: %s", name, e.msg)
	}
	return nil
}

// lowerASCII lower-cases A to Z only, so normalisation never depends on
// Unicode case tables.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func allLowerAlnum(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isLowerAlnum(s[i]) {
			return false
		}
	}
	return s != ""
}

// hyphenate replaces every run of bytes outside a to z and 0 to 9 with one
// hyphen, and trims hyphens from both ends.
func hyphenate(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pending := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isLowerAlnum(c) {
			pending = true
			continue
		}
		if pending && b.Len() > 0 {
			b.WriteByte('-')
		}
		pending = false
		b.WriteByte(c)
	}
	return b.String()
}
