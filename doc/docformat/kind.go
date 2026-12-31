package docformat

import (
	"slices"
	"strings"

	"github.com/p3bot/x/doc/docaddress"
)

// ConfigFormat is the format that every config.cue declares, which tells a store
// from another program's file of that name.
const ConfigFormat = "docstore"

// Syntax is the language of a store's documents. Every rule that depends on the
// language follows from it.
type Syntax string

// The syntaxes.
const (
	// SyntaxMarkdown is markdown. A document's title is its first level-one
	// heading.
	SyntaxMarkdown Syntax = "markdown"
	// SyntaxPlain is any other text. A document has no title.
	SyntaxPlain Syntax = "plain"
)

// StoreKind is what a store holds: documents of one name, extension, and syntax.
// The zero StoreKind is no kind.
type StoreKind struct {
	// Name is what a tool knows its own stores by, such as document, ticket, or
	// script.
	Name      string
	Extension Extension
	Syntax    Syntax
}

// Check returns why k is not a kind that a config.cue can declare, or nil.
func (k StoreKind) Check() error {
	var ps problems
	k.check(&ps)
	if len(ps) == 0 {
		return nil
	}
	return &DecodeError{File: "kind", Problems: ps}
}

func (k StoreKind) check(ps *problems) {
	if err := docaddress.CheckName(k.Name); err != nil {
		ps.add("kind.name", "%v", err)
	}
	if x := string(k.Extension); x != "" {
		ext, dotted := strings.CutPrefix(x, ".")
		if !dotted || ext == "" || len(ext) > docaddress.ExtensionMax ||
			strings.ContainsFunc(ext, func(r rune) bool { return r > 0x7f || !isLowerAlnum(byte(r)) }) {
			ps.add("kind.extension", "want one extension with its dot, of 1 to %d lowercase letters or digits, such as \".md\", or \"\" for none, got %q",
				docaddress.ExtensionMax, x)
		}
	}
	if k.Syntax != SyntaxMarkdown && k.Syntax != SyntaxPlain {
		ps.add("kind.syntax", "want %q or %q, got %q", SyntaxMarkdown, SyntaxPlain, string(k.Syntax))
	}
}

// String returns k as config.cue can spell it on one line.
func (k StoreKind) String() string { return k.value().String() }

func (k StoreKind) value() Value {
	return Value{kind: KindStruct, fields: []Field{
		{Name: "name", Value: StringValue(k.Name)},
		{Name: "extension", Value: StringValue(string(k.Extension))},
		{Name: "syntax", Value: StringValue(string(k.Syntax))},
	}}
}

// DecodeKind decodes the kind that a config.cue declares, also from one that
// DecodeConfig refuses for another reason. It fails, with a *DecodeError, when
// src is not CUE, or its kind is missing, declared twice, or not whole and valid.
func DecodeKind(src []byte) (StoreKind, error) {
	fields, others, err := parseFields(ConfigFile, src)
	if err != nil {
		return StoreKind{}, err
	}
	var ps problems
	for _, p := range others {
		if p.Path == "kind" || strings.HasPrefix(p.Path, "kind.") || strings.HasPrefix(p.Path, "kind[") {
			ps = append(ps, p)
		}
	}
	var kind StoreKind
	i := slices.IndexFunc(fields, func(f Field) bool { return f.Name == "kind" })
	switch {
	case i >= 0:
		kind = decodeStoreKind(&ps, fields[i].Value)
	case len(ps) == 0:
		ps.add("kind", "required")
	}
	if len(ps) > 0 {
		return StoreKind{}, &DecodeError{File: ConfigFile, Problems: ps}
	}
	return kind, nil
}

func decodeStoreKind(ps *problems, v Value) StoreKind {
	if v.Kind() != KindStruct {
		ps.add("kind", "want a struct, got %s", v.Kind())
		return StoreKind{}
	}
	n := len(*ps)
	texts := map[string]string{}
	for _, f := range v.fields {
		path := joinPath("kind", f.Name)
		switch f.Name {
		case "name", "extension", "syntax":
			s, ok := f.Value.Text()
			if !ok {
				ps.add(path, "want a string, got %s", f.Value.Kind())
			}
			texts[f.Name] = s
		default:
			ps.add(path, "unknown key")
		}
	}
	for _, name := range []string{"name", "extension", "syntax"} {
		if _, ok := texts[name]; !ok {
			ps.add(joinPath("kind", name), "required")
		}
	}
	k := StoreKind{Name: texts["name"], Extension: Extension(texts["extension"]), Syntax: Syntax(texts["syntax"])}
	if len(*ps) == n {
		k.check(ps)
	}
	if len(*ps) > n {
		return StoreKind{}
	}
	return k
}

// Identity is what a config.cue says of whose it is.
type Identity struct {
	// Store reports that its format is ConfigFormat. Without that it is another
	// program's file.
	Store bool
	// Name is the store name that it declares, or "" when it declares none that a
	// store can have, or declares it twice.
	Name string
}

// DecodeIdentity decodes the identity of a config.cue, also of one that
// DecodeConfig refuses. It fails, with a *DecodeError, only when src is not CUE.
func DecodeIdentity(src []byte) (Identity, error) {
	fields, others, err := parseFields(ConfigFile, src)
	if err != nil {
		return Identity{}, err
	}
	var id Identity
	for _, f := range fields {
		text, ok := f.Value.Text()
		if !ok {
			continue
		}
		switch f.Name {
		case "format":
			id.Store = text == ConfigFormat
		case "name":
			if docaddress.CheckStoreName(text) == nil {
				id.Name = text
			}
		}
	}
	if slices.ContainsFunc(others, func(p Problem) bool { return p.Path == "name" }) {
		id.Name = ""
	}
	return id, nil
}
