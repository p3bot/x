package docstore

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/orderkey"
	"github.com/p3bot/x/git/githost"
)

const testFields = `
status: {type: "enum", values: ["draft", "accepted", "dropped"]}
summary: {type: "text"}
tags: {type: "list"}
area: {type: "list", values: ["cli", "web"]}
related: {type: "relation"}
`

const (
	createdAt = "2020-01-02T03:04:05Z"
	planRow   = "created: \"" + createdAt + "\"\nchanged: \"" + createdAt + "\"\norder: \"a0\"\nstatus: \"draft\"\nsummary: \"old\"\ntags: [\"x\", \"y\"]\n"
)

// metaStore is a store with two documents, the first with a row.
func metaStore(t *testing.T, policy docformat.Policy) (*Stores, Store) {
	t.Helper()
	return (&backend{}).metaStore(t, policy)
}

func (b *backend) metaStore(t *testing.T, policy docformat.Policy) (*Stores, Store) {
	t.Helper()
	s := b.stores(t)
	s.settings.Vocabulary = kbVocabulary
	st := b.init(t, s, "scratch", "")
	commitDocs(t, s, st, map[string]string{
		"config.cue":                 configWith("scratch", policy, testFields),
		planFile:                     "plan\n",
		rowPath(t, idA):              planRow,
		"notes/" + idB + "-other.md": "other\n",
		rowPath(t, idB):              "order: \"a1\"\n",
	})
	return s, st
}

const planFile = "notes/" + idA + "-plan.md"

// setRow commits the row of the document idA as a writer outside docstore does.
func setRow(t *testing.T, s *Stores, st Store, row string) {
	t.Helper()
	commitDocs(t, s, st, map[string]string{rowPath(t, idA): row})
}

// fields is a committed row's fields as CUE, without the two that docstore keeps.
func fields(t *testing.T, s *Stores, st Store, id string) map[string]string {
	t.Helper()
	row, err := docformat.DecodeRow([]byte(committed(t, s, st, rowPath(t, id))))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for name, v := range row {
		if name != "created" && name != "changed" {
			out[name] = v.String()
		}
	}
	return out
}

func field(t *testing.T, s *Stores, st Store, id, name string) string {
	t.Helper()
	row, err := docformat.DecodeRow([]byte(committed(t, s, st, rowPath(t, id))))
	if err != nil {
		t.Fatal(err)
	}
	text, _ := row[name].Text()
	return text
}

// write asserts how a write ended, and that only a committed one moved the
// branch on the host. A hosted store's clone may follow the host either way.
func write(t *testing.T, s *Stores, st Store, want WriteOutcome, op func() (Written, error)) Written {
	t.Helper()
	before := tipOf(t, s, st)
	out, err := op()
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	after := tipOf(t, s, st)
	if out.Outcome != want || (want == WriteCommitted) != (after != before) || (out.Commit != "") != (want == WriteCommitted) {
		t.Fatalf("write = %+v, want %s; head %s to %s", out, want, before, after)
	}
	if want == WriteCommitted && out.Commit != after {
		t.Errorf("commit = %s, head %s", out.Commit, after)
	}
	return out
}

func (s *Stores) set(t *testing.T, doc, name, value string) func() (Written, error) {
	return func() (Written, error) { return s.MetaSet(t.Context(), Input{Text: doc}, name, value) }
}

// meanwhile runs f once, right before the next content write reaches the host.
func meanwhile(s *Stores, f func()) {
	done := false
	s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		if movesBranch(tx) && !done {
			done = true
			f()
		}
		return call()
	}})
}

// noTransactions fails the test on any write to the host.
func noTransactions(t *testing.T, s *Stores) {
	s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		t.Errorf("the host was written to: %+v", tx.Updates)
		return call()
	}})
}

func metaField(m Metadata, name string) MetaField {
	i := slices.IndexFunc(m.Fields, func(f MetaField) bool { return f.Name == name })
	if i < 0 {
		return MetaField{}
	}
	return m.Fields[i]
}

func metaGet(t *testing.T, s *Stores, doc string) Metadata {
	t.Helper()
	m, err := s.MetaGet(t.Context(), Input{Text: doc})
	if err != nil {
		t.Fatalf("MetaGet(%s): %v", doc, err)
	}
	return m
}

func stagedNames(m Metadata) []string {
	var out []string
	for _, f := range m.Fields {
		if f.Staged {
			out = append(out, f.Name)
		}
	}
	return out
}

func TestOneShotSet(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			t.Run(string(policy), func(t *testing.T) {
				s, st := b.metaStore(t, policy)
				s.settings.CommitPrefix = "kb: "
				locked := 0
				s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
					if movesBranch(tx) {
						locked = len(locksOf(t, s, st))
					}
					return call()
				}})
				out := write(t, s, st, WriteCommitted, s.set(t, "scratch:notes/plan", "status", "accepted"))
				if out.Address.String() != "scratch:notes/plan" || out.ID != idA || out.Cost.BranchAttempts != 1 || out.Cost.HostWrites == 0 {
					t.Errorf("out = %+v", out)
				}
				if want := map[docformat.Policy]int{docformat.PolicyExclusive: 1}[policy]; locked != want {
					t.Errorf("%d locks during the write, want %d", locked, want)
				}
				if field(t, s, st, idA, "status") != "accepted" || field(t, s, st, idA, "created") != createdAt || field(t, s, st, idA, "changed") == createdAt {
					t.Errorf("row = %s", committed(t, s, st, rowPath(t, idA)))
				}
				wantNothingLeft(t, s, st)
				if got := metaGet(t, s, idA); got.Document.Row["status"].String() != `"accepted"` {
					t.Errorf("index row = %v", got.Document.Row)
				}
				log := s.repo(st)
				if msg, err := log.run(t.Context(), nil, "log", "-1", "--format=%s"); err != nil || strings.TrimSpace(string(msg)) != "kb: meta set scratch:notes/plan status" {
					t.Errorf("message = %s, %v", msg, err)
				}
			})
		}
	})
}

func TestUnchangedWrites(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, op := range map[string]func(*Stores) (Written, error){
			"set":    func(s *Stores) (Written, error) { return s.MetaSet(t.Context(), Input{Text: idA}, "status", "draft") },
			"unset":  func(s *Stores) (Written, error) { return s.MetaUnset(t.Context(), Input{Text: idB}, "status") },
			"add":    func(s *Stores) (Written, error) { return s.MetaAdd(t.Context(), Input{Text: idA}, "tags", "y", "x") },
			"remove": func(s *Stores) (Written, error) { return s.MetaRemove(t.Context(), Input{Text: idA}, "tags", "z") },
			"order":  func(s *Stores) (Written, error) { return s.Order(t.Context(), Input{Text: idB}, Place{Rank: RankLast}) },
			"the row": func(s *Stores) (Written, error) {
				return s.Order(t.Context(), Input{Text: idA}, Place{Rank: RankFirst})
			},
		} {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				noTransactions(t, s)
				if out := write(t, s, st, WriteUnchanged, func() (Written, error) { return op(s) }); out.Cost != (githost.Cost{}) {
					t.Errorf("cost = %+v", out.Cost)
				}
			})
		}
	})
}

func TestListWrites(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		doc := Input{Text: "scratch:notes/plan"}
		for _, step := range []struct {
			op   func() (Written, error)
			want string
		}{
			{func() (Written, error) { return s.MetaAdd(t.Context(), doc, "tags", "z", "x", "z", "w") }, `["x", "y", "z", "w"]`},
			{func() (Written, error) { return s.MetaRemove(t.Context(), doc, "tags", "x", "z") }, `["y", "w"]`},
			{func() (Written, error) { return s.MetaRemove(t.Context(), doc, "tags", "w", "y") }, ""},
		} {
			write(t, s, st, WriteCommitted, step.op)
			if got := fields(t, s, st, idA)["tags"]; got != step.want {
				t.Errorf("tags = %s, want %s", got, step.want)
			}
		}
		write(t, s, st, WriteCommitted, func() (Written, error) { return s.MetaUnset(t.Context(), doc, "summary") })
		if got := fields(t, s, st, idA); !maps.Equal(got, map[string]string{"order": `"a0"`, "status": `"draft"`}) {
			t.Errorf("row = %v", got)
		}
	})
}

