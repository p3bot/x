package gitcli

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// Object is one answer of git cat-file --batch. The zero Object is a name git
// did not find.
type Object struct {
	// Kind is "blob", "tree", "commit", or "tag".
	Kind string
	Body []byte
}

// NextObject splits the first answer, "<id> <kind> <size>\n<body>\n", from the
// output of git cat-file --batch and returns the rest. Body aliases out.
func NextObject(out []byte) (Object, []byte, error) {
	header, rest, _ := bytes.Cut(out, []byte("\n"))
	// A miss echoes the request, so a path with spaces holds them; a found
	// header ends in the size.
	if bytes.HasSuffix(header, []byte(" missing")) {
		return Object{}, rest, nil
	}
	fields := strings.Fields(string(header))
	if len(fields) != 3 {
		return Object{}, nil, fmt.Errorf("gitcli: cat-file printed %q", header)
	}
	size, err := strconv.Atoi(fields[2])
	if err != nil || size < 0 || size >= len(rest) {
		return Object{}, nil, fmt.Errorf("gitcli: cat-file printed %q for %d bytes", header, len(rest))
	}
	return Object{Kind: fields[1], Body: rest[:size]}, rest[size+1:], nil
}
