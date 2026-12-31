package docformat_test

import (
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

const exampleConfig = `// The store config.
name: "p3bot"
driver: "github-api"          // GitHub stores only; optional
size_cap: "20MiB"             // optional
policy: {
	default: "exclusive"
	paths: notes: "optimistic"
}
fields: {
	status: {type: "enum", values: ["draft", "accepted", "superseded"]}
	summary: {type: "text"}
	tags: {type: "list"}
	related: {type: "relation"}
}
`

// declared is the format and kind that every config must have.
const declared = "format: \"docstore\"\nkind: {name: \"document\", extension: \".md\", syntax: \"markdown\"}\n"

var document = docformat.StoreKind{Name: "document", Extension: ".md", Syntax: docformat.SyntaxMarkdown}

// whole is src with a format and a kind, so that a test of another key does not
// fail for want of them. They go last, after a package clause or an import.
func whole(src string) []byte { return []byte(src + "\n" + declared) }

func TestDecodeConfigExample(t *testing.T) {
	cfg, err := docformat.DecodeConfig(whole(exampleConfig))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	want := docformat.Config{
		Name:    "p3bot",
		Kind:    document,
		Driver:  docformat.DriverGitHubAPI,
		SizeCap: 20 << 20,
		Policies: docformat.Policies{
			Default: docformat.PolicyExclusive,
			Paths:   map[string]docformat.Policy{"notes": docformat.PolicyOptimistic},
		},
		Schema: docformat.Schema{
			{Name: "status", Type: docformat.FieldEnum, Values: []string{"draft", "accepted", "superseded"}},
			{Name: "summary", Type: docformat.FieldText},
			{Name: "tags", Type: docformat.FieldList},
			{Name: "related", Type: docformat.FieldRelation},
		},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("DecodeConfig =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestDecodeConfigMinimal(t *testing.T) {
	cfg, err := docformat.DecodeConfig(whole("name: \"kb\"\nfields: {}\n"))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if cfg.Name != "kb" || cfg.Driver != "" || len(cfg.Schema) != 0 || cfg.Policies.Default != "" || cfg.Policies.Paths != nil {
		t.Errorf("DecodeConfig = %+v", cfg)
	}
	if cfg.SizeCap != docformat.DefaultSizeCap || docformat.DefaultSizeCap != 20<<20 {
		t.Errorf("SizeCap = %d, want 20 MiB", cfg.SizeCap)
	}
	if got, err := cfg.Policies.Resolve("notes"); err != nil || got != docformat.PolicyExclusive {
		t.Errorf("Resolve with no policy = %q, %v; want exclusive", got, err)
	}
}

func TestDecodeConfigFieldOrder(t *testing.T) {
	cfg, err := docformat.DecodeConfig(whole(`name: "kb"
fields: {
	zeta: type: "text"
	alpha: type: "text"
	mid: {type: "list", values: ["a", "b"]}
}
`))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	var names []string
	for _, f := range cfg.Schema {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, ","); got != "zeta,alpha,mid" {
		t.Fatalf("schema order = %s, want declaration order zeta,alpha,mid", got)
	}
	if f, ok := cfg.Schema.Lookup("mid"); !ok || f.Type != docformat.FieldList || !reflect.DeepEqual(f.Values, []string{"a", "b"}) {
		t.Errorf("Lookup(mid) = %+v, %v", f, ok)
	}
	if _, ok := cfg.Schema.Lookup("nope"); ok {
		t.Error("Lookup(nope) found a field")
	}
}

func TestSizeCap(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"1KiB", 1 << 10},
		{"20MiB", 20 << 20},
		{"1GiB", 1 << 30},
		{"8589934591GiB", 8589934591 << 30},
	}
	for _, tt := range tests {
		cfg, err := docformat.DecodeConfig(whole(`name: "kb", fields: {}, size_cap: "` + tt.in + `"`))
		if err != nil {
			t.Errorf("size_cap %q: %v", tt.in, err)
			continue
		}
		if cfg.SizeCap != tt.want {
			t.Errorf("size_cap %q = %d, want %d", tt.in, cfg.SizeCap, tt.want)
		}
	}
	for _, bad := range []string{
		"20MB", "0MiB", "1.5MiB", "20 MiB", "1TiB", "", "MiB", "020MiB", "-1MiB", "+1MiB",
		"20mib", "1e3KiB", "8589934592GiB", "99999999999999999999KiB", "20MiB ",
	} {
		wantProblem(t, `name: "kb", fields: {}, size_cap: "`+bad+`"`, "size_cap")
	}
	wantProblem(t, `name: "kb", fields: {}, size_cap: 20`, "size_cap")
}

func TestPolicyResolve(t *testing.T) {
	tests := []struct {
		name     string
		policies docformat.Policies
		dir      string
		want     docformat.Policy
	}{
		{"none", docformat.Policies{}, "notes", docformat.PolicyExclusive},
		{"default", docformat.Policies{Default: docformat.PolicyOptimistic}, "notes", docformat.PolicyOptimistic},
		{"top", docformat.Policies{Default: docformat.PolicyReadonly}, "", docformat.PolicyReadonly},
		{
			"whole segments only",
			docformat.Policies{Paths: map[string]docformat.Policy{"notes": docformat.PolicyReadonly}},
			"notes-archive", docformat.PolicyExclusive,
		},
		{
			"exact",
			docformat.Policies{Paths: map[string]docformat.Policy{"notes": docformat.PolicyReadonly}},
			"notes", docformat.PolicyReadonly,
		},
		{
			"nested under prefix",
			docformat.Policies{Paths: map[string]docformat.Policy{"notes": docformat.PolicyOptimistic}},
			"notes/daily/2026", docformat.PolicyOptimistic,
		},
		{
			"longest wins",
			docformat.Policies{Paths: map[string]docformat.Policy{
				"notes": docformat.PolicyOptimistic, "notes/daily": docformat.PolicyReadonly,
			}},
			"notes/daily", docformat.PolicyReadonly,
		},
		{
			"longest wins over default",
			docformat.Policies{Default: docformat.PolicyReadonly, Paths: map[string]docformat.Policy{
				"notes": docformat.PolicyOptimistic, "notes/daily": docformat.PolicyExclusive,
			}},
			"notes/weekly", docformat.PolicyOptimistic,
		},
		{
			"sibling falls to default",
			docformat.Policies{Default: docformat.PolicyOptimistic, Paths: map[string]docformat.Policy{"notes/daily": docformat.PolicyReadonly}},
			"notes", docformat.PolicyOptimistic,
		},
		{
			"bad segment inherits prefix",
			docformat.Policies{Paths: map[string]docformat.Policy{"notes": docformat.PolicyReadonly}},
			"notes/My Drafts", docformat.PolicyReadonly,
		},
		{
			"bad top-level name uses default",
			docformat.Policies{},
			"My Notes", docformat.PolicyExclusive,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.policies.Resolve(tt.dir)
			if err != nil || got != tt.want {
				t.Fatalf("Resolve(%q) = %q, %v; want %q", tt.dir, got, err, tt.want)
			}
		})
	}
}