func TestListItemsAreTrimmed(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		doc := Input{Text: idA}
		add := func(items ...string) func() (Written, error) {
			return func() (Written, error) { return s.MetaAdd(t.Context(), doc, "tags", items...) }
		}
		remove := func(items ...string) func() (Written, error) {
			return func() (Written, error) { return s.MetaRemove(t.Context(), doc, "tags", items...) }
		}
		wantTags := func(want string) {
			t.Helper()
			if got := fields(t, s, st, idA)["tags"]; got != want {
				t.Errorf("tags = %s, want %s", got, want)
			}
		}
		write(t, s, st, WriteUnchanged, add(" x ", "y\n"))
		write(t, s, st, WriteCommitted, add("a", " b ", "b", "\thas space\r\n"))
		wantTags(`["x", "y", "a", "b", "has space"]`)
		write(t, s, st, WriteCommitted, remove(" x ", "y "))
		wantTags(`["a", "b", "has space"]`)

		// Items written outside docstore keep their text, and are removed by it.
		setRow(t, s, st, strings.Replace(planRow, `["x", "y"]`, `["pad", " pad ", " ", ""]`, 1))
		if h := doctorOf(t, s); len(h.Results()) != 0 {
			t.Errorf("doctor = %+v", h.Results())
		}
		write(t, s, st, WriteCommitted, remove(" pad "))
		wantTags(`["pad", " ", ""]`)
		write(t, s, st, WriteCommitted, remove(" "))
		wantTags(`["pad", ""]`)
		write(t, s, st, WriteCommitted, remove("  "))
		wantTags(`["pad"]`)
		write(t, s, st, WriteUnchanged, remove("  ", ""))

		co := checkOut(t, s, "plan")
		write(t, s, st, WriteUnchanged, add(" pad "))
		_, err := add("z", " ")()
		wantCode(t, err, "INVALID_VALUE", 2)
		if got := stagedNames(metaGet(t, s, idA)); got != nil {
			t.Errorf("staged = %v", got)
		}
		write(t, s, st, WriteStaged, add(" z "))
		checkIn(t, s, co.Path)
		wantTags(`["pad", "z"]`)

		out, err := s.CreateWithBody(t.Context(), "scratch:notes/new", []byte("body\n"), FieldValue{"tags", " a "}, FieldValue{"tags", "a"}, FieldValue{"area", " cli "})
		if err != nil {
			t.Fatal(err)
		}
		if got := fields(t, s, st, out.ID); got["tags"] != `["a"]` || got["area"] != `["cli"]` {
			t.Errorf("row = %v", got)
		}
	})
}

func TestValuesAreSplitAtCommas(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		doc := Input{Text: idA}
		add := func(field string, values ...string) func() (Written, error) {
			return func() (Written, error) { return s.MetaAdd(t.Context(), doc, field, values...) }
		}
		remove := func(field string, values ...string) func() (Written, error) {
			return func() (Written, error) { return s.MetaRemove(t.Context(), doc, field, values...) }
		}
		want := func(field, value string) {
			t.Helper()
			if got := fields(t, s, st, idA)[field]; got != value {
				t.Errorf("%s = %s, want %s", field, got, value)
			}
		}
		refused := func(op func() (Written, error)) {
			t.Helper()
			head := headOf(t, s, st)
			_, err := op()
			if p := wantCode(t, err, "INVALID_VALUE", 2); !strings.Contains(p.Fix, "space") || !strings.Contains(p.Fix, "quote") {
				t.Errorf("fix = %q", p.Fix)
			}
			if headOf(t, s, st) != head {
				t.Error("the branch moved")
			}
		}

		before := headOf(t, s, st)
		write(t, s, st, WriteCommitted, add("tags", "a,b", " c "))
		want("tags", `["x", "y", "a", "b", "c"]`)
		if parent, err := s.repo(st).run(t.Context(), nil, "rev-parse", "main^"); err != nil || strings.TrimSpace(string(parent)) != before {
			t.Errorf("more than one commit: %s, %v", parent, err)
		}
		write(t, s, st, WriteUnchanged, add("tags", "a, a", "b"))
		write(t, s, st, WriteCommitted, remove("tags", "a, b", "x,none"))
		want("tags", `["y", "c"]`)

		both := `["` + idA + `", "` + idB + `"]`
		write(t, s, st, WriteCommitted, add("related", "scratch:notes/plan,scratch:notes/other"))
		want("related", both)
		write(t, s, st, WriteCommitted, remove("related", "scratch:notes/plan, "+idB))
		want("related", "")
		write(t, s, st, WriteCommitted, add("related", "scratch:notes/plan, scratch:notes/other"))
		want("related", both)

		for _, field := range []string{"tags", "related"} {
			for _, value := range []string{idA + ",," + idB, idA + ",", ","} {
				refused(add(field, value))
				refused(remove(field, value))
			}
		}

		// Committed outside docstore, with items that no write can add.
		setRow(t, s, st, strings.Replace(planRow, `["x", "y"]`, `["a", "b", "a,b", " b", ""]`, 1)+"area: [\"old\", \"cli\"]\nrelated: [\"dddddddddd\", \""+idB+"\"]\n")
		refused(remove("tags", "a,,b"))
		refused(remove("tags", "a", "b,"))
		_, err := add("tags", "z")()
		wantCode(t, err, "SCHEMA_INVALID", 5)
		// Two fields hold an invalid item, so one commit has to mend both.
		co := checkOut(t, s, "plan")
		write(t, s, st, WriteStaged, remove("tags", "a,b"))
		write(t, s, st, WriteStaged, remove("area", "old, cli"))
		checkIn(t, s, co.Path)
		want("tags", `["a", "b", " b", ""]`)
		want("area", "")
		write(t, s, st, WriteCommitted, remove("tags", "a, b"))
		want("tags", `[" b", ""]`)
		write(t, s, st, WriteCommitted, remove("tags", ""))
		want("tags", `[" b"]`)
		write(t, s, st, WriteCommitted, remove("tags", " b"))
		want("tags", "")
		write(t, s, st, WriteCommitted, remove("related", "dddddddddd,"+idB))
		want("related", "")

		// Where the field has a closed set, only its exact text removes a blank item.
		setRow(t, s, st, planRow+"area: [\"\"]\n")
		_, err = remove("area", "  ")()
		wantCode(t, err, "INVALID_VALUE", 2)
		want("area", `[""]`)
		write(t, s, st, WriteCommitted, remove("area", ""))
		want("area", "")

		// An item with a comma goes alone, and the document can be written again.
		setRow(t, s, st, strings.Replace(planRow, `["x", "y"]`, `["a", "b", "a,b"]`, 1))
		write(t, s, st, WriteCommitted, remove("tags", "a,b"))
		want("tags", `["a", "b"]`)
		write(t, s, st, WriteCommitted, remove("tags", "a,b"))
		want("tags", "")

		co = checkOut(t, s, "plan")
		refused(add("tags", "auth,,api"))
		if got := stagedNames(metaGet(t, s, idA)); got != nil {
			t.Errorf("staged = %v", got)
		}
		write(t, s, st, WriteStaged, add("tags", "a,b", " c "))
		checkIn(t, s, co.Path)
		want("tags", `["a", "b", "c"]`)
	})
}

func TestRefusedFieldTypes(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _ := b.metaStore(t, docformat.PolicyExclusive)
		ctx, doc := t.Context(), Input{Text: idA}
		for want, op := range map[string]func() (Written, error){
			"the field status has type enum, which add does not change":        func() (Written, error) { return s.MetaAdd(ctx, doc, "status", "draft") },
			"the field summary has type text, which remove does not change":    func() (Written, error) { return s.MetaRemove(ctx, doc, "summary", "a") },
			"the field tags has type list, which set does not change":          s.set(t, idA, "tags", "a"),
			"the field related has type relation, which unset does not change": func() (Written, error) { return s.MetaUnset(ctx, doc, "related") },
		} {
			_, err := op()
			if p := wantCode(t, err, "INVALID_ARGUMENT", 2); !strings.Contains(p.Message, want) {
				t.Errorf("message = %q, want it to hold %q", p.Message, want)
			}
		}
	})
}

