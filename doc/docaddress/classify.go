package docaddress

import (
	"fmt"
	"strings"
)

// Kind is the shape of a command argument that names a document.
type Kind int

// The argument kinds, in the order Classify tests them.
const (
	// KindFilesystem is a path on this machine, such as a checkout path. A
	// command taking an address refuses it as INVALID_ARGUMENT.
	KindFilesystem Kind = iota + 1
	// KindAddress is store:path or store@rev:path, for Parse.
	KindAddress
	// KindID has the shape of a document id.
	KindID
	// KindPath is a bare path or fragment.
	KindPath
)

// String returns the kind's name, such as "address".
func (k Kind) String() string {
	switch k {
	case KindFilesystem:
		return "filesystem"
	case KindAddress:
		return "address"
	case KindID:
		return "id"
	case KindPath:
		return "path"
	}
	return fmt.Sprintf("Kind(%d)", int(k))
}

// Classify returns the kind of arg. A filesystem path comes first, in its
// Unix or Windows spelling on every platform: "." or "..", a leading "/",
// "./", "../", "~", "\", ".\", or "..\", an ASCII letter then ":" then "/"
// or "\" (a drive path such as C:\notes), or an uppercase ASCII letter then
// ":" (such as C:notes or C:, which no lowercase store name can spell). Then
// any ":" is an address, whether or not it parses; then an id shape is an id;
// anything else is a path or fragment.
func Classify(arg string) Kind {
	switch {
	case isFilesystem(arg):
		return KindFilesystem
	case strings.Contains(arg, ":"):
		return KindAddress
	case IsID(arg):
		return KindID
	default:
		return KindPath
	}
}

func isFilesystem(arg string) bool {
	if arg == "." || arg == ".." {
		return true
	}
	for _, prefix := range []string{"/", "./", "../", "~", `\`, `.\`, `..\`} {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	if len(arg) < 2 || arg[1] != ':' {
		return false
	}
	switch c := arg[0]; {
	case c >= 'A' && c <= 'Z':
		return true
	case c >= 'a' && c <= 'z':
		return len(arg) > 2 && (arg[2] == '/' || arg[2] == '\\')
	}
	return false
}
