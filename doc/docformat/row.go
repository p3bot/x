package docformat

import (
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/orderkey"
)

// The built-in row fields, in the order a row is encoded with them.
const (
	// FieldCreated is when the document was created, RFC 3339 with a zone.
	FieldCreated = "created"
	// FieldChanged is when the row was last written, RFC 3339 with a zone. A
	// commit that changes only the body or an attachment writes no row, so
	// when the document itself last changed comes from git.
	FieldChanged = "changed"
	// FieldOrder is the document's order key in its directory.
	FieldOrder = "order"
	// FieldAliases lists earlier identifiers of the document.
	FieldAliases = "aliases"
)

func builtinFields() [4]string {
	return [4]string{FieldCreated, FieldChanged, FieldOrder, FieldAliases}
}

// Row is a document's row: its fields by name. A field the row does not
// hold is absent from the map. Every field holds any concrete value; only
// ValidateRow checks a built-in or schema field's shape, so a row with a bad
// value, or a field this version does not know, still decodes and keeps it.
type Row map[string]Value

// DecodeRow decodes a row file. The file is concrete CUE data under the same
// rule as config.cue, but decoding is open: every field is kept, whatever
// its name or value. Every failure is a *DecodeError.
func DecodeRow(src []byte) (Row, error) {
	fields, err := RowFields(src)
	if err != nil {
		return nil, err
	}
	row := make(Row, len(fields))
	for _, f := range fields {
		row[f.Name] = f.Value
	}
	return row, nil
}

// RowFields decodes a row file as DecodeRow does, and returns its fields in
// the order the file holds them.
func RowFields(src []byte) ([]Field, error) {
	fields, err := parseData("row", src)
	if err != nil {
		return nil, err
	}
	for i := range fields {
		fields[i].Value = fields[i].Value.sorted()
	}
	return fields, nil
}

// EncodeRow encodes row as a row file: the built-in fields present, in their
// fixed order, then the schema fields present, in schema order, then every
// other field sorted by name. Struct fields inside a value are sorted by name
// at every depth and list order is kept, so a row always encodes to the same
// bytes and a file already in this form round-trips unchanged. A field
// holding the zero Value is an error, and so is a field whose name, or any
// string or struct field name inside its value, is not valid UTF-8, which CUE
// could only write altered.
func EncodeRow(row Row, schema Schema) ([]byte, error) {
	names := make([]string, 0, len(row))
	placed := make(map[string]bool, len(row))
	place := func(name string) {
		if _, ok := row[name]; ok && !placed[name] {
			names = append(names, name)
			placed[name] = true
		}
	}
	for _, name := range builtinFields() {
		place(name)
	}
	for _, f := range schema {
		place(f.Name)
	}
	rest := make([]string, 0, len(row)-len(names))
	for name := range row {
		if !placed[name] {
			rest = append(rest, name)
		}
	}
	slices.Sort(rest)
	names = append(names, rest...)

	fields := make([]Field, len(names))
	for i, name := range names {
		v := row[name]
		if v.Kind() == 0 {
			return nil, fmt.Errorf("encode row: field %q has no value", name)
		}
		if !utf8.ValidString(name) || !v.validUTF8() {
			return nil, fmt.Errorf("encode row: field %q is not valid UTF-8", name)
		}
		fields[i] = Field{Name: name, Value: v}
	}
	b, err := formatFields(fields)
	if err != nil {
		return nil, fmt.Errorf("encode row: %w", err)
	}
	return b, nil
}

// Rule is the rule a Violation broke.
type Rule string

// The rules a row field is held to.
const (
	// RuleShape is a value of the wrong kind: not a string, not a list, a
	// list item that is not a string, or a declared field whose type this
	// package does not know.
	RuleShape Rule = "shape"
	// RuleTimestamp is a created or changed value that is not RFC 3339 with
	// a zone.
	RuleTimestamp Rule = "timestamp"
	// RuleOrderKey is an order value that is not a valid order key.
	RuleOrderKey Rule = "order-key"
	// RuleIDShape is a relation item that is not a document id.
	RuleIDShape Rule = "id-shape"
	// RuleForbiddenCharacter is a list item holding a comma, tab, carriage
	// return, or line feed.
	RuleForbiddenCharacter Rule = "forbidden-character"
	// RuleNotAccepted is a string outside the field's closed set of values.
	RuleNotAccepted Rule = "not-accepted"
)

// Violation is one row field, or one list item, that breaks its rule.
type Violation struct {
	Field string
	// Index is the list item's index, or -1 when the violation is the
	// whole field.
	Index int
	// Value is the offending value: the field's, or the list item's.
	Value Value
	Rule  Rule
	// Accepted is the closed set the value must come from, or nil when the
	// rule has none.
	Accepted []string
}