func TestRefusedValues(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		// An item written before the schema was closed.
		setRow(t, s, st, planRow+"area: [\"old\"]\nrelated: [\""+idC+"\"]\n")
		noTransactions(t, s)
		ctx, doc := t.Context(), Input{Text: idA}
		set := func(f, v string) func() (Written, error) { return s.set(t, idA, f, v) }
		add := func(f string, v ...string) func() (Written, error) {
			return func() (Written, error) { return s.MetaAdd(ctx, doc, f, v...) }
		}
		remove := func(f string, v ...string) func() (Written, error) {
			return func() (Written, error) { return s.MetaRemove(ctx, doc, f, v...) }
		}
		tests := map[string]struct {
			op       func() (Written, error)
			code     string
			exit     int
			accepted []string
			fix      string
		}{
			"outside the enum":       {set("status", "done"), "INVALID_VALUE", 2, []string{"draft", "accepted", "dropped"}, ""},
			"outside the list":       {add("area", "cli", "api"), "INVALID_VALUE", 2, []string{"cli", "web"}, ""},
			"not utf-8":              {set("summary", "\xff"), "INVALID_VALUE", 2, nil, ""},
			"one part outside":       {add("area", "cli,api"), "INVALID_VALUE", 2, []string{"cli", "web"}, ""},
			"a tab in a part":        {add("tags", "a,b\tc"), "INVALID_VALUE", 2, nil, ""},
			"a part not utf-8":       {add("tags", "a,\xff"), "INVALID_VALUE", 2, nil, ""},
			"one part to nothing":    {add("related", "scratch:notes/other,scratch:notes/none"), "NOT_FOUND", 3, nil, ""},
			"blank relation":         {add("related", " "), "INVALID_VALUE", 2, nil, "leave the empty item out"},
			"tab":                    {add("tags", "a\tb"), "INVALID_VALUE", 2, nil, ""},
			"carriage return":        {add("tags", "a\rb"), "INVALID_VALUE", 2, nil, ""},
			"line feed":              {remove("tags", "a\nb"), "INVALID_VALUE", 2, nil, ""},
			"unknown field":          {set("owner", "me"), "INVALID_ARGUMENT", 2, []string{"status", "summary", "tags", "area", "related"}, ""},
			"order":                  {set("order", "a5"), "INVALID_ARGUMENT", 2, nil, "kb order " + idA + " <position>"},
			"set a list":             {set("tags", "a"), "INVALID_ARGUMENT", 2, nil, "add or remove"},
			"unset a relation":       {func() (Written, error) { return s.MetaUnset(ctx, doc, "related") }, "INVALID_ARGUMENT", 2, nil, "add or remove"},
			"add to a scalar":        {add("summary", "a"), "INVALID_ARGUMENT", 2, nil, "set or unset"},
			"remove from a scalar":   {remove("status", "draft"), "INVALID_ARGUMENT", 2, nil, "set or unset"},
			"blank item":             {add("tags", "a", " \t\n"), "INVALID_VALUE", 2, nil, "leave the empty item out"},
			"empty item":             {add("tags", ""), "INVALID_VALUE", 2, nil, "leave the empty item out"},
			"remove a blank item":    {remove("area", " "), "INVALID_VALUE", 2, []string{"cli", "web"}, ""},
			"no items":               {add("tags"), "INVALID_ARGUMENT", 2, nil, ""},
			"relation to nothing":    {add("related", "scratch:notes/none"), "NOT_FOUND", 3, nil, ""},
			"relation by a fragment": {add("related", "othe"), "NOT_FOUND", 3, nil, "kb search"},
			"remove an absent one":   {remove("related", "cccccccccd"), "NOT_FOUND", 3, nil, ""},
			"document by a fragment": {s.set(t, "pla", "status", "accepted"), "NOT_FOUND", 3, nil, "kb search"},
			"pinned document":        {s.set(t, "scratch@v1:notes/plan", "status", "accepted"), "INVALID_ARGUMENT", 2, nil, ""},
			"alias with a comma":     {func() (Written, error) { return s.AddAliases(ctx, doc, "a,b") }, "INVALID_VALUE", 2, nil, ""},
			"alias as an address":    {func() (Written, error) { return s.AddAliases(ctx, doc, "scratch:x") }, "INVALID_VALUE", 2, nil, ""},
			"empty alias":            {func() (Written, error) { return s.AddAliases(ctx, doc, " ") }, "INVALID_VALUE", 2, nil, ""},
		}
		for _, name := range []string{"created", "changed", "aliases", "id", "address", "title", "name", "path", "modified", "author"} {
			tests["kept field "+name] = struct {
				op       func() (Written, error)
				code     string
				exit     int
				accepted []string
				fix      string
			}{set(name, "x"), "INVALID_ARGUMENT", 2, nil, ""}
		}
		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				_, err := tc.op()
				p := wantCode(t, err, tc.code, tc.exit)
				if (tc.accepted != nil && !slices.Equal(p.ValidValues, tc.accepted)) || !strings.Contains(p.Fix, tc.fix) {
					t.Errorf("accepted = %v, fix = %q", p.ValidValues, p.Fix)
				}
			})
		}
		for want, op := range map[string]func() (Written, error){
			`an item of tags cannot hold a tab or line break, as "a\tb" does`:           add("tags", "a\tb"),
			`an item of aliases cannot hold a comma, tab, or line break, as "a,b" does`: tests["alias with a comma"].op,
		} {
			_, err := op()
			if p := wantCode(t, err, "INVALID_VALUE", 2); p.Message != want {
				t.Errorf("message = %q, want %q", p.Message, want)
			}
		}
		s.unhook()
		// The value outside the schema goes first, as a row that keeps it is refused.
		for _, item := range [][2]string{{"area", "old"}, {"related", idC}} {
			f, v := item[0], item[1]
			write(t, s, st, WriteCommitted, remove(f, v))
			if got, ok := fields(t, s, st, idA)[f]; ok {
				t.Errorf("%s = %s", f, got)
			}
		}
	})
}

func TestRelations(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		far := b.init(t, s, "far", "")
		commitDocs(t, s, far, map[string]string{idC + "-away.md": "away", rowPath(t, idC): "aliases: [\"far-1\"]\n", "loose.md": "loose"})
		doc := Input{Text: idA}
		write(t, s, st, WriteCommitted, func() (Written, error) {
			return s.MetaAdd(t.Context(), doc, "related", "scratch:notes/other", "far-1")
		})
		if got := fields(t, s, st, idA)["related"]; got != `["`+idB+`", "`+idC+`"]` {
			t.Errorf("related = %s", got)
		}
		write(t, s, st, WriteCommitted, func() (Written, error) { return s.MetaRemove(t.Context(), doc, "related", "far:away") })

		fresh, err := s.Create(t.Context(), "scratch:notes/new")
		if err != nil {
			t.Fatal(err)
		}
		for target, fix := range map[string]string{fresh.ID: "kb checkin " + fresh.Path, "far:loose": "kb checkout far:loose"} {
			_, err := s.MetaAdd(t.Context(), doc, "related", target)
			if p := wantCode(t, err, "UNREGISTERED", 5); !strings.Contains(p.Fix, fix) {
				t.Errorf("%s: fix = %q", target, p.Fix)
			}
		}
		commitDocs(t, s, far, map[string]string{"config.cue": configWith("far", docformat.PolicyReadonly, "")})
		_, err = s.MetaAdd(t.Context(), doc, "related", "far:loose")
		if p := wantCode(t, err, "UNREGISTERED", 5); !strings.Contains(p.Fix, "read-only") {
			t.Errorf("fix = %q", p.Fix)
		}
	})
}

func TestOneShotMerge(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		outside := func(from, to string) string { return strings.Replace(planRow, from, to, 1) }
		set := func(s *Stores) (Written, error) {
			return s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
		}
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			t.Run(string(policy), func(t *testing.T) {
				s, st := b.metaStore(t, policy)
				meanwhile(s, func() {
					setRow(t, s, st, outside("old", "theirs")+"extra: 7\n")
				})
				out := write(t, s, st, WriteCommitted, func() (Written, error) { return set(s) })
				want := map[string]string{"order": `"a0"`, "status": `"accepted"`, "summary": `"theirs"`, "tags": `["x", "y"]`, "extra": "7"}
				if got := fields(t, s, st, idA); !maps.Equal(got, want) || out.Cost.BranchAttempts != 2 {
					t.Errorf("row = %v, cost %+v", got, out.Cost)
				}
				if field(t, s, st, idA, "created") != createdAt || field(t, s, st, idA, "changed") == createdAt {
					t.Errorf("row = %s", committed(t, s, st, rowPath(t, idA)))
				}

				setRow(t, s, st, planRow)
				var theirs string
				meanwhile(s, func() {
					setRow(t, s, st, outside("draft", "dropped"))
					theirs = headOf(t, s, st)
				})
				out, err := set(s)
				p := wantCode(t, err, "ROW_CONFLICT", 5)
				if detail(p, "fields") != "status" || detail(p, "status") != `head "dropped", staged "accepted"` || len(p.Details) != 2 {
					t.Errorf("details = %v", p.Details)
				}
				if v, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(v, out) || out.Cost.BranchAttempts != 1 {
					t.Errorf("result = %+v", v)
				}
				if headOf(t, s, st) != theirs {
					t.Error("something was committed")
				}
				wantNothingLeft(t, s, st)

				// Another writer makes the same change first.
				setRow(t, s, st, planRow)
				meanwhile(s, func() { setRow(t, s, st, outside("draft", "accepted")) })
				if out, err := set(s); err != nil || out.Outcome != WriteUnchanged || out.Commit != "" {
					t.Errorf("write = %+v, %v", out, err)
				}
				wantNothingLeft(t, s, st)

				setRow(t, s, st, planRow)
				meanwhile(s, func() { setRow(t, s, st, outside(`"x", "y"`, `"y", "q"`)) })
				write(t, s, st, WriteCommitted, func() (Written, error) { return s.MetaAdd(t.Context(), Input{Text: idA}, "tags", "z") })
				if got := fields(t, s, st, idA)["tags"]; got != `["y", "q", "z"]` {
					t.Errorf("tags = %s", got)
				}
			})
		}
	})
}

