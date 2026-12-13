package docformat_test

import (
	"bytes"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

var testSchema = docformat.Schema{
	{Name: "status", Type: docformat.FieldEnum, Values: []string{"draft", "accepted", "superseded"}},
	{Name: "summary", Type: docformat.FieldText},
	{Name: "tags", Type: docformat.FieldList},
	{Name: "related", Type: docformat.FieldRelation},
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/rows/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func encode(t *testing.T, row docformat.Row, schema docformat.Schema) []byte {
	t.Helper()
	b, err := docformat.EncodeRow(row, schema)
	if err != nil {
		t.Fatalf("EncodeRow: %v", err)
	}
	return b
}

func decode(t *testing.T, src string) docformat.Row {
	t.Helper()
	row, err := docformat.DecodeRow([]byte(src))
	if err != nil {
		t.Fatalf("DecodeRow(%q): %v", src, err)
	}
	return row
}

func TestRowGoldenRoundTrip(t *testing.T) {
	canonical := readFixture(t, "canonical.cue")
	row, err := docformat.DecodeRow(canonical)
	if err != nil {
		t.Fatalf("DecodeRow: %v", err)
	}
	if got := encode(t, row, testSchema); !bytes.Equal(got, canonical) {
		t.Fatalf("canonical row re-encodes as\n%s\nwant\n%s", got, canonical)
	}
	if vs := docformat.ValidateRow(row, testSchema); len(vs) != 0 {
		t.Errorf("canonical row has violations %+v", vs)
	}
}

func TestRowGoldenNormalises(t *testing.T) {
	row, err := docformat.DecodeRow(readFixture(t, "unordered.cue"))
	if err != nil {
		t.Fatalf("DecodeRow: %v", err)
	}
	want := readFixture(t, "canonical.cue")
	for range 3 {
		if got := encode(t, row, testSchema); !bytes.Equal(got, want) {
			t.Fatalf("unordered row encodes as\n%s\nwant\n%s", got, want)
		}
	}
}

func TestRowUndeclaredFieldOrder(t *testing.T) {
	row := decode(t, "zeta: 1\nalpha: {nested: true}\nstatus: \"draft\"\n")
	got := string(encode(t, row, testSchema))
	want := "status: \"draft\"\nalpha: {\n\tnested: true\n}\nzeta: 1\n"
	if got != want {
		t.Fatalf("encoded\n%s\nwant\n%s", got, want)
	}
	if n, _ := row["zeta"].Number(); n != "1" {
		t.Errorf("zeta = %v", row["zeta"])
	}
	if f := row["alpha"].Fields(); len(f) != 1 || f[0].Name != "nested" {
		t.Errorf("alpha = %v", row["alpha"])
	} else if b, ok := f[0].Value.Bool(); !ok || !b {
		t.Errorf("alpha.nested = %v", f[0].Value)
	}
}

func TestRowSchemaChangeKeepsFields(t *testing.T) {
	canonical := readFixture(t, "canonical.cue")
	row, err := docformat.DecodeRow(canonical)
	if err != nil {
		t.Fatal(err)
	}
	// An older writer with no schema keeps every field, ordered as undeclared.
	bare := encode(t, row, nil)
	again, err := docformat.DecodeRow(bare)
	if err != nil {
		t.Fatal(err)
	}
	if !rowsEqual(row, again) {
		t.Fatalf("schema-less round trip lost data:\n%s", bare)
	}
	if got := encode(t, again, testSchema); !bytes.Equal(got, canonical) {
		t.Fatalf("re-encoding with the schema gives\n%s", got)
	}
}

func TestRowNewerBuiltinKept(t *testing.T) {
	row := decode(t, "created: \"2026-11-08T09:47:30Z\"\nexpires: \"2027-01-01T00:00:00Z\"\n")
	got := string(encode(t, row, testSchema))
	if want := "created: \"2026-11-08T09:47:30Z\"\nexpires: \"2027-01-01T00:00:00Z\"\n"; got != want {
		t.Fatalf("encoded %q, want %q", got, want)
	}
	if vs := docformat.ValidateRow(row, testSchema); len(vs) != 0 {
		t.Errorf("violations %+v", vs)
	}
}

func TestRowLabels(t *testing.T) {
	row := docformat.Row{
		"#def":  docformat.StringValue("d"),
		"_hid":  docformat.StringValue("h"),
		"x-y":   docformat.StringValue("q"),
		"true":  docformat.StringValue("t"),
		"if":    docformat.StringValue("i"),
		"a b":   docformat.StringValue("s"),
		"é":     docformat.StringValue("u"),
		"":      docformat.StringValue("e"),
		"$name": docformat.StringValue("n"),
	}
	b := encode(t, row, nil)
	again, err := docformat.DecodeRow(b)
	if err != nil {
		t.Fatalf("DecodeRow of\n%s: %v", b, err)
	}
	if !rowsEqual(row, again) {
		t.Fatalf("labels did not round-trip:\n%s", b)
	}
}

func TestEncodeRowZeroValue(t *testing.T) {
	if _, err := docformat.EncodeRow(docformat.Row{"status": {}}, testSchema); err == nil {
		t.Fatal("EncodeRow accepted a zero Value")
	}
}

func TestEncodeRowEmpty(t *testing.T) {
	if got := encode(t, docformat.Row{}, testSchema); string(got) != "\n" {
		t.Fatalf("empty row encodes as %q, want format.Node's empty file", got)
	}
	if row := decode(t, "// nothing\n"); len(row) != 0 {
		t.Fatalf("empty file decodes as %v", row)
	}
}

func TestDecodeRowNotData(t *testing.T) {
	for _, src := range []string{
		"package row\n",
		"import \"time\"\n",
		"#x: 1\n",
		"_x: 1\n",
		"x?: 1\n",
		"x: y\ny: 1\n",
		"x: string\n",
		"x: 1 | 2\n",
		"x: [for y in [1] {y}]\n",
		"x: 1\nx: 1\n",
		"x: {a: 1}\nx: {b: 2}\n",
		"x: 'bytes'\n",
		"x: \"\\(1)\"\n",
		"x: -true\n",
		"x: !true\n",
		"[\"a\"]\n",
		"x: \"unterminated\n",
	} {
		_, err := docformat.DecodeRow([]byte(src))
		de, ok := errors.AsType[*docformat.DecodeError](err)
		if !ok {
			t.Errorf("DecodeRow(%q) err = %v, want a *DecodeError", src, err)
			continue
		}
		if de.File != "row" || len(de.Problems) == 0 {
			t.Errorf("DecodeRow(%q) = %+v", src, de)
		}
	}
}

func TestValueAccessors(t *testing.T) {
	s := docformat.StringValue("a")
	if got, ok := s.Text(); !ok || got != "a" || s.Kind() != docformat.KindString {
		t.Errorf("StringValue: %v %v", got, ok)
	}
	if _, ok := s.Strings(); ok {
		t.Error("a string is not a list of strings")
	}
	l := docformat.StringListValue("a", "b")
	if got, ok := l.Strings(); !ok || !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("StringListValue.Strings = %v %v", got, ok)
	}
	if _, ok := l.Text(); ok {
		t.Error("a list is not a string")
	}
	items := l.Items()
	items[0] = docformat.StringValue("changed")
	if got, _ := l.Strings(); got[0] != "a" {
		t.Error("Items exposes the Value's storage")
	}
	mixed := decode(t, "x: [\"a\", 1]\n")["x"]
	if _, ok := mixed.Strings(); ok {
		t.Error("a list holding a number is not a list of strings")
	}
	if !l.Equal(docformat.StringListValue("a", "b")) || l.Equal(docformat.StringListValue("b", "a")) || l.Equal(s) {
		t.Error("Equal")
	}
	if got := decode(t, "x: {b: [1, \"s\"], a: null, \"c-d\": false}\n")["x"].String(); got != `{a: null, b: [1, "s"], "c-d": false}` {
		t.Errorf("String = %s", got)
	}
	for k := docformat.KindString; k <= docformat.KindStruct; k++ {
		if strings.HasPrefix(k.String(), "Kind(") {
			t.Errorf("kind %d has no name", int(k))
		}
	}
}

func TestValidateRow(t *testing.T) {
	type v struct {
		field    string
		index    int
		rule     docformat.Rule
		accepted []string
	}
	statusValues := []string{"draft", "accepted", "superseded"}
	limited := append(docformat.Schema{{Name: "labels", Type: docformat.FieldList, Values: []string{"a", "b"}}}, testSchema...)
	tests := []struct {
		name   string
		src    string
		schema docformat.Schema
		want   []v
	}{
		{"valid", `created: "2026-11-08T09:47:30+10:00", order: "a0", status: "draft", summary: "a,b", tags: ["kb"], related: ["hm4tq8wz3k"]`, testSchema, nil},
		{"text and enum may hold separators", `summary: "a,b\tc\nd"`, testSchema, nil},
		{"enum not accepted", `status: "bogus"`, testSchema, []v{{"status", -1, docformat.RuleNotAccepted, statusValues}}},
		{"enum nil values", `status: "nope"`, docformat.Schema{{Name: "status", Type: docformat.FieldEnum}}, []v{{"status", -1, docformat.RuleNotAccepted, []string{}}}},
		{"enum empty values", `status: "nope"`, docformat.Schema{{Name: "status", Type: docformat.FieldEnum, Values: []string{}}}, []v{{"status", -1, docformat.RuleNotAccepted, []string{}}}},
		{"unknown type", `status: "nope"`, docformat.Schema{{Name: "status", Type: "date"}}, []v{{"status", -1, docformat.RuleShape, nil}}},
		{"enum wrong shape", `status: ["draft"]`, testSchema, []v{{"status", -1, docformat.RuleShape, nil}}},
		{"relation list", `related: ["hm4tq8wz3k"]`, testSchema, nil},
		{"relation scalar", `related: "hm4tq8wz3k"`, testSchema, []v{{"related", -1, docformat.RuleShape, nil}}},
		{"relation bad id", `related: ["hm4tq8wz3k", "HM4TQ8WZ3K", "x"]`, testSchema, []v{
			{"related", 1, docformat.RuleIDShape, nil}, {"related", 2, docformat.RuleIDShape, nil},
		}},
		{"list scalar", `tags: "kb"`, testSchema, []v{{"tags", -1, docformat.RuleShape, nil}}},
		{"list comma", `tags: ["a,b"]`, testSchema, []v{{"tags", 0, docformat.RuleForbiddenCharacter, nil}}},
		{"list tab cr lf", `tags: ["ok", "a\tb", "a\rb", "a\nb"]`, testSchema, []v{
			{"tags", 1, docformat.RuleForbiddenCharacter, nil},
			{"tags", 2, docformat.RuleForbiddenCharacter, nil},
			{"tags", 3, docformat.RuleForbiddenCharacter, nil},
		}},
		{"list item not string", `tags: ["a", 1, {x: 1}]`, testSchema, []v{
			{"tags", 1, docformat.RuleShape, nil}, {"tags", 2, docformat.RuleShape, nil},
		}},
		{"list limited", `labels: ["a", "c", "b"]`, limited, []v{{"labels", 1, docformat.RuleNotAccepted, []string{"a", "b"}}}},
		{"text wrong shape", `summary: ["a"]`, testSchema, []v{{"summary", -1, docformat.RuleShape, nil}}},
		{"text number", `summary: 1`, testSchema, []v{{"summary", -1, docformat.RuleShape, nil}}},
		{"created not a timestamp", `created: "yesterday"`, testSchema, []v{{"created", -1, docformat.RuleTimestamp, nil}}},
		{"created no zone", `created: "2026-11-08T09:47:30"`, testSchema, []v{{"created", -1, docformat.RuleTimestamp, nil}}},
		{"changed not a string", `changed: 1`, testSchema, []v{{"changed", -1, docformat.RuleShape, nil}}},
		{"order bad key", `order: "!!"`, testSchema, []v{{"order", -1, docformat.RuleOrderKey, nil}}},
		{"order not a string", `order: ["a0"]`, testSchema, []v{{"order", -1, docformat.RuleShape, nil}}},
		{"aliases scalar", `aliases: "x-j4p8"`, testSchema, []v{{"aliases", -1, docformat.RuleShape, nil}}},
		{"aliases comma", `aliases: ["x-j4p8", "a,b", 3]`, testSchema, []v{
			{"aliases", 1, docformat.RuleForbiddenCharacter, nil}, {"aliases", 2, docformat.RuleShape, nil},
		}},
		{"undeclared never violates", `zeta: "!!", tags: ["ok"], extra: [1, 2]`, testSchema, nil},
		{"undeclared without schema", `status: "bogus", tags: "x"`, nil, nil},
		{"order of violations", `tags: "x", order: "!!", status: "bogus", created: "no"`, testSchema, []v{
			{"created", -1, docformat.RuleTimestamp, nil},
			{"order", -1, docformat.RuleOrderKey, nil},
			{"status", -1, docformat.RuleNotAccepted, statusValues},
			{"tags", -1, docformat.RuleShape, nil},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := decode(t, tt.src)
			got := docformat.ValidateRow(row, tt.schema)
			if len(got) != len(tt.want) {
				t.Fatalf("violations %+v, want %+v", got, tt.want)
			}
			for i, w := range tt.want {
				g := got[i]
				if g.Field != w.field || g.Index != w.index || g.Rule != w.rule || !reflect.DeepEqual(g.Accepted, w.accepted) {
					t.Errorf("violation %d = %+v, want %+v", i, g, w)
				}
				want := row[w.field]
				if w.index >= 0 {
					want = want.Items()[w.index]
				}
				if !g.Value.Equal(want) {
					t.Errorf("violation %d value = %v, want %v", i, g.Value, want)
				}
			}
		})
	}
}

func TestRowNumbers(t *testing.T) {
	row := decode(t, "a: 1.\nc: -.5E3\nd: 0x1F\ne: 1Ki\nf: 1.5\n")
	want := map[string]string{"a": "1.0", "c": "-0.5e3", "d": "0x1F", "e": "1Ki", "f": "1.5"}
	for name, lit := range want {
		if got, ok := row[name].Number(); !ok || got != lit {
			t.Errorf("%s = %q, want %q", name, got, lit)
		}
	}
	b := encode(t, row, nil)
	if want := "a: 1.0\nc: -0.5e3\nd: 0x1F\ne: 1Ki\nf: 1.5\n"; string(b) != want {
		t.Fatalf("encoded\n%s\nwant\n%s", b, want)
	}
	if !rowsEqual(row, decode(t, string(b))) {
		t.Fatal("numbers did not round-trip")
	}
}

func TestValidateRowTimestamps(t *testing.T) {
	tests := []struct {
		ts   string
		want bool
	}{
		{"2026-11-08T09:47:30Z", true},
		{"2026-11-08T09:47:30+10:00", true},
		{"2026-11-08T09:47:30-03:30", true},
		{"2026-11-08T09:47:30.5Z", true},
		{"2026-11-08T09:47:30.123456789+23:59", true},
		{"2026-11-08T09:47:30-00:00", true},
		{"2026-11-08T9:47:30Z", false},
		{"2026-11-08T09:47:30+24:00", false},
		{"2026-11-08T09:47:30+10:60", false},
		{"2026-11-08T09:47:30+1000", false},
		{"2026-11-08T09:47:30+10", false},
		{"2026-11-08T09:47:30", false},
		{"2026-11-08T09:47:30.Z", false},
		{"2026-11-08T09:47:30z", false},
		{"2026-11-08t09:47:30Z", false},
		{"2026-11-08 09:47:30Z", false},
		{"2026-02-30T09:47:30Z", false},
		{"2026-11-08T24:00:00Z", false},
		{"2026-11-08T09:61:00Z", false},
		{"26-11-08T09:47:30Z", false},
		{"", false},
	}
	for _, tt := range tests {
		vs := docformat.ValidateRow(docformat.Row{"created": docformat.StringValue(tt.ts)}, nil)
		if got := len(vs) == 0; got != tt.want {
			t.Errorf("created %q valid = %v, want %v (%+v)", tt.ts, got, tt.want, vs)
		}
		if !tt.want && len(vs) == 1 && vs[0].Rule != docformat.RuleTimestamp {
			t.Errorf("created %q rule = %q, want timestamp", tt.ts, vs[0].Rule)
		}
	}
}

func TestValidateRowAcceptedIsACopy(t *testing.T) {
	schema := docformat.Schema{{Name: "status", Type: docformat.FieldEnum, Values: []string{"a"}}}
	vs := docformat.ValidateRow(docformat.Row{"status": docformat.StringValue("b")}, schema)
	vs[0].Accepted[0] = "changed"
	if schema[0].Values[0] != "a" {
		t.Fatal("Violation.Accepted aliases the schema")
	}
}

func rowsEqual(a, b docformat.Row) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || !v.Equal(w) {
			return false
		}
	}
	return true
}

