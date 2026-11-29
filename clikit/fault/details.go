package fault

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// Details are the named facts an agent needs to act on an error or warning,
// beyond its message, as ordered key-value pairs.
//
// A key is snake_case: lowercase letters and digits in words joined by single
// underscores, starting with a letter. A value is one line of text, formatted
// as the CLI formats the same value elsewhere. A pair with an invalid key, an
// empty value, a key seen earlier, or a key whose label is a built-in line
// (code, accepted, retry_after, fix) is dropped wherever Details is read, so
// one bad pair never corrupts the envelope or the error block. Producers
// assert their pairs through Payload in tests.
type Details [][2]string

// builtinLabels are the error block's own lines, which a fact must not imitate.
var builtinLabels = []string{"Code", "Accepted", "Retry after", "Fix"}

// Lines returns the label and value of each valid pair, in order. The label
// is the key with its first letter capitalised and underscores as spaces, so
// checkout_path reads "Checkout path".
func (d Details) Lines() [][2]string {
	lines := make([][2]string, 0, len(d))
	for _, pair := range d.valid() {
		lines = append(lines, [2]string{label(pair[0]), pair[1]})
	}
	return lines
}

// IsZero reports whether d has no valid pair, so the JSON omits details.
func (d Details) IsZero() bool { return len(d.valid()) == 0 }

// MarshalJSON encodes the valid pairs as one object of strings, in order.
func (d Details) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, pair := range d.valid() {
		if i > 0 {
			b.WriteByte(',')
		}
		for j, s := range pair {
			enc, err := json.Marshal(s)
			if err != nil {
				return nil, err
			}
			b.Write(enc)
			if j == 0 {
				b.WriteByte(':')
			}
		}
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (d Details) valid() Details {
	out := make(Details, 0, len(d))
	seen := make(map[string]bool, len(d))
	for _, pair := range d {
		key, value := pair[0], pair[1]
		if !validKey(key) || value == "" || seen[key] || slices.Contains(builtinLabels, label(key)) {
			continue
		}
		seen[key] = true
		out = append(out, pair)
	}
	return out
}

func validKey(key string) bool {
	if key == "" || key[0] < 'a' || key[0] > 'z' {
		return false
	}
	for i := 1; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '_' && key[i-1] != '_' && i < len(key)-1:
		default:
			return false
		}
	}
	return true
}

// label assumes a valid key, whose first byte is a lowercase ASCII letter.
func label(key string) string {
	return strings.ToUpper(key[:1]) + strings.ReplaceAll(key[1:], "_", " ")
}