// ValidateRow checks row's built-in fields and the fields schema declares,
// returning each failing field or list item as a Violation: built-in fields
// first in their fixed order, then schema fields in schema order. Fields the
// schema does not declare are never violations.
func ValidateRow(row Row, schema Schema) []Violation {
	var vs []Violation
	for _, name := range builtinFields() {
		v, ok := row[name]
		if !ok {
			continue
		}
		switch name {
		case FieldCreated, FieldChanged:
			vs = appendString(vs, name, v, nil, func(s string) Rule {
				if !isTimestamp(s) {
					return RuleTimestamp
				}
				return ""
			})
		case FieldOrder:
			vs = appendString(vs, name, v, nil, func(s string) Rule {
				if !orderkey.Valid(s) {
					return RuleOrderKey
				}
				return ""
			})
		case FieldAliases:
			vs = appendList(vs, name, v, nil, nil)
		}
	}
	for _, f := range schema {
		v, ok := row[f.Name]
		if !ok {
			continue
		}
		switch f.Type {
		case FieldText:
			vs = appendString(vs, f.Name, v, nil, nil)
		case FieldEnum:
			accepted := f.Values
			if accepted == nil {
				accepted = []string{}
			}
			vs = appendString(vs, f.Name, v, accepted, nil)
		case FieldList:
			vs = appendList(vs, f.Name, v, f.Values, nil)
		case FieldRelation:
			vs = appendList(vs, f.Name, v, nil, func(s string) Rule {
				if !docaddress.IsID(s) {
					return RuleIDShape
				}
				return ""
			})
		default:
			vs = append(vs, Violation{Field: f.Name, Index: -1, Value: v, Rule: RuleShape})
		}
	}
	return vs
}

// isTimestamp accepts RFC 3339 with a zone, Z or a numeric offset, with an
// uppercase T and Z. The shape is checked before time.Parse, which also
// accepts a one-digit hour and an offset hour above 23.
func isTimestamp(s string) bool {
	const head = "dddd-dd-ddTdd:dd:dd"
	if len(s) <= len(head) || !matchShape(s[:len(head)], head) {
		return false
	}
	zone := s[len(head):]
	if zone[0] == '.' {
		i := 1
		for i < len(zone) && zone[i] >= '0' && zone[i] <= '9' {
			i++
		}
		if i == 1 {
			return false
		}
		zone = zone[i:]
	}
	if zone != "Z" && (len(zone) != 6 || (zone[0] != '+' && zone[0] != '-') ||
		!matchShape(zone[1:], "dd:dd") || zone[1:3] > "23" || zone[4:6] > "59") {
		return false
	}
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

// matchShape reports whether s matches shape, where d in shape is any ASCII
// digit and every other byte matches itself.
func matchShape(s, shape string) bool {
	if len(s) != len(shape) {
		return false
	}
	for i := range len(shape) {
		if shape[i] == 'd' {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		} else if s[i] != shape[i] {
			return false
		}
	}
	return true
}

// appendString checks a field that holds one string, from accepted when it
// is not nil, and passing check when it is not nil.
func appendString(vs []Violation, name string, v Value, accepted []string, check func(string) Rule) []Violation {
	s, ok := v.Text()
	if !ok {
		return append(vs, Violation{Field: name, Index: -1, Value: v, Rule: RuleShape})
	}
	if rule, acc := checkString(s, accepted, check); rule != "" {
		return append(vs, Violation{Field: name, Index: -1, Value: v, Rule: rule, Accepted: acc})
	}
	return vs
}

// appendList checks a field that holds a list of strings, each item free of
// list separators, from accepted when it is not nil, and passing check when
// it is not nil.
func appendList(vs []Violation, name string, v Value, accepted []string, check func(string) Rule) []Violation {
	if v.Kind() != KindList {
		return append(vs, Violation{Field: name, Index: -1, Value: v, Rule: RuleShape})
	}
	for i, it := range v.items {
		s, ok := it.Text()
		if !ok {
			vs = append(vs, Violation{Field: name, Index: i, Value: it, Rule: RuleShape})
			continue
		}
		if hasListSeparator(s) {
			vs = append(vs, Violation{Field: name, Index: i, Value: it, Rule: RuleForbiddenCharacter})
			continue
		}
		if rule, acc := checkString(s, accepted, check); rule != "" {
			vs = append(vs, Violation{Field: name, Index: i, Value: it, Rule: rule, Accepted: acc})
		}
	}
	return vs
}

func checkString(s string, accepted []string, check func(string) Rule) (Rule, []string) {
	if accepted != nil && !slices.Contains(accepted, s) {
		return RuleNotAccepted, slices.Clone(accepted)
	}
	if check != nil {
		return check(s), nil
	}
	return "", nil
}