// A request for the value first read is not dropped when another writer changed
// that value before the write was planned.
func TestOneShotAfterTheRowChanged(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		outside := func(from, to string) string { return strings.Replace(planRow, from, to, 1) }
		field := func(w fieldWrite) func(*Stores, context.Context, docformat.Schema, docformat.Row) (rowEdit, error) {
			return func(s *Stores, ctx context.Context, schema docformat.Schema, row docformat.Row) (rowEdit, error) {
				return s.prepareField(ctx, nil, arg(idA), w, schema, row)
			}
		}
		for name, tc := range map[string]struct {
			prepare func(*Stores, context.Context, docformat.Schema, docformat.Row) (rowEdit, error)
			row     string
			// conflict is the field of a ROW_CONFLICT, or "" for a commit that
			// leaves want in the field named.
			conflict, field, want string
		}{
			"set": {
				prepare: field(fieldWrite{op: opSet, field: "status", values: []string{"draft"}}),
				row:     outside("draft", "dropped"), conflict: "status",
			},
			"unset": {
				prepare: field(fieldWrite{op: opUnset, field: "status"}),
				row:     outside("draft", "dropped"), conflict: "status",
			},
			"order": {
				prepare: func(s *Stores, _ context.Context, _ docformat.Schema, _ docformat.Row) (rowEdit, error) {
					return func(ctx context.Context, at site, d placed, row docformat.Row) error {
						return s.setOrder(ctx, at, d, resolvedPlace{rank: RankFirst}, row)
					}, nil
				},
				row: outside(`"a0"`, `"a2"`), conflict: "order",
			},
			"add an item the head removed": {
				prepare: field(fieldWrite{op: opAdd, field: "tags", values: []string{"x"}}),
				row:     outside(`"x", "y"`, `"y"`), field: "tags", want: `["y", "x"]`,
			},
			"remove an item the head added": {
				prepare: field(fieldWrite{op: opRemove, field: "area", values: []string{"cli"}}),
				row:     planRow + "area: [\"cli\", \"web\"]\n", field: "area", want: `["web"]`,
			},
		} {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				var theirs string
				out, err := s.writeRow(t.Context(), Input{Text: idA}, rowWrite{
					action: "test",
					prepare: func(ctx context.Context, _ *reading, _ Document, schema docformat.Schema, row docformat.Row) (rowEdit, error) {
						setRow(t, s, st, tc.row)
						theirs = headOf(t, s, st)
						return tc.prepare(s, ctx, schema, row)
					},
				})
				if tc.conflict != "" {
					if p := wantCode(t, err, "ROW_CONFLICT", 5); detail(p, "fields") != tc.conflict || headOf(t, s, st) != theirs {
						t.Errorf("details = %v, out = %+v", p.Details, out)
					}
				} else if got := fields(t, s, st, idA)[tc.field]; err != nil || out.Outcome != WriteCommitted || got != tc.want {
					t.Errorf("%s = %s, out = %+v, %v", tc.field, got, out, err)
				}
				wantNothingLeft(t, s, st)
			})
		}
	})
}

// A commit that lands while a staged write resolves its target is visible to
// the head the record is saved under.
func TestStagedWriteSeesTheHeadItSaves(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		orderBefore := func(s *Stores) func(context.Context, *reading, Document, docformat.Schema, docformat.Row) (rowEdit, error) {
			return func(ctx context.Context, rd *reading, _ Document, _ docformat.Schema, _ docformat.Row) (rowEdit, error) {
				r, err := s.resolvePlace(ctx, rd, Place{Rank: RankBefore, Target: Input{Text: idA}})
				if err != nil {
					return nil, err
				}
				return func(ctx context.Context, at site, d placed, row docformat.Row) error {
					return s.setOrder(ctx, at, d, r, row)
				}, nil
			}
		}
		t.Run("target key", func(t *testing.T) {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			co := checkOut(t, s, idB)
			// The key the old head would assign, which the target then takes.
			stale, err := orderkey.KeyBetween("", "a0")
			if err != nil {
				t.Fatal(err)
			}
			out, err := s.writeRow(t.Context(), Input{Text: idB}, rowWrite{
				action: "order",
				prepare: func(ctx context.Context, rd *reading, doc Document, schema docformat.Schema, row docformat.Row) (rowEdit, error) {
					setRow(t, s, st, strings.Replace(planRow, `order: "a0"`, `order: "`+stale+`"`, 1))
					return orderBefore(s)(ctx, rd, doc, schema, row)
				},
			})
			if err != nil || out.Outcome != WriteStaged {
				t.Fatalf("write = %+v, %v", out, err)
			}
			if _, err = s.Checkin(t.Context(), co.Path); err != nil {
				wantCode(t, err, "REBASED", 5)
				checkIn(t, s, co.Path)
			}
			if got := listed(t, s); !slices.Equal(got, []string{"other", "plan"}) {
				t.Errorf("order = %v", got)
			}
		})
		t.Run("moved directory", func(t *testing.T) {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			commitDocs(t, s, st, map[string]string{
				"elsewhere/" + idC + "-z.md": "z\n",
				rowPath(t, idC):              "order: \"a6\"\n",
			})
			checkOut(t, s, idB)
			out, err := s.writeRow(t.Context(), Input{Text: idB}, rowWrite{
				action: "order",
				prepare: func(_ context.Context, _ *reading, _ Document, _ docformat.Schema, _ docformat.Row) (rowEdit, error) {
					commitDocs(t, s, st, map[string]string{
						"notes/" + idB + "-other.md":     gone,
						"elsewhere/" + idB + "-other.md": "other\n",
					})
					return func(ctx context.Context, at site, d placed, row docformat.Row) error {
						return s.setOrder(ctx, at, d, resolvedPlace{rank: RankLast}, row)
					}, nil
				},
			})
			if err != nil || out.Outcome != WriteStaged {
				t.Fatalf("write = %+v, %v", out, err)
			}
			text, _ := metaField(metaGet(t, s, idB), "order").StagedValue.Text()
			if text <= "a6" {
				t.Errorf("staged order = %q, want a key after the new directory", text)
			}
		})
		t.Run("readonly", func(t *testing.T) {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			checkOut(t, s, idB)
			_, err := s.writeRow(t.Context(), Input{Text: idB}, rowWrite{
				action: "test",
				prepare: func(ctx context.Context, rd *reading, _ Document, schema docformat.Schema, row docformat.Row) (rowEdit, error) {
					commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", docformat.PolicyReadonly, testFields)})
					return s.prepareField(ctx, rd, arg(idB), fieldWrite{op: opSet, field: "status", values: []string{"accepted"}}, schema, row)
				},
			})
			wantCode(t, err, "READONLY", 4)
			if metaField(metaGet(t, s, idB), "status").Staged || field(t, s, st, idB, "order") != "a1" {
				t.Error("a readonly refusal staged a change")
			}
		})
	})
}

func TestStagedMetadata(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		out := write(t, s, st, WriteStaged, s.set(t, "scratch:notes/plan", "status", "accepted"))
		if out.Live == nil || out.Live.Path != co.Path {
			t.Errorf("live = %+v", out.Live)
		}
		m := metaGet(t, s, "plan")
		if f := metaField(m, "status"); f.Value.String() != `"draft"` || !f.Staged || f.StagedValue.String() != `"accepted"` {
			t.Errorf("status = %+v", f)
		}
		if !slices.Equal(stagedNames(m), []string{"status"}) || m.Live == nil || m.LiveErr != nil || !m.ByFragment {
			t.Errorf("metadata = %+v", m)
		}
		write(t, s, st, WriteUnchanged, s.set(t, idA, "status", "accepted"))
		writeFile(t, co.Path, "edited\n")
		if got := checkIn(t, s, co.Path); got.Commit == "" {
			t.Errorf("checkin = %+v", got)
		}
		if field(t, s, st, idA, "status") != "accepted" || committed(t, s, st, planFile) != "edited" || field(t, s, st, idA, "created") != createdAt ||
			field(t, s, st, idA, "changed") == createdAt {
			t.Errorf("row = %v", committed(t, s, st, rowPath(t, idA)))
		}
		wantNothingLeft(t, s, st)
	})
}

func TestPuttingAValueBackLeavesNothingStaged(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, steps := range map[string][]func(*Stores, Input) (Written, error){
			"set": {
				func(s *Stores, d Input) (Written, error) { return s.MetaSet(t.Context(), d, "status", "accepted") },
				func(s *Stores, d Input) (Written, error) { return s.MetaSet(t.Context(), d, "status", "draft") },
			},
			"unset": {
				func(s *Stores, d Input) (Written, error) { return s.MetaUnset(t.Context(), d, "status") },
				func(s *Stores, d Input) (Written, error) { return s.MetaSet(t.Context(), d, "status", "draft") },
			},
			"list item": {
				func(s *Stores, d Input) (Written, error) { return s.MetaRemove(t.Context(), d, "tags", "x") },
				func(s *Stores, d Input) (Written, error) { return s.MetaAdd(t.Context(), d, "tags", "x") },
			},
			"new list": {
				func(s *Stores, d Input) (Written, error) { return s.MetaAdd(t.Context(), d, "area", "cli") },
				func(s *Stores, d Input) (Written, error) { return s.MetaRemove(t.Context(), d, "area", "cli") },
			},
		} {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				co := checkOut(t, s, "plan")
				for i, step := range steps {
					write(t, s, st, WriteStaged, func() (Written, error) { return step(s, Input{Text: idA}) })
					if staged := stagedNames(metaGet(t, s, idA)); len(staged) != 1-i {
						t.Errorf("after step %d staged %v", i, staged)
					}
				}
				if got := checkIn(t, s, co.Path); !got.Unchanged {
					t.Errorf("checkin = %+v", got)
				}
			})
		}
	})
}

func TestRowConflictAtCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			t.Run(string(policy), func(t *testing.T) {
				s, st := b.metaStore(t, policy)
				co := checkOut(t, s, "plan")
				write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
				setRow(t, s, st, strings.NewReplacer("draft", "dropped", "old", "theirs").Replace(planRow))
				kept := "checkout, staged row"
				if policy == docformat.PolicyExclusive {
					kept += ", lock"
				}
				p, _ := refuseCheckin(t, s, st, co.Path, "ROW_CONFLICT", 5, kept)
				if detail(p, "fields") != "status" || detail(p, "status") != `head "dropped", staged "accepted"` || detail(p, "summary") != "" {
					t.Errorf("details = %v", p.Details)
				}
				for _, want := range []string{"kb meta get scratch:notes/plan", "kb meta set scratch:notes/plan", "kb checkin"} {
					if !strings.Contains(p.Fix, want) {
						t.Errorf("fix = %q, want %q", p.Fix, want)
					}
				}
				checkIn(t, s, co.Path)
				if got := fields(t, s, st, idA); got["status"] != `"accepted"` || got["summary"] != `"theirs"` {
					t.Errorf("row = %v", got)
				}
			})
		}
	})
}

// Once a conflict has moved the row base to the head, taking the head's value
// does not move it back, so the first value can be staged again.
func TestSetAfterTakingTheHeadValue(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
		setRow(t, s, st, strings.Replace(planRow, "draft", "dropped", 1))
		refuseCheckin(t, s, st, co.Path, "ROW_CONFLICT", 5, "checkout, staged row, lock")
		write(t, s, st, WriteStaged, s.set(t, idA, "status", "dropped"))
		write(t, s, st, WriteStaged, s.set(t, idA, "status", "draft"))
		if got := checkIn(t, s, co.Path); got.Commit == "" {
			t.Errorf("checkin = %+v", got)
		}
		if got := field(t, s, st, idA, "status"); got != "draft" {
			t.Errorf("status = %s", got)
		}
	})
}

func TestStagedRowFollowsABodyRebase(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		theirs := strings.NewReplacer("draft", "dropped", "old", "theirs").Replace(planRow)
		for name, tc := range map[string]struct {
			value, body, code string
			conflict          bool
			// want is what the second checkin commits.
			want map[string]string
		}{
			"with a row conflict":      {"accepted", "plan\n", "REBASED", true, map[string]string{"status": `"accepted"`, "summary": `"theirs"`}},
			"with conflicts in both":   {"accepted", "mine\n", "CONFLICTED", true, map[string]string{"status": `"accepted"`, "summary": `"theirs"`}},
			"whose head has the value": {"dropped", "plan\n", "REBASED", false, map[string]string{"status": `"dropped"`, "summary": `"theirs"`}},
		} {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				co := checkOut(t, s, "plan")
				write(t, s, st, WriteStaged, s.set(t, idA, "status", tc.value))
				writeFile(t, co.Path, tc.body)
				commitDocs(t, s, st, map[string]string{planFile: "theirs\n", rowPath(t, idA): theirs})
				kept := "checkout, lock"
				if tc.conflict {
					kept = "checkout, staged row, lock"
				}
				p, out := refuseCheckin(t, s, st, co.Path, tc.code, 5, kept)
				if (detail(p, "fields") == "status") != tc.conflict || (len(out.Rebase.RowConflicts) == 1) != tc.conflict {
					t.Errorf("details = %v, rebase = %+v", p.Details, out.Rebase)
				}
				var left []string
				if tc.conflict {
					left = []string{"status"}
				}
				if d, err := s.Diff(t.Context(), co.Path); err != nil || !slices.Equal(d.StagedFields, left) || !slices.Equal(out.StagedFields, []string{"status"}) {
					t.Errorf("checkin names %v, then diff = %+v, %v; want %v", out.StagedFields, d, err, left)
				}
				writeFile(t, co.Path, "settled\n")
				checkIn(t, s, co.Path)
				got := fields(t, s, st, idA)
				for f, v := range tc.want {
					if got[f] != v {
						t.Errorf("%s = %s, want %s", f, got[f], v)
					}
				}
			})
		}
	})
}

// A rebase that a process died in moves the staged row when it is finished, with
// what was staged in between.
func TestInterruptedRebaseKeepsStagedMetadata(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for n := 1; ; n++ {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			co := checkOut(t, s, "plan")
			write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
			commitDocs(t, s, st, map[string]string{planFile: "theirs\n", rowPath(t, idA): strings.Replace(planRow, "old", "theirs", 1)})
			if !dieInRebase(t, s, n, co.Path) {
				if n == 1 {
					t.Fatal("no rebase ran")
				}
				return
			}
			write(t, s, st, WriteStaged, func() (Written, error) { return s.MetaAdd(t.Context(), Input{Text: idA}, "tags", "z") })
			_, err := s.Checkin(t.Context(), co.Path)
			wantCode(t, err, "REBASED", 5)
			checkIn(t, s, co.Path)
			if got := fields(t, s, st, idA); got["status"] != `"accepted"` || got["summary"] != `"theirs"` || got["tags"] != `["x", "y", "z"]` {
				t.Errorf("step %d: row = %v", n, got)
			}
		}
	})
}

// What is staged after a checkin read the checkout is not lost with it.
func TestStagingDuringCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, stagedBefore := range map[string]bool{"a later value": true, "a first value": false} {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				co := checkOut(t, s, "plan")
				if stagedBefore {
					write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
				}
				writeFile(t, co.Path, "mine\n")
				other := b.open(t, s.layout, s.settings, nil)
				meanwhile(s, func() {
					if _, err := other.MetaSet(t.Context(), Input{Text: idA}, "summary", "later"); err != nil {
						t.Error(err)
					}
				})
				out, err := s.Checkin(t.Context(), co.Path)
				p := wantCode(t, err, "CONFLICT", 5)
				if out.Commit == "" || detail(p, "kept") != "checkout, staged row" {
					t.Errorf("checkin = %+v, details %v", out, p.Details)
				}
				var read []string
				if stagedBefore {
					read = []string{"status"}
				}
				if !slices.Equal(out.StagedFields, read) {
					t.Errorf("checkin names %v, want %v", out.StagedFields, read)
				}
				if d, err := s.Diff(t.Context(), co.Path); err != nil || !slices.Equal(d.StagedFields, []string{"summary"}) {
					t.Errorf("diff = %+v, %v", d, err)
				}
				if got := stagedNames(metaGet(t, s, idA)); !slices.Equal(got, []string{"summary"}) {
					t.Errorf("staged = %v", got)
				}
				s.unhook()
				checkIn(t, s, co.Path)
				got := fields(t, s, st, idA)
				if got["summary"] != `"later"` || (got["status"] == `"accepted"`) != stagedBefore {
					t.Errorf("row = %v", got)
				}
			})
		}
	})
}

func TestResultsNameTheStagedFields(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		both := []string{"status", "tags"}
		stageBoth := func(t *testing.T, s *Stores, st Store) {
			t.Helper()
			write(t, s, st, WriteStaged, func() (Written, error) { return s.MetaAdd(t.Context(), Input{Text: idA}, "tags", "z") })
			write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
		}
		wantDiff := func(t *testing.T, s *Stores, p string, want []string) {
			t.Helper()
			if d, err := s.Diff(t.Context(), p); err != nil || !slices.Equal(d.StagedFields, want) || d.Staged != (len(want) > 0) {
				t.Errorf("diff = %+v, %v; want %v", d, err, want)
			}
		}
		wantDiscard := func(t *testing.T, s *Stores, p string, dropped bool, want []string) {
			t.Helper()
			if d, err := s.Discard(t.Context(), p); err != nil || d.DroppedStaged != dropped || !slices.Equal(d.StagedFields, want) {
				t.Errorf("discard = %+v, %v; want %v", d, err, want)
			}
		}
		t.Run("discard", func(t *testing.T) {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			co := checkOut(t, s, "plan")
			wantDiff(t, s, co.Path, nil)
			stageBoth(t, s, st)
			wantDiff(t, s, co.Path, both)
			wantDiscard(t, s, co.Path, true, both)
		})
		t.Run("checkin", func(t *testing.T) {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			co := checkOut(t, s, "plan")
			stageBoth(t, s, st)
			if out := checkIn(t, s, co.Path); out.Commit == "" || !slices.Equal(out.StagedFields, both) {
				t.Errorf("checkin = %+v", out)
			}
		})
		t.Run("nothing staged", func(t *testing.T) {
			s, _ := b.metaStore(t, docformat.PolicyExclusive)
			if out := checkIn(t, s, checkOut(t, s, "plan").Path); !out.Unchanged || out.StagedFields != nil {
				t.Errorf("checkin = %+v", out)
			}
			wantDiscard(t, s, checkOut(t, s, "plan").Path, false, nil)
		})
		t.Run("staged and set back", func(t *testing.T) {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			co := checkOut(t, s, "plan")
			write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
			write(t, s, st, WriteStaged, s.set(t, idA, "status", "draft"))
			wantDiff(t, s, co.Path, nil)
			wantDiscard(t, s, co.Path, false, nil)
		})
		t.Run("a document never committed", func(t *testing.T) {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			meta := []FieldValue{{Field: "tags", Value: "z"}, {Field: "status", Value: "draft"}}
			co, err := s.Create(t.Context(), "scratch:notes/fresh", meta...)
			if err != nil {
				t.Fatal(err)
			}
			wantDiff(t, s, co.Path, both)
			if out := write(t, s, st, WriteStaged, s.set(t, co.ID, "summary", "new")); !out.New || out.ID != co.ID || out.Address != (docaddress.Address{}) {
				t.Errorf("write = %+v, want a new document with no address", out)
			}
			wantDiscard(t, s, co.Path, true, []string{"status", "summary", "tags"})
			out, err := s.CreateWithBody(t.Context(), "scratch:notes/fresh", []byte("x\n"), meta...)
			if err != nil || out.Commit == "" || !slices.Equal(out.StagedFields, both) {
				t.Errorf("create = %+v, %v", out, err)
			}
		})
		t.Run("a record with no names", func(t *testing.T) {
			s, st := b.metaStore(t, docformat.PolicyExclusive)
			for _, end := range []string{"discard", "checkin"} {
				co := checkOut(t, s, "plan")
				stageBoth(t, s, st)
				opened, err := s.openCheckout(t.Context(), co.Path)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.save(opened, func(r *record) { r.StagedFields = nil }); err != nil {
					t.Fatal(err)
				}
				if d, err := s.Diff(t.Context(), co.Path); err != nil || !d.Staged || d.StagedFields != nil {
					t.Errorf("diff = %+v, %v", d, err)
				}
				if end == "discard" {
					wantDiscard(t, s, co.Path, true, nil)
				} else if out := checkIn(t, s, co.Path); out.Commit == "" || out.StagedFields != nil {
					t.Errorf("checkin = %+v", out)
				}
			}
		})
	})
}