func TestPolicyResolveInvalidDir(t *testing.T) {
	p := docformat.Policies{Paths: map[string]docformat.Policy{
		"notes": docformat.PolicyOptimistic, "notes/daily": docformat.PolicyReadonly,
	}}
	for _, dir := range []string{
		"notes/./daily", "notes/daily/..", "notes/../secrets", "/notes", "notes/", "a//b",
		".", "..",
	} {
		got, err := p.Resolve(dir)
		if got != "" || !errors.Is(err, docformat.ErrInvalidDir) {
			t.Errorf("Resolve(%q) = %q, %v; want no policy and ErrInvalidDir", dir, got, err)
		}
	}
}

func TestPolicyResolveFromConfig(t *testing.T) {
	cfg, err := docformat.DecodeConfig(whole(`name: "kb"
fields: {}
policy: paths: {notes: "optimistic", "notes/daily": "readonly"}
`))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if got, err := cfg.Policies.Resolve("notes/daily"); err != nil || got != docformat.PolicyReadonly {
		t.Errorf("Resolve(notes/daily) = %q, %v; want readonly", got, err)
	}
	if got, err := cfg.Policies.Resolve("notes-archive"); err != nil || got != docformat.PolicyExclusive {
		t.Errorf("Resolve(notes-archive) = %q, %v; want exclusive", got, err)
	}
	want := map[string]docformat.Policy{"notes": docformat.PolicyOptimistic, "notes/daily": docformat.PolicyReadonly}
	if !maps.Equal(cfg.Policies.Paths, want) {
		t.Errorf("Paths = %v, want %v", cfg.Policies.Paths, want)
	}
}