func FuzzRowRoundTrip(f *testing.F) {
	f.Add(readFixtureF(f, "canonical.cue"))
	f.Add(readFixtureF(f, "unordered.cue"))
	f.Add([]byte("x: {b: [1, {z: 2, a: -3.5e2}], a: null}\n\"#d\": 0x1F\n"))
	f.Fuzz(func(t *testing.T, src []byte) {
		row, err := docformat.DecodeRow(src)
		if err != nil {
			if _, ok := errors.AsType[*docformat.DecodeError](err); !ok {
				t.Fatalf("DecodeRow err = %v (%T), want a *DecodeError", err, err)
			}
			return
		}
		first, err := docformat.EncodeRow(row, testSchema)
		if err != nil {
			t.Fatalf("EncodeRow of a decoded row: %v", err)
		}
		again, err := docformat.DecodeRow(first)
		if err != nil {
			t.Fatalf("DecodeRow of encoded\n%s: %v", first, err)
		}
		if !rowsEqual(row, again) {
			t.Fatalf("round trip changed the row:\n%s", first)
		}
		second, err := docformat.EncodeRow(again, testSchema)
		if err != nil || !bytes.Equal(first, second) {
			t.Fatalf("encoding not stable:\n%s\nthen\n%s (%v)", first, second, err)
		}
		docformat.ValidateRow(row, testSchema)
	})
}