func TestDiscardOfACreateThatDiedNamesItsMetadata(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		create := func(s *Stores) error {
			_, err := s.Create(t.Context(), "scratch:notes/fresh", FieldValue{Field: "tags", Value: "z"}, FieldValue{Field: "status", Value: "draft"})
			return err
		}
		unfinished := 0
		for n := 1; dieAt(t, s, n, create); n++ {
			list, err := s.ListCheckouts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, co := range list {
				if co.Unfinished {
					unfinished++
				}
				out, err := s.Discard(t.Context(), co.Path)
				if err != nil || !out.DroppedStaged || !slices.Equal(out.StagedFields, []string{"status", "tags"}) {
					t.Errorf("run %d: discard = %+v, %v", n, out, err)
				}
			}
			for _, id := range locksOf(t, s, st) {
				forceRelease(t, s, st, id)
			}
		}
		if unfinished == 0 {
			t.Error("no create died between its claim and its copy")
		}
	})
}

// duringRelease runs f once, right before the next write to the host.
func duringRelease(s *Stores, f func()) {
	done := false
	s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		if !done {
			done = true
			f()
		}
		return call()
	}})
}

func TestDiscardReportsWhatItRemoved(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, tc := range map[string]struct {
			meanwhile func(t *testing.T, s, other *Stores, st Store, co Checkout)
			dropped   bool
			want      []string
		}{
			"staged meanwhile": {func(t *testing.T, _, other *Stores, _ Store, _ Checkout) {
				if _, err := other.MetaSet(t.Context(), Input{Text: idA}, "summary", "later"); err != nil {
					t.Error(err)
				}
			}, true, []string{"status", "summary"}},
			"checked in meanwhile": {func(t *testing.T, _, other *Stores, _ Store, co Checkout) {
				if _, err := other.Checkin(t.Context(), co.Path); err != nil {
					t.Error(err)
				}
			}, false, nil},
			"a record made unreadable": {func(t *testing.T, s, _ *Stores, st Store, co Checkout) {
				writeFile(t, s.layout.recordFile(st.Key, co.ID+"-"+co.Ckid), "{")
			}, true, []string{"status"}},
		} {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				co := checkOut(t, s, "plan")
				write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
				other := b.open(t, s.layout, s.settings, nil)
				duringRelease(s, func() { tc.meanwhile(t, s, other, st, co) })
				out, err := s.Discard(t.Context(), co.Path)
				if err != nil || out.DroppedStaged != tc.dropped || !slices.Equal(out.StagedFields, tc.want) {
					t.Errorf("discard = %+v, %v; want %v", out, err, tc.want)
				}
				wantNothingLeft(t, s, st)
			})
		}
	})
}

func TestDiscardWithTheHostDownNamesTheStagedFields(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s, st := b.metaStore(t, docformat.PolicyOptimistic)
	co := checkOut(t, s, "plan")
	write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
	b.host.down.Store(true)
	out, err := s.Discard(t.Context(), co.Path)
	if err != nil || !out.DroppedStaged || !slices.Equal(out.StagedFields, []string{"status"}) || out.Lock != LockNone {
		t.Errorf("discard = %+v, %v", out, err)
	}
}

// A staged value that another writer commits first leaves nothing to commit.
func TestStagedValueAlreadyAtTheHead(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
		setRow(t, s, st, strings.Replace(planRow, "draft", "accepted", 1))
		head := headOf(t, s, st)
		if out := checkIn(t, s, co.Path); !out.Unchanged || out.Lock != LockReleased || headOf(t, s, st) != head ||
			!slices.Equal(out.StagedFields, []string{"status"}) {
			t.Errorf("checkin = %+v", out)
		}
		wantNothingLeft(t, s, st)
	})
}

func TestMetaGet(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		far := b.init(t, s, "far", "")
		b.commit(t, s, far, map[string]string{
			"config.cue":      configWith("far", docformat.PolicyExclusive, "sees: {type: \"relation\"}, words: {type: \"list\"}"),
			idC + "-away.md":  "away",
			rowPath(t, idC):   "sees: [\"" + idA + "\"]\nwords: [\"" + idA + "\"]\n",
			"not-a-member.md": "x",
		})
		b.commit(t, s, st, map[string]string{
			planFile:                         "# The Plan\n",
			rowPath(t, idA):                  "summary: \"old\"\nzeta: 1\nstatus: \"draft\"\norder: \"a0\"\nalpha: true\n",
			rowPath(t, idB):                  "related: [\"" + idA + "\"]\n",
			"notes/" + idA + "-att-flow.png": "12345",
			"notes/" + idA + "-att-data.qqq": "1",
		})
		m := metaGet(t, s, "scratch:notes/plan")
		names := func(m Metadata) []string {
			var out []string
			for _, f := range m.Fields {
				out = append(out, f.Name)
			}
			return out
		}
		if got := names(m); !slices.Equal(got, []string{"order", "status", "summary", "tags", "area", "related", "zeta", "alpha"}) {
			t.Errorf("fields = %v", got)
		}
		if f := metaField(m, "tags"); f.Type != docformat.FieldList || f.Value.Kind() != 0 {
			t.Errorf("tags = %+v", f)
		}
		if !slices.Equal(attachmentLines(m.Attachments), []string{"data.qqq 1 application/octet-stream", "flow.png 5 image/png"}) {
			t.Errorf("attachments = %v", m.Attachments)
		}
		var links []string
		for _, l := range m.BackLinks {
			for _, d := range l.Documents {
				links = append(links, l.Field+" "+d.Address.String())
			}
		}
		if !slices.Equal(links, []string{"related scratch:notes/other", "sees far:away"}) {
			t.Errorf("back-links = %v", links)
		}
		if m.Document.ID != idA || m.Document.Title != "The Plan" || m.Document.Author != "Web Editor" || m.Document.Modified.IsZero() ||
			m.Live != nil || m.ConfigErr != nil || m.Commit != headOf(t, s, st) || m.ByFragment {
			t.Errorf("metadata = %+v", m)
		}

		b.commit(t, s, st, map[string]string{"config.cue": declared + "nonsense: 1\n"})
		m = metaGet(t, s, "plan")
		wantCode(t, m.ConfigErr, "STORE_CONFIG_INVALID", 78)
		if got := names(m); !slices.Equal(got, []string{"summary", "zeta", "status", "order", "alpha"}) {
			t.Errorf("fields with an invalid config = %v", got)
		}
		if len(m.BackLinks) != 2 || len(m.Attachments) != 2 {
			t.Errorf("metadata with an invalid config = %+v", m)
		}
		if b.host == nil {
			_, err := s.set(t, idA, "status", "accepted")()
			wantCode(t, err, "STORE_CONFIG_INVALID", 78)
		}
		b.commit(t, s, st, map[string]string{"config.cue": gone})
		_, err := s.MetaGet(t.Context(), Input{Text: "plan"})
		wantCode(t, err, "STORE_CONFIG_MISSING", 78)
	})
}

func TestMetadataOfANewDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co, err := s.Create(t.Context(), "scratch:notes/new", FieldValue{"tags", "a,b"}, FieldValue{"status", "draft"}, FieldValue{"tags", "b, c"}, FieldValue{"related", "scratch:notes/plan, scratch:notes/other"},
			FieldValue{"summary", "Working a ticket, start to finish"})
		if err != nil {
			t.Fatal(err)
		}
		write(t, s, st, WriteStaged, func() (Written, error) { return s.AddAliases(t.Context(), Input{Text: co.ID}, "old-1") })
		write(t, s, st, WriteStaged, func() (Written, error) {
			return s.Order(t.Context(), Input{Text: co.ID}, Place{Rank: RankBefore, Target: Input{Text: "scratch:notes/other"}})
		})
		m := metaGet(t, s, co.ID)
		if got := stagedNames(m); len(got) != len(m.Fields) || !slices.Equal(got, []string{"order", "aliases", "status", "summary", "tags", "related"}) || !m.New {
			t.Errorf("metadata = %+v", m)
		}
		checkIn(t, s, co.Path)
		want := map[string]string{"order": `"a0V"`, "aliases": `["old-1"]`, "status": `"draft"`, "summary": `"Working a ticket, start to finish"`,
			"tags": `["a", "b", "c"]`, "related": `["` + idA + `", "` + idB + `"]`}
		if got := fields(t, s, st, co.ID); !maps.Equal(got, want) {
			t.Errorf("row = %v", got)
		}
		if got := metaGet(t, s, "old-1"); got.Address.String() != "scratch:notes/new" {
			t.Errorf("alias names %s", got.Address)
		}
	})
}

