package docformat

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"cuelang.org/go/cue/ast"
	cueerrors "cuelang.org/go/cue/errors"
	"cuelang.org/go/cue/format"
	"cuelang.org/go/cue/literal"
	"cuelang.org/go/cue/parser"
	"cuelang.org/go/cue/token"
)

// Kind is the kind of a Value.
type Kind int

// The kinds of a Value. The zero Kind is no value.
const (
	KindString Kind = iota + 1
	KindNumber
	KindBool
	KindNull
	KindList
	KindStruct
)

// String returns the kind's name, such as "string".
func (k Kind) String() string {
	switch k {
	case KindString:
		return "string"
	case KindNumber:
		return "number"
	case KindBool:
		return "bool"
	case KindNull:
		return "null"
	case KindList:
		return "list"
	case KindStruct:
		return "struct"
	}
	return fmt.Sprintf("Kind(%d)", int(k))
}

// Value is one concrete CUE data value: a string, number, bool, null, list,
// or struct. It is immutable, and a struct's fields are sorted by name. The
// zero Value is no value, and EncodeRow refuses it.
type Value struct {
	kind Kind
	// text is a string's contents, or a number's literal as the CUE
	// formatter prints it.
	text string
	// float marks a number lexed as a float rather than an integer, which
	// the formatter prints differently.
	float  bool
	b      bool
	items  []Value
	fields []Field
}

// Field is one field of a struct Value.
type Field struct {
	Name  string
	Value Value
}

// StringValue returns the string s as a Value.
func StringValue(s string) Value { return Value{kind: KindString, text: s} }

// StringListValue returns the list of strings items as a Value.
func StringListValue(items ...string) Value {
	vs := make([]Value, len(items))
	for i, s := range items {
		vs[i] = StringValue(s)
	}
	return Value{kind: KindList, items: vs}
}

// ListValue returns the list of items as a Value.
func ListValue(items ...Value) Value { return Value{kind: KindList, items: slices.Clone(items)} }

// Kind returns v's kind, or 0 for the zero Value.
func (v Value) Kind() Kind { return v.kind }

// Text returns a string Value's contents.
func (v Value) Text() (string, bool) { return v.text, v.kind == KindString }

