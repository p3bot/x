package docformat

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/p3bot/x/doc/docaddress"
)

// ErrInvalidDir is the error Resolve returns when dir contains an empty
// segment, ".", or "..".
var ErrInvalidDir = errors.New("not a store directory")

// DefaultSizeCap is the attachment size cap, in bytes, of a config.cue that
// sets none: 20 MiB.
const DefaultSizeCap int64 = 20 << 20

// Driver is the lock driver a store config names.
type Driver string

// The drivers config.cue accepts. A config that names none has the empty
// Driver, and the caller chooses by host.
const (
	DriverGitHubAPI Driver = "github-api"
)

// Policy is a lock policy.
type Policy string

// The lock policies.
const (
	PolicyExclusive  Policy = "exclusive"
	PolicyOptimistic Policy = "optimistic"
	PolicyReadonly   Policy = "readonly"
)

// FieldType is the type of a schema field.
type FieldType string

// The schema field types.
const (
	// FieldText holds one string.
	FieldText FieldType = "text"
	// FieldEnum holds one string from the field's Values.
	FieldEnum FieldType = "enum"
	// FieldList holds a list of strings, from the field's Values when it sets
	// any.
	FieldList FieldType = "list"
	// FieldRelation holds a list of full document ids.
	FieldRelation FieldType = "relation"
)

// Config is a decoded config.cue.
type Config struct {
	// Name is the store's canonical name.
	Name string
	// Kind is what the store holds. It never changes once a store has one.
	Kind StoreKind
	// Driver is the lock driver the config names, or empty.
	Driver Driver
	// SizeCap is the attachment size cap in bytes.
	SizeCap  int64
	Policies Policies
	Schema   Schema
}

// Policies is a store's lock policy settings.
type Policies struct {
	// Default is the store's policy, or empty for exclusive.
	Default Policy
	// Paths maps a directory, relative to the store's, to the policy of the
	// documents under it.
	Paths map[string]Policy
}

// Resolve returns the policy of documents in dir, a slash-separated directory
// relative to the store's ("" for the top). The longest key of Paths that is
// dir or a whole-segment prefix of it wins; with none, Default; with no
// Default, exclusive. A dir other than "" that contains an empty segment,
// ".", or ".." returns an error wrapping ErrInvalidDir and no policy. Any
// other segment is accepted, including one that fails the name grammar, so a
// document under a bad directory name still inherits a legal prefix.
func (p Policies) Resolve(dir string) (Policy, error) {
	if dir != "" {
		for seg := range strings.SplitSeq(dir, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return "", fmt.Errorf("policy of %q: %w", dir, ErrInvalidDir)
			}
		}
	}
	best, bestLen := p.Default, -1
	for prefix, policy := range p.Paths {
		if len(prefix) > bestLen && (dir == prefix || strings.HasPrefix(dir, prefix+"/")) {
			best, bestLen = policy, len(prefix)
		}
	}
	if best == "" {
		return PolicyExclusive, nil
	}
	return best, nil
}

// Schema is a store's row schema: its declared fields in declaration order,
// which is schema order.
type Schema []FieldSpec

// FieldSpec declares one schema field.
type FieldSpec struct {
	Name string
	Type FieldType
	// Values is the closed set of an enum field, or of a list field that
	// limits its items; nil otherwise.
	Values []string
}

// Lookup returns the declaration of the field named name.
func (s Schema) Lookup(name string) (FieldSpec, bool) {
	for _, f := range s {
		if f.Name == name {
			return f, true
		}
	}
	return FieldSpec{}, false
}