func TestCreateWithBodyAndMetadata(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		before := headOf(t, s, st)
		out, err := s.CreateWithBody(t.Context(), "scratch:notes/new", []byte("body\n"), FieldValue{"status", "accepted"}, FieldValue{"tags", "a"})
		if err != nil {
			t.Fatal(err)
		}
		if parent, err := s.repo(st).run(t.Context(), nil, "rev-parse", "main^"); err != nil || strings.TrimSpace(string(parent)) != before {
			t.Errorf("more than one commit: %s, %v", parent, err)
		}
		if got := fields(t, s, st, out.ID); got["status"] != `"accepted"` || got["tags"] != `["a"]` {
			t.Errorf("row = %v", got)
		}
		noTransactions(t, s)
		for name, tc := range map[string]struct {
			meta []FieldValue
			code string
			exit int
		}{
			"bad value":          {[]FieldValue{{"tags", "a"}, {"status", "odd"}}, "INVALID_VALUE", 2},
			"blank item":         {[]FieldValue{{"tags", "a"}, {"tags", " "}}, "INVALID_VALUE", 2},
			"blank part":         {[]FieldValue{{"tags", "a,,b"}}, "INVALID_VALUE", 2},
			"unknown field":      {[]FieldValue{{"owner", "a"}}, "INVALID_ARGUMENT", 2},
			"order":              {[]FieldValue{{"order", "a1"}}, "INVALID_ARGUMENT", 2},
			"scalar given twice": {[]FieldValue{{"status", "draft"}, {"status", "draft"}}, "INVALID_ARGUMENT", 2},
			"missing target":     {[]FieldValue{{"related", "scratch:none"}}, "NOT_FOUND", 3},
		} {
			t.Run(name, func(t *testing.T) {
				head := headOf(t, s, st)
				_, err := s.CreateWithBody(t.Context(), "scratch:notes/newer", []byte("body\n"), tc.meta...)
				if p := wantCode(t, err, tc.code, tc.exit); name == "order" && !strings.Contains(p.Fix, "kb order <id> <position>") {
					t.Errorf("fix = %q", p.Fix)
				}
				wantNothingLeft(t, s, st)
				if headOf(t, s, st) != head {
					t.Error("the branch moved")
				}
			})
		}
		s.unhook()
		_, err = s.CreateWithBody(t.Context(), "scratch:notes/newer", []byte("<<<<<<< "+mineLabel+"\n"), FieldValue{"status", "draft"})
		if p := wantCode(t, err, "CONFLICT_MARKERS", 2); p.Code == "" {
			t.Error("no code")
		}
		recs, err := s.records(st.Key)
		if err != nil || len(recs) != 1 || !strings.Contains(recs[0].StagedRow, "draft") {
			t.Errorf("records = %+v, %v", recs, err)
		}
	})
}

// writes are every operation that writes to a document.
func writes(t *testing.T) map[string]func(*Stores, string) error {
	ctx := t.Context()
	in := func(doc string) Input { return Input{Text: doc} }
	return map[string]func(*Stores, string) error{
		"set":   func(s *Stores, d string) error { _, err := s.MetaSet(ctx, in(d), "status", "accepted"); return err },
		"order": func(s *Stores, d string) error { _, err := s.Order(ctx, in(d), Place{Rank: RankLast}); return err },
		// No two documents can be given the same alias.
		"alias": func(s *Stores, d string) error {
			_, err := s.AddAliases(ctx, in(d), "old-"+strings.NewReplacer(":", "-", "/", "-").Replace(d))
			return err
		},
		"move": func(s *Stores, d string) error { _, err := s.Move(ctx, in(d), "scratch:live/plan", nil); return err },
		"rename": func(s *Stores, d string) error {
			_, err := s.Move(ctx, in(d), "scratch:notes/renamed", nil)
			return err
		},
		"delete": func(s *Stores, d string) error { _, err := s.Delete(ctx, in(d)); return err },
	}
}

func staging(name string) bool { return name == "set" || name == "order" || name == "alias" }

func TestWritesOfDocumentsWithNoRow(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, op := range writes(t) {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				commitDocs(t, s, st, map[string]string{"notes/loose.md": "loose"})
				noTransactions(t, s)
				p := wantCode(t, op(s, "scratch:notes/loose"), "UNREGISTERED", 5)
				if !strings.Contains(p.Fix, "kb checkout scratch:notes/loose") {
					t.Errorf("fix = %q", p.Fix)
				}
				s.unhook()
				loose := checkOut(t, s, "scratch:notes/loose")
				fresh, err := s.Create(t.Context(), "scratch:notes/new")
				if err != nil {
					t.Fatal(err)
				}
				for doc, co := range map[string]Checkout{"scratch:notes/loose": loose, fresh.ID: fresh} {
					err := op(s, doc)
					if staging(name) {
						if err != nil {
							t.Errorf("%s: %v", doc, err)
						}
						checkIn(t, s, co.Path)
						continue
					}
					if p := wantCode(t, err, "CHECKED_OUT", 5); detail(p, "checkout_path") != co.Path || detail(p, "age") == "" {
						t.Errorf("details = %v", p.Details)
					}
				}
			})
		}
	})
}

func TestWritesBesideAStaleCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, op := range writes(t) {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				co := checkOut(t, s, "plan")
				write(t, s, st, WriteStaged, s.set(t, idA, "summary", "mine"))
				fresh, err := s.Create(t.Context(), "scratch:notes/new", FieldValue{"status", "draft"})
				if err != nil {
					t.Fatal(err)
				}
				if !staging(name) {
					wantCode(t, op(s, idA), "CHECKED_OUT", 5)
				}
				// A lock that cannot be read makes nothing stale.
				s.hook(hooks{readLock: func() error { return errors.New("unreachable") }})
				wantCode(t, op(s, idA), "UPSTREAM_ERROR", 75)
				m := metaGet(t, s, idA)
				wantCode(t, m.LiveErr, "UPSTREAM_ERROR", 75)
				if m.Live == nil || !slices.Equal(stagedNames(m), []string{"summary"}) {
					t.Errorf("metadata = %+v", m)
				}
				s.unhook()

				forceRelease(t, s, st, idA)
				forceRelease(t, s, st, fresh.ID)
				before := stateOf(t, s, st)
				files := filesIn(t, filepath.Dir(co.Path))
				record := func() string {
					rec, err := s.readRecord(st.Key, idA+"-"+co.Ckid)
					if err != nil {
						t.Fatal(err)
					}
					return rec.StagedRow
				}
				row := record()
				if m := metaGet(t, s, idA); m.Live != nil || len(stagedNames(m)) > 0 {
					t.Errorf("metadata = %+v", m)
				}
				if m := metaGet(t, s, fresh.ID); len(m.Fields) > 0 {
					t.Errorf("new document = %+v", m)
				}
				head := headOf(t, s, st)
				if err := op(s, idA); err != nil || headOf(t, s, st) == head && name != "order" {
					t.Errorf("write = %v", err)
				}
				wantCode(t, op(s, fresh.ID), "UNREGISTERED", 5)
				if !slices.Equal(stateOf(t, s, st), before) || !maps.Equal(filesIn(t, filepath.Dir(co.Path)), files) || record() != row {
					t.Error("the stale checkout changed")
				}
				if left := locksOf(t, s, st); len(left) > 0 {
					t.Errorf("locks = %v", left)
				}
			})
		}
	})
}

func TestWritesBesideAnUnfinishedCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, op := range writes(t) {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyOptimistic)
				co := checkOut(t, s, "plan")
				opened, err := s.openCheckout(t.Context(), co.Path)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.save(opened, func(r *record) { r.Base, r.BaseDir, r.RowBase, r.RowBaseDir = "", "", "", "" }); err != nil {
					t.Fatal(err)
				}
				noTransactions(t, s)
				if p := wantCode(t, op(s, idA), "CHECKED_OUT", 5); detail(p, "checkout_path") != filepath.Dir(co.Path) {
					t.Errorf("details = %v", p.Details)
				}
				if m := metaGet(t, s, idA); m.Live == nil || len(stagedNames(m)) > 0 {
					t.Errorf("metadata = %+v", m)
				}
				_ = st
			})
		}
	})
}