func TestDecodeConfigRejects(t *testing.T) {
	const base = "name: \"kb\"\nfields: {}\n"
	tests := []struct {
		name string
		src  string
		path string // the problem's path
	}{
		{"unknown top-level key", base + "colour: \"red\"\n", "colour"},
		{"missing name", "fields: {}\n", "name"},
		{"missing fields", "name: \"kb\"\n", "fields"},
		{"name not a string", "name: 1\nfields: {}\n", "name"},
		{"bad store name", "name: \"P3bot\"\nfields: {}\n", "name"},
		{"store name too long", "name: \"" + strings.Repeat("a", 33) + "\"\nfields: {}\n", "name"},
		{"unknown driver", base + "driver: \"gitlab\"\n", "driver"},
		{"driver not a string", base + "driver: true\n", "driver"},
		{"policy not a struct", base + "policy: \"exclusive\"\n", "policy"},
		{"unknown policy key", base + "policy: {path: reference: \"readonly\"}\n", "policy.path"},
		{"unknown policy value", base + "policy: default: \"locked\"\n", "policy.default"},
		{"unknown path policy value", base + "policy: paths: notes: \"shared\"\n", "policy.paths.notes"},
		{"policy value not a string", base + "policy: paths: notes: daily: \"readonly\"\n", "policy.paths.notes"},
		{"paths not a struct", base + "policy: paths: [\"notes\"]\n", "policy.paths"},
		{"path trailing slash", base + "policy: paths: \"notes/\": \"readonly\"\n", `policy.paths."notes/"`},
		{"path leading slash", base + "policy: paths: \"/notes\": \"readonly\"\n", `policy.paths."/notes"`},
		{"path uppercase", base + "policy: paths: Notes: \"readonly\"\n", "policy.paths.Notes"},
		{"path empty segment", base + "policy: paths: \"a//b\": \"readonly\"\n", `policy.paths."a//b"`},
		{"path reserved prefix", base + "policy: paths: \"att-x\": \"readonly\"\n", `policy.paths."att-x"`},
		{"fields not a struct", "name: \"kb\"\nfields: []\n", "fields"},
		{"field named title", "name: \"kb\"\nfields: title: type: \"text\"\n", "fields.title"},
		{"field named created", "name: \"kb\"\nfields: created: type: \"text\"\n", "fields.created"},
		{"field named retry_after", "name: \"kb\"\nfields: retry_after: type: \"text\"\n", "fields.retry_after"},
		{"field camelCase", "name: \"kb\"\nfields: dueDate: type: \"text\"\n", "fields.dueDate"},
		{"field kebab", "name: \"kb\"\nfields: \"due-date\": type: \"text\"\n", `fields."due-date"`},
		{"field double underscore", "name: \"kb\"\nfields: due__date: type: \"text\"\n", "fields.due__date"},
		{"field trailing underscore", "name: \"kb\"\nfields: due_: type: \"text\"\n", "fields.due_"},
		{"field leading digit", "name: \"kb\"\nfields: \"1due\": type: \"text\"\n", `fields."1due"`},
		{"field declaration not a struct", "name: \"kb\"\nfields: status: \"text\"\n", "fields.status"},
		{"missing type", "name: \"kb\"\nfields: status: {}\n", "fields.status.type"},
		{"unknown field type", "name: \"kb\"\nfields: status: type: \"date\"\n", "fields.status.type"},
		{"type not a string", "name: \"kb\"\nfields: status: type: 1\n", "fields.status.type"},
		{"unknown field option", "name: \"kb\"\nfields: status: {type: \"text\", default: \"x\"}\n", "fields.status.default"},
		{"enum without values", "name: \"kb\"\nfields: status: type: \"enum\"\n", "fields.status.values"},
		{"enum empty values", "name: \"kb\"\nfields: status: {type: \"enum\", values: []}\n", "fields.status.values"},
		{"enum duplicate values", "name: \"kb\"\nfields: status: {type: \"enum\", values: [\"a\", \"a\"]}\n", "fields.status.values[1]"},
		{"enum values not strings", "name: \"kb\"\nfields: status: {type: \"enum\", values: [1]}\n", "fields.status.values"},
		{"enum values not a list", "name: \"kb\"\nfields: status: {type: \"enum\", values: \"a\"}\n", "fields.status.values"},
		{"list empty values", "name: \"kb\"\nfields: tags: {type: \"list\", values: []}\n", "fields.tags.values"},
		{"list duplicate values", "name: \"kb\"\nfields: tags: {type: \"list\", values: [\"a\", \"b\", \"a\"]}\n", "fields.tags.values[2]"},
		{"list value with comma", "name: \"kb\"\nfields: tags: {type: \"list\", values: [\"a,b\"]}\n", "fields.tags.values[0]"},
		{"list value with newline", "name: \"kb\"\nfields: tags: {type: \"list\", values: [\"a\", \"b\\n\"]}\n", "fields.tags.values[1]"},
		{"values on text", "name: \"kb\"\nfields: summary: {type: \"text\", values: [\"a\"]}\n", "fields.summary.values"},
		{"values on relation", "name: \"kb\"\nfields: related: {type: \"relation\", values: [\"a\"]}\n", "fields.related.values"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantProblem(t, tt.src, tt.path)
		})
	}
}

