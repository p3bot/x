package docformat_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

func TestEncodeConfigRoundTrips(t *testing.T) {
	want, err := docformat.DecodeConfig([]byte(exampleConfig))
	if err != nil {
		t.Fatal(err)
	}
	want.SizeCap = 5 << 10
	want.Policies.Paths["designs/old"] = docformat.PolicyReadonly
	want.Schema = append(want.Schema, docformat.FieldSpec{Name: "import", Type: docformat.FieldList, Values: []string{"a \"b\"\n", "é"}})

	first, err := docformat.EncodeConfig(want)
	if err == nil {
		t.Fatalf("EncodeConfig accepted a list value holding a line feed:\n%s", first)
	}
	want.Schema[len(want.Schema)-1].Values[0] = "a \"b\""
	first, err = docformat.EncodeConfig(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := docformat.DecodeConfig(first)
	if err != nil {
		t.Fatalf("DecodeConfig of\n%s\n%v", first, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("round trip =\n%+v\nwant\n%+v", got, want)
	}
	for range 10 {
		if again, err := docformat.EncodeConfig(want); err != nil || string(again) != string(first) {
			t.Fatalf("EncodeConfig is not deterministic: %v\n%s\n%s", err, first, again)
		}
	}
}

func TestEncodeConfigMinimal(t *testing.T) {
	for _, schema := range []docformat.Schema{nil, {}} {
		b, err := docformat.EncodeConfig(docformat.Config{Name: "kb", SizeCap: docformat.DefaultSizeCap, Schema: schema})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(b), "name: \"kb\"\nfields: {}\n"; got != want {
			t.Errorf("EncodeConfig = %q, want %q", got, want)
		}
	}
}

func TestEncodeConfigRefusesWhatDecodeRefuses(t *testing.T) {
	field := func(f docformat.FieldSpec) docformat.Config {
		return docformat.Config{Name: "kb", Schema: docformat.Schema{f}}
	}
	for name, tc := range map[string]struct {
		cfg  docformat.Config
		want string
	}{
		"store name":    {docformat.Config{Name: "Not OK"}, "name"},
		"driver":        {docformat.Config{Name: "kb", Driver: "ftp"}, "driver"},
		"reserved name": {field(docformat.FieldSpec{Name: "title", Type: docformat.FieldText}), "reserved"},
		"no type":       {field(docformat.FieldSpec{Name: "status"}), "type"},
		"enum values":   {field(docformat.FieldSpec{Name: "status", Type: docformat.FieldEnum}), "values"},
		"duplicate": {docformat.Config{Name: "kb", Schema: docformat.Schema{
			{Name: "a", Type: docformat.FieldText}, {Name: "a", Type: docformat.FieldText},
		}}, "more than once"},
		"policy path": {docformat.Config{Name: "kb", Policies: docformat.Policies{
			Paths: map[string]docformat.Policy{"../x": docformat.PolicyReadonly},
		}}, "directory path"},
	} {
		b, err := docformat.EncodeConfig(tc.cfg)
		var bad *docformat.DecodeError
		if !errors.As(err, &bad) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: EncodeConfig = %q, %v; want a DecodeError naming %q", name, b, err, tc.want)
		}
	}
	for name, cfg := range map[string]docformat.Config{
		"size cap": {Name: "kb", SizeCap: 1000},
		"utf-8":    field(docformat.FieldSpec{Name: "status", Type: docformat.FieldEnum, Values: []string{"a\xff"}}),
	} {
		if b, err := docformat.EncodeConfig(cfg); err == nil {
			t.Errorf("%s: EncodeConfig = %q, want an error", name, b)
		}
	}
}
