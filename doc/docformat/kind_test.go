package docformat_test

import (
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

func TestDecodeKind(t *testing.T) {
	const kind = `kind: {name: "script", extension: "", syntax: "plain"}`
	want := docformat.StoreKind{Name: "script", Syntax: docformat.SyntaxPlain}
	for name, src := range map[string]string{
		"whole config":      "format: \"docstore\"\nname: \"x\"\n" + kind + "\nfields: {}\n",
		"unknown key":       kind + "\nodd: 1\n",
		"no format or name": kind,
		"other expression":  kind + "\nsize_cap: 1 + 1\n",
		"other duplicate":   kind + "\nname: \"a\"\nname: \"b\"\n",
		"quoted label":      `"kind": {"name": "script", extension: "", syntax: "plain"}`,
	} {
		if got, err := docformat.DecodeKind([]byte(src)); err != nil || got != want {
			t.Errorf("%s: DecodeKind = %v, %v; want %v", name, got, err, want)
		}
	}
	for name, src := range map[string]string{
		"missing":         "name: \"x\"\n",
		"syntax":          kind + "\nname: \"x\n",
		"twice":           kind + "\n" + kind,
		"not a struct":    `kind: "script"`,
		"no name":         `kind: {extension: "", syntax: "plain"}`,
		"no extension":    `kind: {name: "script", syntax: "plain"}`,
		"no syntax":       `kind: {name: "script", extension: ""}`,
		"unknown key":     `kind: {name: "script", extension: "", syntax: "plain", title: "x"}`,
		"expression":      `kind: {name: "a" + "b", extension: "", syntax: "plain"}`,
		"bad name":        `kind: {name: "My Script", extension: "", syntax: "plain"}`,
		"name not text":   `kind: {name: 1, extension: "", syntax: "plain"}`,
		"no dot":          `kind: {name: "script", extension: "sh", syntax: "plain"}`,
		"dot alone":       `kind: {name: "script", extension: ".", syntax: "plain"}`,
		"two extensions":  `kind: {name: "script", extension: ".tar.gz", syntax: "plain"}`,
		"upper case":      `kind: {name: "script", extension: ".SH", syntax: "plain"}`,
		"not ASCII":       `kind: {name: "script", extension: ".šh", syntax: "plain"}`,
		"long extension":  `kind: {name: "script", extension: ".abcdefghijklmnopq", syntax: "plain"}`,
		"unknown syntax":  `kind: {name: "script", extension: "", syntax: "cue"}`,
		"optional fields": `kind?: {name: "script", extension: "", syntax: "plain"}`,
	} {
		if got, err := docformat.DecodeKind([]byte(src)); !isDecodeError(err) || got != (docformat.StoreKind{}) {
			t.Errorf("%s: DecodeKind = %v, %v; want a *DecodeError and no kind", name, got, err)
		}
		if _, err := docformat.DecodeConfig([]byte("format: \"docstore\"\nname: \"x\"\nfields: {}\n" + src)); err == nil {
			t.Errorf("%s: DecodeConfig accepted a kind that DecodeKind refuses", name)
		}
	}
}

func TestDecodeConfigRequiresFormatAndKind(t *testing.T) {
	_, err := docformat.DecodeConfig([]byte("name: \"kb\"\nfields: {}\n"))
	if !isDecodeError(err) || !strings.Contains(err.Error(), "format: required") || !strings.Contains(err.Error(), "kind: required") {
		t.Errorf("DecodeConfig with neither = %v", err)
	}
	if _, err := docformat.DecodeConfig([]byte("format: \"other\"\nname: \"kb\"\nfields: {}\n" + strings.TrimPrefix(declared, "format: \"docstore\"\n"))); err == nil {
		t.Error("DecodeConfig accepted another format")
	}
}

func TestStoreKindCheck(t *testing.T) {
	if err := document.Check(); err != nil {
		t.Error(err)
	}
	if err := (docformat.StoreKind{}).Check(); err == nil {
		t.Error("the zero kind is valid")
	}
	if got, want := document.String(), `{name: "document", extension: ".md", syntax: "markdown"}`; got != want {
		t.Errorf("String = %s, want %s", got, want)
	}
}

func TestDecodeIdentity(t *testing.T) {
	for src, want := range map[string]docformat.Identity{
		declared + "name: \"kb\"\nfields: {}\n":                      {Store: true, Name: "kb"},
		"format: \"docstore\"\nname: \"kb\"\nlater: {a: int}\n":      {Store: true, Name: "kb"},
		"format: \"docstore\"\n":                                     {Store: true},
		"format: \"docstore\"\nname: 3\n":                            {Store: true},
		"format: \"docstore\"\nname: string\n":                       {Store: true},
		"format: \"docstore\"\nname: \"No Good\"\n":                  {Store: true},
		"format: \"docstore\"\nname: \"kb\"\nname: \"other\"\n":      {Store: true},
		"name: \"kb\"\n":                                             {Name: "kb"},
		"format: \"other\"\nname: \"kb\"\n":                          {Name: "kb"},
		"package p\n\nimport \"list\"\n\n#D: format: \"docstore\"\n": {},
		"": {},
	} {
		if got, err := docformat.DecodeIdentity([]byte(src)); err != nil || got != want {
			t.Errorf("DecodeIdentity(%q) = %+v, %v; want %+v", src, got, err, want)
		}
	}
	if _, err := docformat.DecodeIdentity([]byte("format: \"docstore")); err == nil {
		t.Error("DecodeIdentity accepted what is not CUE")
	}
}