func TestDecodeConfigAcceptsEnumValuesWithSeparators(t *testing.T) {
	cfg, err := docformat.DecodeConfig(whole("name: \"kb\"\nfields: status: {type: \"enum\", values: [\"a, b\", \"c\"]}\n"))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if f, _ := cfg.Schema.Lookup("status"); !reflect.DeepEqual(f.Values, []string{"a, b", "c"}) {
		t.Errorf("values = %q", f.Values)
	}
}

// TestDecodeConfigNotData holds config.cue to concrete data: anything that
// makes CUE evaluate rather than read is refused.
func TestDecodeConfigNotData(t *testing.T) {
	const base = "name: \"kb\"\nfields: {}\n"
	tests := []struct{ name, src string }{
		{"package clause", "package store\n" + base},
		{"import", "import \"strings\"\n" + base},
		{"definition", base + "#Field: {type: string}\n"},
		{"hidden field", base + "_x: 1\n"},
		{"hidden definition", base + "_#x: 1\n"},
		{"optional field", "name: \"kb\"\nfields: status?: {type: \"text\"}\n"},
		{"required constraint", "name!: \"kb\"\nfields: {}\n"},
		{"reference", "n: \"kb\"\nname: n\nfields: {}\n"},
		{"type", "name: string\nfields: {}\n"},
		{"top", "name: _\nfields: {}\n"},
		{"bottom", "name: _|_\nfields: {}\n"},
		{"disjunction", "name: \"a\" | \"b\"\nfields: {}\n"},
		{"default marker", "name: *\"a\" | \"b\"\nfields: {}\n"},
		{"unification", "name: \"kb\" & string\nfields: {}\n"},
		{"bound", base + "size_cap: >0\n"},
		{"arithmetic", "name: \"k\" + \"b\"\nfields: {}\n"},
		{"interpolation", "x: \"kb\"\nname: \"\\(x)\"\nfields: {}\n"},
		{"comprehension field", base + "for k in [\"a\"] {(k): 1}\n"},
		{"list comprehension", "name: \"kb\"\nfields: status: {type: \"enum\", values: [for x in [\"a\"] {x}]}\n"},
		{"let", "let n = \"kb\"\nname: n\nfields: {}\n"},
		{"embedding", base + "{size_cap: \"1MiB\"}\n"},
		{"ellipsis", "name: \"kb\"\nfields: {...}\n"},
		{"list ellipsis", "name: \"kb\"\nfields: status: {type: \"enum\", values: [\"a\", ...]}\n"},
		{"pattern constraint", "name: \"kb\"\nfields: [string]: {type: \"text\"}\n"},
		{"dynamic field", "name: \"kb\"\nfields: (\"x\"): {type: \"text\"}\n"},
		{"alias", "N=name: \"kb\"\nfields: {}\n"},
		{"attribute", "name: \"kb\" @tag(n)\nfields: {}\n"},
		{"file attribute", "@experiment(aliasv2)\n" + base},
		{"bytes", "name: 'kb'\nfields: {}\n"},
		{"call", "name: strings.ToLower(\"KB\")\nfields: {}\n"},
		{"selector", "name: a.b\nfields: {}\n"},
		{"parenthesised", "name: (\"kb\")\nfields: {}\n"},
		{"duplicate key", base + "name: \"kb\"\n"},
		{"second fields block", "name: \"kb\"\nfields: {a: type: \"text\"}\nfields: {b: type: \"text\"}\n"},
		{"duplicate quoted key", "name: \"kb\"\n\"name\": \"kb\"\nfields: {}\n"},
		{"duplicate nested key", "name: \"kb\"\nfields: status: {type: \"text\", type: \"text\"}\n"},
		{"syntax error", "name: \"kb\nfields: {}\n"},
		{"integer label", base + "policy: paths: {1: \"readonly\"}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := docformat.DecodeConfig(whole(tt.src)); !isDecodeError(err) {
				t.Fatalf("DecodeConfig(%q) err = %v, want a *DecodeError", tt.src, err)
			}
		})
	}
}