// Strings returns the items of a list Value whose items are all strings.
func (v Value) Strings() ([]string, bool) {
	if v.kind != KindList {
		return nil, false
	}
	out := make([]string, len(v.items))
	for i, it := range v.items {
		s, ok := it.Text()
		if !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

// Number returns a number Value's literal, such as "-1.5" or "0x10", as
// written or as the CUE formatter normalises it ("1." becomes "1.0").
func (v Value) Number() (string, bool) { return v.text, v.kind == KindNumber }

// Bool returns a bool Value's value.
func (v Value) Bool() (b, ok bool) { return v.b, v.kind == KindBool }

// Items returns a list Value's items, or nil for any other kind.
func (v Value) Items() []Value { return slices.Clone(v.items) }

// Fields returns a struct Value's fields, or nil for any other kind.
func (v Value) Fields() []Field { return slices.Clone(v.fields) }

// Equal reports whether v and o are the same value. A number equals only
// the same literal.
func (v Value) Equal(o Value) bool {
	if v.kind != o.kind || v.text != o.text || v.float != o.float || v.b != o.b ||
		len(v.items) != len(o.items) || len(v.fields) != len(o.fields) {
		return false
	}
	for i := range v.items {
		if !v.items[i].Equal(o.items[i]) {
			return false
		}
	}
	for i := range v.fields {
		if v.fields[i].Name != o.fields[i].Name || !v.fields[i].Value.Equal(o.fields[i].Value) {
			return false
		}
	}
	return true
}

// String returns v as CUE on one line, such as ["a", "b"] or {x: 1}.
func (v Value) String() string {
	var b strings.Builder
	v.writeCUE(&b)
	return b.String()
}

func (v Value) writeCUE(b *strings.Builder) {
	switch v.kind {
	case KindString:
		b.WriteString(literal.String.Quote(v.text))
	case KindNumber:
		b.WriteString(v.text)
	case KindBool:
		b.WriteString(strconv.FormatBool(v.b))
	case KindNull:
		b.WriteString("null")
	case KindList:
		b.WriteByte('[')
		for i, it := range v.items {
			if i > 0 {
				b.WriteString(", ")
			}
			it.writeCUE(b)
		}
		b.WriteByte(']')
	case KindStruct:
		b.WriteByte('{')
		for i, f := range v.fields {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(labelText(f.Name))
			b.WriteString(": ")
			f.Value.writeCUE(b)
		}
		b.WriteByte('}')
	}
}

// needsQuoting reports whether a field name must be written as a quoted
// string to read back as the same regular field. The CUE helper alone misses
// package, import, and try, which the parser takes as syntax when bare.
func needsQuoting(name string) bool {
	switch name {
	case "package", "import", "try":
		return true
	}
	return ast.StringLabelNeedsQuoting(name)
}

// labelText returns a field name as CUE, quoted when needsQuoting says so.
func labelText(name string) string {
	if needsQuoting(name) {
		return literal.String.Quote(name)
	}
	return name
}

// validUTF8 reports whether every string and field name in v is valid UTF-8.
// A number's literal comes only from the parser, so it needs no check.
func (v Value) validUTF8() bool {
	if v.kind == KindString && !utf8.ValidString(v.text) {
		return false
	}
	for _, it := range v.items {
		if !it.validUTF8() {
			return false
		}
	}
	for _, f := range v.fields {
		if !utf8.ValidString(f.Name) || !f.Value.validUTF8() {
			return false
		}
	}
	return true
}

// sorted returns v with the fields of every struct inside it sorted by name.
func (v Value) sorted() Value {
	switch v.kind {
	case KindList:
		items := make([]Value, len(v.items))
		for i, it := range v.items {
			items[i] = it.sorted()
		}
		v.items = items
	case KindStruct:
		fields := make([]Field, len(v.fields))
		for i, f := range v.fields {
			fields[i] = Field{Name: f.Name, Value: f.Value.sorted()}
		}
		slices.SortFunc(fields, func(a, b Field) int { return strings.Compare(a.Name, b.Name) })
		v.fields = fields
	case KindString, KindNumber, KindBool, KindNull:
	}
	return v
}

// DecodeError is a config.cue or row file that failed to decode. Problems
// lists every problem found, in file order.
type DecodeError struct {
	// File names what was decoded, such as "config.cue" or "row".
	File     string
	Problems []Problem
}

// Problem is one reason a file failed to decode.
type Problem struct {
	// Path is the CUE path of the offending field, such as
	// fields.status.values, or empty for the whole file.
	Path    string
	Message string
}

func (p Problem) String() string {
	if p.Path == "" {
		return p.Message
	}
	return p.Path + ": " + p.Message
}

func (e *DecodeError) Error() string {
	msgs := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		msgs[i] = p.String()
	}
	return fmt.Sprintf("invalid %s: %s", e.File, strings.Join(msgs, "; "))
}

// problems collects the problems of one decode.
type problems []Problem

func (ps *problems) add(path, format string, args ...any) {
	*ps = append(*ps, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
}

// syntaxProblems returns one Problem for each error the CUE parser found,
// its message led by line:column. DecodeError already names the file.
func syntaxProblems(err error) []Problem {
	var ps problems
	for _, e := range cueerrors.Errors(err) {
		format, args := e.Msg()
		msg := fmt.Sprintf(format, args...)
		if pos := e.Position(); pos.IsValid() {
			msg = fmt.Sprintf("%d:%d: %s", pos.Line(), pos.Column(), msg)
		}
		ps.add("", "%s", msg)
	}
	return ps
}

// parseData parses src as concrete CUE data: one struct of fields whose
// values are string, number, bool, null, list, and struct literals. Fields
// keep their declaration order. Anything that would make CUE evaluate rather
// than read, and a key declared twice in one struct, is a problem.
func parseData(file string, src []byte) ([]Field, error) {
	fields, ps, err := parseFields(file, src)
	if err != nil {
		return nil, err
	}
	if len(ps) > 0 {
		return nil, &DecodeError{File: file, Problems: ps}
	}
	return fields, nil
}

// parseFields is parseData for a caller that can use the good fields of a file
// beside the problems of the rest. Its error is only that src is not CUE.
func parseFields(file string, src []byte) ([]Field, problems, error) {
	f, err := parser.ParseFile(file, src)
	if err != nil {
		return nil, nil, &DecodeError{File: file, Problems: syntaxProblems(err)}
	}
	var ps problems
	if f.PackageName() != "" {
		ps.add("", "a package clause is not allowed")
	}
	fields := parseDecls(&ps, "", f.Decls)
	return fields, ps, nil
}

func parseDecls(ps *problems, path string, decls []ast.Decl) []Field {
	var fields []Field
	seen := make(map[string]bool)
	for _, d := range decls {
		switch d := d.(type) {
		case *ast.Field:
			name, ok := parseLabel(ps, path, d)
			if !ok {
				continue
			}
			fp := joinPath(path, name)
			if seen[name] {
				ps.add(fp, "declared more than once")
				continue
			}
			seen[name] = true
			if v, ok := parseExpr(ps, fp, d.Value); ok {
				fields = append(fields, Field{Name: name, Value: v})
			}
		case *ast.Package:
			// Reported once by parseData.
		case *ast.ImportDecl:
			ps.add(path, "an import is not allowed")
		case *ast.CommentGroup:
		default:
			ps.add(path, "%s is not a field", describeDecl(d))
		}
	}
	return fields
}

func describeDecl(d ast.Decl) string {
	switch d.(type) {
	case *ast.EmbedDecl:
		return "an embedded value"
	case *ast.Comprehension:
		return "a comprehension"
	case *ast.LetClause:
		return "a let clause"
	case *ast.Attribute:
		return "an attribute"
	case *ast.Ellipsis:
		return "an ellipsis"
	}
	return fmt.Sprintf("a %T", d)
}

func parseLabel(ps *problems, path string, f *ast.Field) (string, bool) {
	var name string
	switch l := f.Label.(type) {
	case *ast.Ident:
		name = l.Name
		switch {
		case strings.HasPrefix(name, "#") || strings.HasPrefix(name, "_#"):
			ps.add(joinPath(path, name), "a definition is not allowed")
			return "", false
		case strings.HasPrefix(name, "_"):
			ps.add(joinPath(path, name), "a hidden field is not allowed")
			return "", false
		}
	case *ast.BasicLit:
		n, _, err := ast.LabelName(l)
		if err != nil {
			ps.add(path, "a field label is not a string or identifier")
			return "", false
		}
		name = n
	default:
		ps.add(path, "a field label is not a string or identifier")
		return "", false
	}
	fp := joinPath(path, name)
	switch {
	case f.Constraint == token.OPTION:
		ps.add(fp, "an optional field is not allowed")
	case f.Constraint == token.NOT:
		ps.add(fp, "a required field constraint is not allowed")
	case f.Alias != nil:
		ps.add(fp, "an alias is not allowed")
	case len(f.Attrs) > 0:
		ps.add(fp, "an attribute is not allowed")
	default:
		return name, true
	}
	return "", false
}

func parseExpr(ps *problems, path string, e ast.Expr) (Value, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		return parseLit(ps, path, e, "")
	case *ast.UnaryExpr:
		if lit, ok := e.X.(*ast.BasicLit); ok && e.Op == token.SUB && (lit.Kind == token.INT || lit.Kind == token.FLOAT) {
			return parseLit(ps, path, lit, "-")
		}
		ps.add(path, "an expression is not allowed: want a concrete value")
	case *ast.ListLit:
		items := make([]Value, 0, len(e.Elts))
		ok := true
		for i, el := range e.Elts {
			it, itemOK := parseExpr(ps, fmt.Sprintf("%s[%d]", path, i), el)
			ok = ok && itemOK
			items = append(items, it)
		}
		return Value{kind: KindList, items: items}, ok
	case *ast.StructLit:
		n := len(*ps)
		fields := parseDecls(ps, path, e.Elts)
		return Value{kind: KindStruct, fields: fields}, len(*ps) == n
	case *ast.Ident:
		ps.add(path, "a reference or type (%s) is not allowed: want a concrete value", e.Name)
	case *ast.BinaryExpr:
		if e.Op == token.OR {
			ps.add(path, "a disjunction is not allowed")
		} else {
			ps.add(path, "an expression is not allowed: want a concrete value")
		}
	case *ast.Interpolation:
		ps.add(path, "an interpolation is not allowed")
	case *ast.Comprehension:
		ps.add(path, "a comprehension is not allowed")
	case *ast.Ellipsis:
		ps.add(path, "an ellipsis is not allowed")
	default:
		ps.add(path, "an expression is not allowed: want a concrete value")
	}
	return Value{}, false
}

func parseLit(ps *problems, path string, lit *ast.BasicLit, sign string) (Value, bool) {
	switch lit.Kind { //nolint:exhaustive // every other token is not a literal value
	case token.STRING:
		if strings.HasPrefix(strings.TrimLeft(lit.Value, "#"), "'") {
			ps.add(path, "a bytes literal is not allowed")
			return Value{}, false
		}
		s, err := literal.Unquote(lit.Value)
		if err != nil {
			ps.add(path, "invalid string: %v", err)
			return Value{}, false
		}
		return StringValue(s), true
	case token.INT, token.FLOAT:
		n := &ast.BasicLit{Kind: lit.Kind, Value: lit.Value}
		b, err := format.Node(n)
		if err != nil {
			ps.add(path, "invalid number %s: %v", lit.Value, err)
			return Value{}, false
		}
		return Value{kind: KindNumber, text: sign + string(b), float: lit.Kind == token.FLOAT}, true
	case token.TRUE, token.FALSE:
		return Value{kind: KindBool, b: lit.Kind == token.TRUE}, true
	case token.NULL:
		return Value{kind: KindNull}, true
	}
	ps.add(path, "%s is not a concrete value", lit.Value)
	return Value{}, false
}

func joinPath(path, name string) string {
	if path == "" {
		return labelText(name)
	}
	return path + "." + labelText(name)
}

// formatFields writes fields, in the order given, as a CUE file.
func formatFields(fields []Field) ([]byte, error) {
	decls := make([]ast.Decl, len(fields))
	for i, f := range fields {
		decls[i] = fieldNode(f)
	}
	return format.Node(&ast.File{Decls: decls})
}

func fieldNode(f Field) *ast.Field {
	var label ast.Label = ast.NewIdent(f.Name)
	if needsQuoting(f.Name) {
		label = ast.NewString(f.Name)
	}
	return &ast.Field{Label: label, Value: exprNode(f.Value)}
}

func exprNode(v Value) ast.Expr {
	switch v.kind {
	case KindString:
		return ast.NewString(v.text)
	case KindNumber:
		lit, neg := strings.CutPrefix(v.text, "-")
		kind := token.INT
		if v.float {
			kind = token.FLOAT
		}
		n := &ast.BasicLit{Kind: kind, Value: lit}
		if neg {
			return &ast.UnaryExpr{Op: token.SUB, X: n}
		}
		return n
	case KindBool:
		return ast.NewBool(v.b)
	case KindNull:
		return ast.NewNull()
	case KindList:
		items := make([]ast.Expr, len(v.items))
		for i, it := range v.items {
			items[i] = exprNode(it)
		}
		return ast.NewList(items...)
	case KindStruct:
		decls := make([]ast.Decl, len(v.fields))
		for i, f := range v.fields {
			decls[i] = fieldNode(f)
		}
		return &ast.StructLit{Elts: decls}
	}
	return nil
}