// DecodeConfig decodes a config.cue. It is closed at every level: an unknown
// key, field type, or policy value is a problem, never ignored, so a machine
// older than a config refuses to act on a rule it cannot read. Every failure
// is a *DecodeError.
//
// Its format must be ConfigFormat, and it must declare a whole kind. Neither has
// a default.
func DecodeConfig(src []byte) (Config, error) {
	fields, err := parseData(ConfigFile, src)
	if err != nil {
		return Config{}, err
	}
	var ps problems
	cfg := Config{SizeCap: DefaultSizeCap}
	var haveFormat, haveName, haveKind, haveFields bool
	for _, f := range fields {
		switch f.Name {
		case "format":
			haveFormat = true
			if s, ok := f.Value.Text(); !ok || s != ConfigFormat {
				ps.add("format", "want %q, got %s", ConfigFormat, f.Value)
			}
		case "kind":
			haveKind = true
			cfg.Kind = decodeStoreKind(&ps, f.Value)
		case "name":
			haveName = true
			cfg.Name = decodeStoreName(&ps, f.Value)
		case "driver":
			cfg.Driver = decodeDriver(&ps, f.Value)
		case "size_cap":
			cfg.SizeCap = decodeSizeCap(&ps, f.Value)
		case "policy":
			cfg.Policies = decodePolicies(&ps, f.Value)
		case "fields":
			haveFields = true
			cfg.Schema = decodeSchema(&ps, f.Value)
		default:
			ps.add(joinPath("", f.Name), "unknown key")
		}
	}
	if !haveFormat {
		ps.add("format", "required")
	}
	if !haveName {
		ps.add("name", "required")
	}
	if !haveKind {
		ps.add("kind", "required")
	}
	if !haveFields {
		ps.add("fields", "required")
	}
	if len(ps) > 0 {
		return Config{}, &DecodeError{File: ConfigFile, Problems: ps}
	}
	return cfg, nil
}

func decodeStoreName(ps *problems, v Value) string {
	s, ok := v.Text()
	if !ok {
		ps.add("name", "want a string, got %s", v.Kind())
		return ""
	}
	if err := docaddress.CheckStoreName(s); err != nil {
		ps.add("name", "%v", err)
	}
	return s
}

func decodeDriver(ps *problems, v Value) Driver {
	s, ok := v.Text()
	if !ok || Driver(s) != DriverGitHubAPI {
		ps.add("driver", "want %q, got %s", DriverGitHubAPI, v)
		return ""
	}
	return Driver(s)
}

func decodeSizeCap(ps *problems, v Value) int64 {
	s, ok := v.Text()
	if !ok {
		ps.add("size_cap", "want a string such as \"20MiB\", got %s", v)
		return 0
	}
	n, ok := parseSize(s)
	if !ok {
		ps.add("size_cap", "want a positive whole number of KiB, MiB, or GiB, such as \"20MiB\", got %q", s)
	}
	return n
}

// parseSize parses a positive integer with no leading zero immediately
// followed by KiB, MiB, or GiB, into bytes that fit an int64.
func parseSize(s string) (int64, bool) {
	units := []struct {
		suffix string
		bytes  int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}}
	for _, u := range units {
		digits, ok := strings.CutSuffix(s, u.suffix)
		if !ok {
			continue
		}
		if digits == "" || digits[0] == '0' || strings.ContainsFunc(digits, func(r rune) bool { return r < '0' || r > '9' }) {
			return 0, false
		}
		n, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || n > math.MaxInt64/u.bytes {
			return 0, false
		}
		return n * u.bytes, true
	}
	return 0, false
}

func decodePolicy(ps *problems, path string, v Value) Policy {
	if s, ok := v.Text(); ok {
		switch p := Policy(s); p {
		case PolicyExclusive, PolicyOptimistic, PolicyReadonly:
			return p
		}
	}
	ps.add(path, "want %q, %q, or %q, got %s", PolicyExclusive, PolicyOptimistic, PolicyReadonly, v)
	return ""
}

func decodePolicies(ps *problems, v Value) Policies {
	var p Policies
	if v.Kind() != KindStruct {
		ps.add("policy", "want a struct, got %s", v.Kind())
		return p
	}
	for _, f := range v.fields {
		path := joinPath("policy", f.Name)
		switch f.Name {
		case "default":
			p.Default = decodePolicy(ps, path, f.Value)
		case "paths":
			p.Paths = decodePolicyPaths(ps, path, f.Value)
		default:
			ps.add(path, "unknown key")
		}
	}
	return p
}

func decodePolicyPaths(ps *problems, path string, v Value) map[string]Policy {
	if v.Kind() != KindStruct {
		ps.add(path, "want a struct, got %s", v.Kind())
		return nil
	}
	paths := make(map[string]Policy, len(v.fields))
	for _, f := range v.fields {
		fp := joinPath(path, f.Name)
		if err := checkPolicyPath(f.Name); err != nil {
			ps.add(fp, "not a directory path: %v", err)
			continue
		}
		paths[f.Name] = decodePolicy(ps, fp, f.Value)
	}
	return paths
}

// checkPolicyPath accepts one or more directory names joined by "/".
func checkPolicyPath(p string) error {
	for seg := range strings.SplitSeq(p, "/") {
		if err := docaddress.CheckName(seg); err != nil {
			return err
		}
	}
	return nil
}