func TestDecodeConfigReportsEveryProblem(t *testing.T) {
	_, err := docformat.DecodeConfig(whole("colour: 1\nfields: {Bad: type: \"x\"}\npolicy: default: \"x\"\n"))
	de, ok := errors.AsType[*docformat.DecodeError](err)
	if !ok {
		t.Fatalf("err = %v, want a *DecodeError", err)
	}
	var paths []string
	for _, p := range de.Problems {
		paths = append(paths, p.Path)
	}
	want := []string{"colour", "fields.Bad", "fields.Bad.type", "policy.default", "name"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("problem paths = %q, want %q", paths, want)
	}
	if de.File != "config.cue" || !strings.HasPrefix(err.Error(), "invalid config.cue: colour: unknown key; ") {
		t.Errorf("Error() = %q", err.Error())
	}
}

func TestDecodeConfigAcceptsDataForms(t *testing.T) {
	src := `// leading comment
name: "kb" // trailing comment
// another comment
"fields": {
	"status": {
		type: """
			enum
			"""
		values: [#"draft"#, "acc\u0065pted",]
	}
}
policy: paths: {"notes/daily": "readonly", notes: "optimistic"}
`
	cfg, err := docformat.DecodeConfig(whole(src))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	f, _ := cfg.Schema.Lookup("status")
	if f.Type != docformat.FieldEnum || !reflect.DeepEqual(f.Values, []string{"draft", "accepted"}) {
		t.Errorf("status = %+v", f)
	}
}

func wantProblem(t *testing.T, src, path string) {
	t.Helper()
	_, err := docformat.DecodeConfig(whole(src))
	de, ok := errors.AsType[*docformat.DecodeError](err)
	if !ok {
		t.Errorf("DecodeConfig(%q) err = %v, want a *DecodeError", src, err)
		return
	}
	for _, p := range de.Problems {
		if p.Path == path {
			return
		}
	}
	t.Errorf("DecodeConfig(%q) problems %v, want one at %q", src, de.Problems, path)
}

func isDecodeError(err error) bool {
	_, ok := errors.AsType[*docformat.DecodeError](err)
	return ok
}

func FuzzDecodeConfig(f *testing.F) {
	f.Add(whole(exampleConfig))
	f.Add(whole("name: \"kb\"\nfields: {}\n"))
	f.Add(whole("name: \"kb\", fields: {}, size_cap: \"1GiB\", policy: paths: \"a/b\": \"readonly\"\n"))
	f.Add(whole("package x\nimport \"y\"\n#A: _\n"))
	f.Fuzz(func(t *testing.T, src []byte) {
		cfg, err := docformat.DecodeConfig(src)
		if err != nil {
			de, ok := errors.AsType[*docformat.DecodeError](err)
			if !ok || len(de.Problems) == 0 {
				t.Fatalf("DecodeConfig err = %v (%T), want a *DecodeError with problems", err, err)
			}
			return
		}
		if cfg.Name == "" || cfg.SizeCap <= 0 {
			t.Fatalf("decoded config %+v lacks a name or size cap", cfg)
		}
		seen := make(map[string]bool)
		for _, fs := range cfg.Schema {
			if seen[fs.Name] {
				t.Fatalf("schema repeats %q", fs.Name)
			}
			seen[fs.Name] = true
			switch fs.Type {
			case docformat.FieldEnum:
				if len(fs.Values) == 0 {
					t.Fatalf("enum %q has no values", fs.Name)
				}
			case docformat.FieldText, docformat.FieldRelation:
				if fs.Values != nil {
					t.Fatalf("%s field %q has values", fs.Type, fs.Name)
				}
			case docformat.FieldList:
			default:
				t.Fatalf("field %q has type %q", fs.Name, fs.Type)
			}
		}
		resolved, err := cfg.Policies.Resolve("a/b")
		if err != nil {
			t.Fatalf("Resolve(a/b): %v", err)
		}
		for _, p := range []docformat.Policy{cfg.Policies.Default, resolved} {
			switch p {
			case "", docformat.PolicyExclusive, docformat.PolicyOptimistic, docformat.PolicyReadonly:
			default:
				t.Fatalf("policy %q", p)
			}
		}
	})
}