func TestPolicyOfWrites(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		config := func(notes, live string) string {
			return declared + "name: \"scratch\"\npolicy: {default: \"optimistic\", paths: {notes: \"" + notes + "\", live: \"" + live + "\"}}\nfields: {" + testFields + "}\n"
		}
		for name, op := range writes(t) {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				commitDocs(t, s, st, map[string]string{"notes/" + idC + "-last.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
				refused := func(what, code string, exit int) {
					t.Helper()
					head := headOf(t, s, st)
					p := wantCode(t, op(s, idA), code, exit)
					if headOf(t, s, st) != head {
						t.Errorf("%s: the branch moved", what)
					}
					if code == "LOCKED" && detail(p, "holder") != "Bob" {
						t.Errorf("%s: details = %v", what, p.Details)
					}
				}
				noTransactions(t, s)
				setReadOnly(t, s, "scratch", true)
				refused("read-only machine", "READONLY", 4)
				setReadOnly(t, s, "scratch", false)
				commitDocs(t, s, st, map[string]string{"config.cue": config("readonly", "exclusive")})
				refused("readonly", "READONLY", 4)
				commitDocs(t, s, st, map[string]string{"config.cue": gone})
				refused("no config", "STORE_CONFIG_MISSING", 78)
				commitDocs(t, s, st, map[string]string{"config.cue": "odd: 1\n"})
				refused("bad config", "STORE_CONFIG_INVALID", 78)

				lockElsewhere(t, s, st, idA)
				for _, policy := range []string{"exclusive", "optimistic"} {
					commitDocs(t, s, st, map[string]string{"config.cue": config(policy, policy)})
					refused(policy, "LOCKED", 5)
				}
				forceRelease(t, s, st, idA)

				// The policy at each attempt's head is the one that counts.
				s.unhook()
				meanwhile(s, func() { commitDocs(t, s, st, map[string]string{"config.cue": config("readonly", "optimistic")}) })
				wantCode(t, op(s, idA), "READONLY", 4)
				if left := locksOf(t, s, st); len(left) > 0 {
					t.Errorf("locks = %v", left)
				}
				commitDocs(t, s, st, map[string]string{"config.cue": config("optimistic", "optimistic")})
				tries, locked := 0, []int(nil)
				s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
					if movesBranch(tx) {
						locked = append(locked, len(tx.Updates)-1)
						if tries++; tries == 1 {
							commitDocs(t, s, st, map[string]string{"config.cue": config("exclusive", "optimistic")})
						}
					}
					return call()
				}})
				if err := op(s, idA); err != nil || !slices.Equal(locked, []int{0, 1}) {
					t.Errorf("write = %v, locks settled by each write %v", err, locked)
				}
				wantNothingLeft(t, s, st)
			})
		}
	})
}

func TestCommandLockThatEnds(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, op := range writes(t) {
			t.Run(name, func(t *testing.T) {
				start := func() (*Stores, Store, string) {
					s, st := b.metaStore(t, docformat.PolicyExclusive)
					commitDocs(t, s, st, map[string]string{"notes/" + idC + "-last.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
					return s, st, headOf(t, s, st)
				}

				s, st, head := start()
				meanwhile(s, func() { forceRelease(t, s, st, idA) })
				if p := wantCode(t, op(s, idA), "LOCK_BUSY", 75); p.RetryAfter == "" || headOf(t, s, st) != head {
					t.Errorf("payload = %+v", p)
				}
				wantNothingLeft(t, s, st)

				s, st, head = start()
				s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
					if movesBranch(tx) {
						return "", githost.Usage{}, &githost.RateLimitedError{RetryAfter: time.Minute, Err: errors.New("slow down")}
					}
					return call()
				}})
				began := time.Now()
				if p := wantCode(t, op(s, idA), "RATE_LIMITED", 75); p.RetryAfter != "1m" || headOf(t, s, st) != head || time.Since(began) > 30*time.Second {
					t.Errorf("payload = %+v", p)
				}
				wantNothingLeft(t, s, st)

				// The hold's deadline passes while other writers keep moving the branch.
				s, st, _ = start()
				clock := ageLocks(s, 48*time.Second)
				s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
					defer clock.after(tx)
					if movesBranch(tx) {
						commitDocs(t, s, st, map[string]string{"notes/elsewhere.txt": time.Now().String()})
						time.Sleep(600 * time.Millisecond)
					}
					return call()
				}})
				p := wantCode(t, op(s, idA), "CONTENDED", 75)
				if strings.Contains(p.Message, "each of 8") {
					t.Errorf("message = %q, want the deadline to end it", p.Message)
				}
				wantNothingLeft(t, s, st)
			})
		}
	})
}

func TestContendedOneShot(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		s.sleep = func(context.Context, time.Duration) error { return nil }
		s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			if movesBranch(tx) {
				commitDocs(t, s, st, map[string]string{"notes/elsewhere.txt": time.Now().String()})
			}
			return call()
		}})
		out, err := s.set(t, idA, "status", "accepted")()
		wantCode(t, err, "CONTENDED", 75)
		if out.Cost.BranchAttempts != branchAttempts {
			t.Errorf("cost = %+v", out.Cost)
		}
		wantNothingLeft(t, s, st)
	})
}

func TestUnresolvedOneShot(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, lands := range map[string]bool{"landed": true, "did not land": false} {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyOptimistic)
				dropReply(s, lands)
				p := wantCode(t, func() error { _, err := s.set(t, idA, "status", "accepted")(); return err }(), "UPSTREAM_ERROR", 75)
				if !strings.Contains(p.Fix, "kb meta get scratch:notes/plan") {
					t.Errorf("fix = %q", p.Fix)
				}
				s.unhook()
				want := WriteCommitted
				if lands {
					want = WriteUnchanged
				}
				write(t, s, st, want, s.set(t, idA, "status", "accepted"))
			})
		}
	})
}

func TestRowThatCannotBeWritten(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		setRow(t, s, st, "status: \"odd\"\ntags: \"text\"\n")
		_, err := s.set(t, idA, "summary", "x")()
		if p := wantCode(t, err, "SCHEMA_INVALID", 5); !strings.Contains(p.Fix, "kb checkout scratch:notes/plan") {
			t.Errorf("fix = %q", p.Fix)
		}
		_, err = s.MetaAdd(t.Context(), Input{Text: idA}, "tags", "a")
		wantCode(t, err, "SCHEMA_INVALID", 5)
		setRow(t, s, st, "status: \n")
		_, err = s.set(t, idA, "summary", "x")()
		wantCode(t, err, "SCHEMA_INVALID", 5)
		if m := metaGet(t, s, idA); m.Document.RowError == "" || metaField(m, "status").Value.Kind() != 0 {
			t.Errorf("metadata = %+v", m)
		}
		wantNothingLeft(t, s, st)
	})
}

// A head row that cannot be read keeps the staged row and its base.
func TestStagedRowOverAnUnreadableHead(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
		commitDocs(t, s, st, map[string]string{planFile: "theirs\n", rowPath(t, idA): "status: \n"})
		refuseCheckin(t, s, st, co.Path, "REBASED", 5, "checkout, staged row, lock")
		refuseCheckin(t, s, st, co.Path, "SCHEMA_INVALID", 5, "checkout, staged row, lock")
		setRow(t, s, st, strings.Replace(planRow, "draft", "dropped", 1))
		refuseCheckin(t, s, st, co.Path, "ROW_CONFLICT", 5, "checkout, staged row, lock")
		checkIn(t, s, co.Path)
		if got := field(t, s, st, idA, "status"); got != "accepted" {
			t.Errorf("status = %s", got)
		}
	})
}

func TestMergeRows(t *testing.T) {
	t.Parallel()
	row := func(src string) docformat.Row {
		r, err := docformat.DecodeRow([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for name, tc := range map[string]struct{ base, head, mine, want, conflicts string }{
		"one side each":       {`a: "1", b: "1"`, `a: "2", b: "1"`, `a: "1", b: "2"`, `a: "2", b: "2"`, ""},
		"equal changes":       {`a: "1"`, `a: "2"`, `a: "2"`, `a: "2"`, ""},
		"different changes":   {`a: "1"`, `a: "2"`, `a: "3"`, `a: "3"`, "a"},
		"removed and changed": {`a: "1"`, `a: "2"`, ``, ``, "a"},
		"removed by mine":     {`a: "1"`, `a: "1"`, ``, ``, ""},
		"both removed":        {`a: "1"`, ``, ``, ``, ""},
		"lists":               {`l: ["a", "b", "c"]`, `l: ["b", "c", "d"]`, `l: ["a", "c", "e"]`, `l: ["c", "d", "e"]`, ""},
		"list both created":   {``, `l: ["a"]`, `l: ["b"]`, `l: ["a", "b"]`, ""},
		"list both emptied":   {`l: ["a", "b"]`, `l: ["a"]`, `l: ["b"]`, ``, ""},
		"list to a string":    {`l: ["a"]`, `l: "x"`, `l: ["a", "b"]`, `l: ["a", "b"]`, "l"},
		"store's own fields":  {`created: "1", changed: "1"`, `created: "2", changed: "2"`, `created: "3", changed: "3"`, `created: "2", changed: "2"`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, conflicts := mergeRows(row(tc.base), row(tc.head), row(tc.mine))
			want := row(tc.want)
			if !maps.EqualFunc(got, want, docformat.Value.Equal) || strings.Join(conflictFields(conflicts), ",") != tc.conflicts {
				t.Errorf("merged %v, conflicts %v, want %v", got, conflicts, want)
			}
		})
	}
}
