package docformat

import (
	"strings"
	"testing"
)

// The test is internal because a struct Value with a bad string or field name
// cannot be built through the exported constructors or DecodeRow.
func TestEncodeRowUTF8(t *testing.T) {
	const bad = "a\xffb"
	nested := func(f Field) Value {
		return Value{kind: KindList, items: []Value{{kind: KindStruct, fields: []Field{f}}}}
	}
	for name, row := range map[string]Row{
		"string":            {"s": StringValue(bad)},
		"list item":         {"s": StringListValue("ok", bad)},
		"field name":        {bad: StringValue("ok")},
		"nested string":     {"s": nested(Field{Name: "k", Value: StringValue(bad)})},
		"nested field name": {"s": nested(Field{Name: bad, Value: StringValue("ok")})},
	} {
		t.Run(name, func(t *testing.T) {
			b, err := EncodeRow(row, nil)
			if err == nil || !strings.Contains(err.Error(), "not valid UTF-8") {
				t.Fatalf("EncodeRow = %q, %v; want an invalid UTF-8 error", b, err)
			}
		})
	}

	row := Row{"é": StringValue("é\x00�")}
	b, err := EncodeRow(row, nil)
	if err != nil {
		t.Fatalf("EncodeRow of valid UTF-8: %v", err)
	}
	again, err := DecodeRow(b)
	if err != nil || !again["é"].Equal(row["é"]) {
		t.Fatalf("round trip of %q = %v, %v", b, again, err)
	}
}