func readFixtureF(f *testing.F, name string) []byte {
	f.Helper()
	b, err := os.ReadFile("testdata/rows/" + name)
	if err != nil {
		f.Fatal(err)
	}
	return b
}

func TestRowFieldsKeepFileOrder(t *testing.T) {
	src := []byte("zeta: 1\nstatus: \"draft\"\ncreated: \"x\"\nalpha: {b: 1, a: 2}\n")
	got, err := docformat.RowFields(src)
	if err != nil {
		t.Fatal(err)
	}
	row := decode(t, string(src))
	var names []string
	for _, f := range got {
		names = append(names, f.Name)
		if !f.Value.Equal(row[f.Name]) {
			t.Errorf("%s = %s, DecodeRow has %s", f.Name, f.Value, row[f.Name])
		}
	}
	if want := []string{"zeta", "status", "created", "alpha"}; !reflect.DeepEqual(names, want) {
		t.Errorf("fields = %v, want %v", names, want)
	}
	if _, err := docformat.RowFields([]byte("status: ")); err == nil {
		t.Error("a malformed row decoded")
	}
}

func TestListValueIsACopy(t *testing.T) {
	items := []docformat.Value{docformat.StringValue("a"), docformat.StringValue("b")}
	v := docformat.ListValue(items...)
	items[0] = docformat.StringValue("z")
	if !v.Equal(docformat.StringListValue("a", "b")) {
		t.Errorf("list = %s", v)
	}
}