func decodeSchema(ps *problems, v Value) Schema {
	if v.Kind() != KindStruct {
		ps.add("fields", "want a struct, got %s", v.Kind())
		return nil
	}
	schema := make(Schema, 0, len(v.fields))
	for _, f := range v.fields {
		path := joinPath("fields", f.Name)
		msg := checkFieldName(f.Name)
		if msg != "" {
			ps.add(path, "%s", msg)
		}
		if spec, ok := decodeFieldSpec(ps, path, f); ok && msg == "" {
			schema = append(schema, spec)
		}
	}
	return schema
}

// checkFieldName returns why name cannot be a schema field, or "". A schema
// field may not take a built-in or derived name, the name an attachment is
// listed under, nor a detail key a conflict error uses, so every field stays addressable in output and error details.
func checkFieldName(name string) string {
	if !isSnakeCase(name) {
		return "a field name is snake_case: lowercase letters and digits in underscore-separated words, starting with a letter"
	}
	switch name {
	case FieldCreated, FieldChanged, FieldOrder, FieldAliases,
		"id", "address", "title", "name", "path", "modified", "author",
		"attachment", "fields", "files", "kept", "code", "accepted", "retry_after", "fix":
		return "a reserved name"
	}
	return ""
}

// isSnakeCase matches ^[a-z][a-z0-9]*(_[a-z0-9]+)*$.
func isSnakeCase(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' || s[len(s)-1] == '_' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case isLowerAlnum(c):
		case c == '_' && s[i-1] != '_':
		default:
			return false
		}
	}
	return true
}

func isLowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func decodeFieldSpec(ps *problems, path string, f Field) (FieldSpec, bool) {
	if f.Value.Kind() != KindStruct {
		ps.add(path, "want a struct such as {type: \"text\"}, got %s", f.Value.Kind())
		return FieldSpec{}, false
	}
	n := len(*ps)
	spec := FieldSpec{Name: f.Name}
	var values Value
	var haveType, haveValues bool
	for _, opt := range f.Value.fields {
		op := joinPath(path, opt.Name)
		switch opt.Name {
		case "type":
			haveType = true
			if s, ok := opt.Value.Text(); ok {
				switch t := FieldType(s); t {
				case FieldText, FieldEnum, FieldList, FieldRelation:
					spec.Type = t
					continue
				}
			}
			ps.add(op, "want %q, %q, %q, or %q, got %s", FieldText, FieldEnum, FieldList, FieldRelation, opt.Value)
		case "values":
			haveValues = true
			values = opt.Value
		default:
			ps.add(op, "unknown key")
		}
	}
	if !haveType {
		ps.add(joinPath(path, "type"), "required")
	}
	vp := joinPath(path, "values")
	switch spec.Type {
	case FieldEnum:
		if !haveValues {
			ps.add(vp, "required for an enum field")
			break
		}
		spec.Values = decodeValues(ps, vp, values, false)
	case FieldList:
		if haveValues {
			spec.Values = decodeValues(ps, vp, values, true)
		}
	case FieldText, FieldRelation:
		if haveValues {
			ps.add(vp, "not allowed on a %s field", spec.Type)
		}
	}
	return spec, len(*ps) == n
}

// decodeValues reads a closed value set: a non-empty list of distinct
// strings. A list field's items are joined with commas in tabular output, so
// its values may not hold a list separator.
func decodeValues(ps *problems, path string, v Value, listItems bool) []string {
	ss, ok := v.Strings()
	if !ok {
		ps.add(path, "want a list of strings, got %s", v)
		return nil
	}
	if len(ss) == 0 {
		ps.add(path, "empty")
		return nil
	}
	first := make(map[string]int, len(ss))
	for i, s := range ss {
		item := path + "[" + strconv.Itoa(i) + "]"
		if j, ok := first[s]; ok {
			ps.add(item, "%q repeats values[%d]", s, j)
			continue
		}
		first[s] = i
		if listItems && hasListSeparator(s) {
			ps.add(item, "a list value may not contain a comma, tab, carriage return, or line feed")
		}
	}
	return ss
}

// hasListSeparator reports whether s holds a character that would split a
// comma-joined list column.
func hasListSeparator(s string) bool {
	return strings.ContainsAny(s, ",\t\r\n")
}
