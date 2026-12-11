package docformat_test

import (
	"testing"

	"cuelang.org/go/cue/token"

	"github.com/p3bot/x/doc/docformat"
)

// cueKeywords returns every token the CUE scanner treats as a keyword, so a
// CUE upgrade that adds one is covered, and the words that are syntax only by
// position.
func cueKeywords() []string {
	words := []string{"package", "import", "else", "fallback", "otherwise", "func", "self"}
	for tok := token.Token(0); tok < 256; tok++ {
		if tok.IsKeyword() {
			words = append(words, tok.String())
		}
	}
	return words
}

func TestKeywordFieldNames(t *testing.T) {
	one := docformat.StringValue("x")
	for _, word := range cueKeywords() {
		t.Run(word, func(t *testing.T) {
			nested, err := docformat.DecodeRow([]byte(`v: {"` + word + `": "x", z: [{"` + word + `": "x"}]}`))
			if err != nil {
				t.Fatalf("DecodeRow of a quoted nested field: %v", err)
			}
			rows := map[string]docformat.Row{
				"first":  {word: one},
				"later":  {docformat.FieldCreated: one, word: one},
				"nested": nested,
			}
			for pos, row := range rows {
				checkRoundTrip(t, pos, row, nil)
			}

			cfg, err := docformat.DecodeConfig([]byte(`name: "kb", fields: {"` + word + `": {type: "text"}}`))
			if err != nil {
				t.Fatalf("DecodeConfig: %v", err)
			}
			checkRoundTrip(t, "schema", docformat.Row{word: one}, cfg.Schema)

			// The one-line form must read back too.
			printed, err := docformat.DecodeRow([]byte("v: " + nested["v"].String()))
			if err != nil || !printed["v"].Equal(nested["v"]) {
				t.Errorf("String() = %s does not read back: %v", nested["v"], err)
			}
		})
	}
}

func checkRoundTrip(t *testing.T, pos string, row docformat.Row, schema docformat.Schema) {
	t.Helper()
	b, err := docformat.EncodeRow(row, schema)
	if err != nil {
		t.Fatalf("%s: EncodeRow: %v", pos, err)
	}
	again, err := docformat.DecodeRow(b)
	if err != nil {
		t.Fatalf("%s: DecodeRow of encoded\n%s: %v", pos, b, err)
	}
	if !rowsEqual(row, again) {
		t.Errorf("%s: round trip changed the row:\n%s", pos, b)
	}
}
