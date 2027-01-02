package docindex

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
)

func paths(docs []Document) []string {
	var out []string
	for _, d := range docs {
		out = append(out, d.Path)
	}
	return out
}

func search(t testing.TB, x *Index, stores []string, input string) []Document {
	t.Helper()
	page, err := x.Search(t.Context(), SearchQuery{Stores: stores, Input: input})
	if err != nil {
		t.Fatalf("Search(%q): %v", input, err)
	}
	return page.Items
}

func assertSearch(t testing.TB, x *Index, stores []string, input string, want ...string) {
	t.Helper()
	got := paths(search(t, x, stores, input))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("Search(%q) = %q, want %q", input, got, want)
	}
}

func assertPaths(t testing.TB, what string, docs []Document, err error, want ...string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if got := paths(docs); !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func TestContentWrittenOutsideKbNeverFailsABuild(t *testing.T) {
	t.Parallel()
	r := newRepo()
	broken := "status: string"
	head := r.commit("", edit{
		"notes/plan.md":                "a hand written plan about zebras",
		idA + "-twin.md":               "first",
		"copies/" + idA + "-twin.md":   "second",
		"notes/" + idB + "-same.md":    "third",
		"notes/" + idC + "-same.md":    "fourth",
		idD + "-broken.md":             "walrus",
		rowPath(t, idD):                broken,
		"stray.txt":                    "ownerless",
		idE + "-wrong.txt":             "invalid",
		".meta/bf/" + idA + ".cue":     `status: "at its SHA-256 path"`,
		".other/" + idB + "-hidden.md": "hidden",
	})
	x := built(t, alpha, head, r)
	ctx, stores := t.Context(), []string{alpha.Key}

	docs, err := x.ByAddress(ctx, stores, "notes/plan")
	assertPaths(t, "unregistered by address", docs, err, "notes/plan.md")
	if d := docs[0]; d.ID != "" || d.Row != nil || d.Name != "plan" {
		t.Errorf("unregistered document = %+v", d)
	}
	assertSearch(t, x, stores, "zebras", "notes/plan.md")

	docs, err = x.ByID(ctx, stores, idA)
	assertPaths(t, "two files of one id", docs, err, idA+"-twin.md", "copies/"+idA+"-twin.md")
	for _, d := range docs {
		if d.Row != nil || d.RowError != "" {
			t.Errorf("%s: row = %v, error = %q, want neither from a row at another path", d.Path, d.Row, d.RowError)
		}
	}
	docs, err = x.ByAddress(ctx, stores, "notes/same")
	assertPaths(t, "two files of one address", docs, err, "notes/"+idB+"-same.md", "notes/"+idC+"-same.md")

	docs, err = x.ByID(ctx, stores, idD)
	assertPaths(t, "broken row", docs, err, idD+"-broken.md")
	if d := docs[0]; d.Row != nil || d.RowError == "" {
		t.Errorf("row = %v, error = %q, want only the error", d.Row, d.RowError)
	}
	assertSearch(t, x, stores, "walrus", idD+"-broken.md")

	if got := len(search(t, x, stores, "alpha")); got != 6 {
		t.Errorf("indexed %d documents, want 6", got)
	}
}

func TestSearchRanksStoresTogetherAndBackLinksCrossThem(t *testing.T) {
	t.Parallel()
	r := newRepo()
	a := r.commit("", edit{
		idA + "-a.md":   "narwhal appears once in this long body of other words and words and words",
		rowPath(t, idA): `related: ["` + idB + `"]`,
	})
	b := r.commit("", edit{idB + "-narwhal.md": "# Narwhal\nnarwhal"})
	x := built(t, alpha, a, r)
	update(t, x, bravo, b, r)
	stores := []string{alpha.Key, bravo.Key}

	docs := search(t, x, stores, "narwhals")
	assertPaths(t, "ranking", docs, nil, idB+"-narwhal.md", idA+"-a.md")
	if docs[0].Store != bravo || docs[1].Store != alpha {
		t.Errorf("stores = %v, %v", docs[0].Store, docs[1].Store)
	}

	links, err := x.BackLinks(t.Context(), stores, idB)
	if err != nil || len(links) != 1 {
		t.Fatalf("BackLinks = %v, %v", links, err)
	}
	if l := links[0]; l.Field != "related" || l.Document.Store != alpha || l.Document.ID != idA {
		t.Errorf("link = %+v", l)
	}
	links, err = x.BackLinks(t.Context(), []string{bravo.Key}, idB)
	if err != nil || len(links) != 0 {
		t.Errorf("BackLinks outside the holding store = %v, %v", links, err)
	}
}

func TestBackLinksCoverEveryListFieldButAliases(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{
		idA + "-a.md": "a",
		rowPath(t, idA): fmt.Sprintf(`tags: ["%s", "not-an-id"], seen: ["%s", 1], aliases: ["%s"], single: "%s"`,
			idB, idB, idB, idB),
		"config.cue": "this is never read {",
	})
	x := built(t, alpha, head, r)
	links, err := x.BackLinks(t.Context(), []string{alpha.Key}, idB)
	if err != nil {
		t.Fatal(err)
	}
	var fields []string
	for _, l := range links {
		fields = append(fields, l.Field)
	}
	if want := []string{"seen", "tags"}; !slices.Equal(fields, want) {
		t.Errorf("fields = %q, want %q", fields, want)
	}
	docs, err := x.ByAlias(t.Context(), []string{alpha.Key}, idB)
	assertPaths(t, "ByAlias", docs, err, idA+"-a.md")
}

func TestSearchFindsAddressFilenameAndName(t *testing.T) {
	t.Parallel()
	r := newRepo()
	file := "designs/" + idA + "-checkin-flow.md"
	head := r.commit("", edit{
		file:                    "nothing relevant",
		idB + "-other.md":       "unrelated",
		rowPath(t, idA):         `status: "accepted", tags: ["storage"]`,
		"designs/" + idC + ".x": "ownerless",
	})
	x := built(t, alpha, head, r)
	stores := []string{alpha.Key}
	for _, input := range []string{
		"alpha:designs/checkin-flow", idA + "-checkin-flow.md", "checkin-flow", "designs checkin",
		"accepted", "storage", idA,
	} {
		assertSearch(t, x, stores, input, file)
	}
	// No input is a syntax error: operators are words, and no words match nothing.
	for _, input := range []string{`"checkin" AND`, "NEAR(", "", "  ", `"`, "-:*()^", "\x00"} {
		assertSearch(t, x, stores, input)
	}
	assertSearch(t, x, nil, "checkin")

	docs, err := x.ByAddress(t.Context(), stores, "designs/checkin-flow")
	assertPaths(t, "ByAddress", docs, err, file)
	if docs[0].Address != "designs/checkin-flow" {
		t.Errorf("address = %q", docs[0].Address)
	}
}

func TestSearchTitles(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{
		idA + "-kestrel.md": "no heading here",
		idB + "-b.md":       "intro\n\n# The *Real* Title #\n",
	})
	x := built(t, alpha, head, r)
	stores := []string{alpha.Key}
	for input, want := range map[string]string{"kestrel": "", "real": "The *Real* Title"} {
		docs := search(t, x, stores, input)
		if len(docs) != 1 || docs[0].Title != want {
			t.Errorf("Search(%q) = %+v, want one titled %q", input, docs, want)
		}
	}
}

func TestEmptyFiles(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{idA + "-a.md": "", rowPath(t, idA): ""})
	x := built(t, alpha, head, r)
	docs, err := x.ByID(t.Context(), []string{alpha.Key}, idA)
	assertPaths(t, "ByID", docs, err, idA+"-a.md")
	if d := docs[0]; d.Row == nil || len(d.Row) != 0 || d.RowError != "" || d.Title != "" {
		t.Errorf("document = %+v, want an empty row", d)
	}
}

func TestByIDPrefix(t *testing.T) {
	t.Parallel()
	r := newRepo()
	one, two := "abcd222222", "abcd333333"
	head := r.commit("", edit{
		"d/" + one + "-a.md": "a", "d/" + two + "-b.md": "b",
		"d/e/abcd444444-c.md": "c", "abcd555555-top.md": "top",
	})
	x := built(t, alpha, head, r)
	ctx, stores := t.Context(), []string{alpha.Key}

	if _, err := x.ByIDPrefix(ctx, stores, "d", "abc"); !errors.Is(err, ErrPrefixTooShort) {
		t.Errorf("3 characters: err = %v", err)
	}
	docs, err := x.ByIDPrefix(ctx, stores, "d", "abcd")
	assertPaths(t, "ambiguous prefix", docs, err, "d/"+one+"-a.md", "d/"+two+"-b.md")
	docs, err = x.ByIDPrefix(ctx, stores, "d", "abcd3")
	assertPaths(t, "unique prefix", docs, err, "d/"+two+"-b.md")
	docs, err = x.ByIDPrefix(ctx, stores, "", "abcd")
	assertPaths(t, "top directory", docs, err, "abcd555555-top.md")
	docs, err = x.ByIDPrefix(ctx, stores, "d", "abc%")
	assertPaths(t, "no wildcard", docs, err)
}

func TestCandidatesAndAttachments(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{
		"d/" + idA + "-a.md": "a", "d/" + idB + "-a.md": "b", "plain.md": "p",
		"d/" + idA + "-att-z.png": "z", "elsewhere/" + idA + "-att-b.svg": "b",
	})
	x := built(t, alpha, head, r)
	got, err := x.Candidates(t.Context(), []string{alpha.Key, "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Candidate{{alpha, "d/a", "a", idA}, {alpha, "d/a", "a", idB}, {alpha, "plain", "plain", ""}}
	if !slices.Equal(got, want) {
		t.Errorf("Candidates = %v, want %v", got, want)
	}
	atts, err := x.Attachments(t.Context(), alpha.Key, idA)
	if err != nil {
		t.Fatal(err)
	}
	wantAtts := []Attachment{
		{"b.svg", "elsewhere/" + idA + "-att-b.svg"}, {"z.png", "d/" + idA + "-att-z.png"},
	}
	if !slices.Equal(atts, wantAtts) {
		t.Errorf("Attachments = %v, want %v", atts, wantAtts)
	}
}

func entryNames(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		switch e.Kind {
		case EntryStore:
			out = append(out, e.Store.Name+":")
		case EntryDirectory:
			out = append(out, e.Store.Name+":"+e.Dir+"/")
		case EntryDocument:
			out = append(out, e.Store.Name+":"+e.Document.Path)
		}
	}
	return out
}

// pages walks every page of a listing, checking that each reports one total
// and its own offset.
func pages(t testing.TB, x *Index, q ListQuery) []string {
	t.Helper()
	var out []string
	total := -1
	for {
		page, err := x.List(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		if total >= 0 && page.Total != total {
			t.Errorf("total changed from %d to %d", total, page.Total)
		}
		total = page.Total
		if page.Offset != len(out) {
			t.Errorf("offset = %d, want %d", page.Offset, len(out))
		}
		out = append(out, entryNames(page.Items)...)
		if page.Next == "" {
			break
		}
		q.Cursor = page.Next
	}
	if len(out) != total {
		t.Errorf("listed %d entries, total %d", len(out), total)
	}
	return out
}

func listFixture(t *testing.T) (*Index, *repo, string) {
	t.Helper()
	r := newRepo()
	head := r.commit("", edit{
		"d/" + idA + "-a.md": "a", rowPath(t, idA): `order: "a1"`,
		"d/" + idC + "-c.md": "c", rowPath(t, idC): `order: "a0"`,
		"d/" + idB + "-b.md": "b", rowPath(t, idB): `order: "a0"`,
		"d/" + idD + "-d.md": "d", rowPath(t, idD): `order: "!"`,
		"d/plain.md":               "p",
		"d/b/" + idE + "-e.md":     "e",
		"d/a/deep/plain.md":        "deep",
		"d/a-z/plain.md":           "dash",
		"other/plain.md":           "other",
		"d/empty/" + idE + "-x.go": "not a document",
	})
	return built(t, alpha, head, r), r, head
}

func TestListPagesSubdirectoriesThenDocumentsInOrder(t *testing.T) {
	t.Parallel()
	x, _, _ := listFixture(t)
	want := []string{
		"alpha:d/a/", "alpha:d/a-z/", "alpha:d/b/",
		"alpha:d/" + idB + "-b.md", "alpha:d/" + idC + "-c.md", "alpha:d/" + idA + "-a.md",
		"alpha:d/plain.md", "alpha:d/" + idD + "-d.md",
	}
	for limit := range len(want) + 2 {
		got := pages(t, x, ListQuery{Stores: []string{alpha.Key}, Filter: PrefixFilter("d/"), Paging: Paging{Limit: limit}})
		if !slices.Equal(got, want) {
			t.Errorf("limit %d: %q, want %q", limit, got, want)
		}
	}
	top := pages(t, x, ListQuery{Stores: []string{alpha.Key}})
	if want := []string{"alpha:d/", "alpha:other/"}; !slices.Equal(top, want) {
		t.Errorf("top = %q, want %q", top, want)
	}
}

func TestListBreaksEmptyOrderKeyTiesByID(t *testing.T) {
	t.Parallel()
	// The no-row id sorts after both empty keys. A missing row is NULL and a
	// rejected or absent order field is stored as "", so the raw column would
	// put the no-row document first.
	rejected, noOrder, noRow := "bbbbbbbbbb", "mmmmmmmmmm", "tttttttttt"
	r := newRepo()
	head := r.commit("", edit{
		"d/" + rejected + "-bad.md": "bad", rowPath(t, rejected): `order: "!"`,
		"d/" + noOrder + "-none.md": "none", rowPath(t, noOrder): `status: "draft"`,
		"d/" + noRow + "-missing.md": "missing",
	})
	x := built(t, alpha, head, r)
	want := []string{
		"alpha:d/" + rejected + "-bad.md",
		"alpha:d/" + noOrder + "-none.md",
		"alpha:d/" + noRow + "-missing.md",
	}
	for _, q := range []ListQuery{
		{Stores: []string{alpha.Key}, Filter: PrefixFilter("d/")},
		{Stores: []string{alpha.Key}, Filter: PrefixFilter("d/"), Tree: true},
	} {
		if got := pages(t, x, q); !slices.Equal(got, want) {
			t.Errorf("tree %v: %q, want %q", q.Tree, got, want)
		}
	}
}

func TestListStoresInNameOrder(t *testing.T) {
	t.Parallel()
	x, r, head := listFixture(t)
	// The key sorts after alpha's, the name before it.
	early := Store{Key: "k-zz", Name: "aardvark", Kind: document}
	update(t, x, early, head, r)
	stores := []string{alpha.Key, early.Key}

	got := pages(t, x, ListQuery{Stores: stores, Paging: Paging{Limit: 1}})
	want := []string{"aardvark:d/", "aardvark:other/", "alpha:d/", "alpha:other/"}
	if !slices.Equal(got, want) {
		t.Errorf("plain = %q, want %q", got, want)
	}

	tree := func(store string) []string {
		var out []string
		for _, p := range []string{
			"d/a/", "d/a/deep/", "d/a/deep/plain.md", "d/a-z/", "d/a-z/plain.md", "d/b/", "d/b/" + idE + "-e.md",
			"d/" + idB + "-b.md", "d/" + idC + "-c.md", "d/" + idA + "-a.md", "d/plain.md", "d/" + idD + "-d.md",
		} {
			out = append(out, store+":"+p)
		}
		return out
	}
	got = pages(t, x, ListQuery{Stores: stores, Filter: PrefixFilter("d/"), Tree: true, Paging: Paging{Limit: 3}})
	if want := append(tree("aardvark"), tree("alpha")...); !slices.Equal(got, want) {
		t.Errorf("tree = %q, want %q", got, want)
	}
}

func TestListMatches(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{
		"plans/" + idA + "-rollout.md": "a", "plans/sub/" + idB + "-old-plan.md": "b", "plan/x.md": "x",
		"deploy/plan/y.md": "y", "100%_a.md": "odd", "Upper/Case.md": "u",
	})
	x := built(t, alpha, head, r)
	empty := newRepo()
	update(t, x, bravo, empty.commit("", edit{}), empty)
	stores := []string{alpha.Key, bravo.Key, "unknown"}
	names := map[string][]string{alpha.Key: {"first"}, "unknown": {"first"}}
	rollout, old, xmd, ymd := "alpha:plans/"+idA+"-rollout.md", "alpha:plans/sub/"+idB+"-old-plan.md", "alpha:plan/x.md", "alpha:deploy/plan/y.md"
	for _, tc := range []struct {
		filter Filter
		tree   bool
		want   []string
	}{
		{TextFilter("plan"), false, []string{"alpha:deploy/plan/", "alpha:plan/", "alpha:plans/", old}},
		{TextFilter("plan"), true, []string{"alpha:deploy/plan/", ymd, "alpha:plan/", xmd, "alpha:plans/", "alpha:plans/sub/", old, rollout}},
		{TextFilter("/plan/"), false, []string{"alpha:deploy/plan/", "alpha:plan/"}},
		{TextFilter("s/r"), false, []string{rollout}},
		{TextFilter("/"), false, []string{"alpha:Upper/", "alpha:deploy/", "alpha:deploy/plan/", "alpha:plan/", "alpha:plans/", "alpha:plans/sub/"}},
		{TextFilter("%"), false, []string{"alpha:100%_a.md"}},
		{TextFilter("_"), false, []string{"alpha:100%_a.md"}},
		{TextFilter("UPPER/C"), false, []string{"alpha:Upper/Case.md"}},
		{TextFilter("upper"), false, []string{"alpha:Upper/Case.md"}},
		// The one match is opened, and the one directory in it is not.
		{TextFilter("depl"), false, []string{"alpha:deploy/plan/"}},
		{TextFilter("depl"), true, []string{"alpha:deploy/plan/", ymd}},
		{PrefixFilter("deploy/"), false, []string{"alpha:deploy/plan/"}},
		{PrefixFilter("dep"), false, []string{"alpha:deploy/plan/"}},
		{PrefixFilter("upper/"), false, []string{"alpha:Upper/Case.md"}},
		{TextFilter("first"), false, []string{"alpha:Upper/", "alpha:deploy/", "alpha:plan/", "alpha:plans/", "alpha:100%_a.md"}},
		{TextFilter("bravo"), true, nil},
		{IDFilter(idA), true, []string{rollout}},
	} {
		got := pages(t, x, ListQuery{Stores: stores, Names: names, Filter: tc.filter, Tree: tc.tree, Paging: Paging{Limit: 1}})
		if !slices.Equal(got, tc.want) {
			t.Errorf("%+v, tree %t = %q, want %q", tc.filter, tc.tree, got, tc.want)
		}
	}
	for _, f := range []Filter{TextFilter("?"), TextFilter("alpha/"), TextFilter(idA), PrefixFilter("x"), PrefixFilter("none/"), IDFilter(""), IDFilter(idC)} {
		if page, err := x.List(t.Context(), ListQuery{Stores: stores, Names: names, Filter: f}); !errors.Is(err, ErrNoMatch) || len(page.Items) != 0 {
			t.Errorf("%+v = %+v, %v; want ErrNoMatch", f, page, err)
		}
	}
}

func assertCursorInvalid(t testing.TB, what string, err error) {
	t.Helper()
	if err == nil || fault.Payload(err).Code != fault.CodeCursorInvalid.String() {
		t.Errorf("%s: err = %v, want %s", what, err, fault.CodeCursorInvalid)
	}
}

func TestCursorIsBoundToItsQueryAndBuild(t *testing.T) {
	t.Parallel()
	x, r, head := listFixture(t)
	ctx, stores := t.Context(), []string{alpha.Key}
	searchPage := func(q SearchQuery) (Page[Document], error) {
		q.Limit = 1
		return x.Search(ctx, q)
	}
	first, err := searchPage(SearchQuery{Stores: stores, Input: "plain"})
	if err != nil || first.Next == "" || first.Total != 4 {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	next := Paging{Cursor: first.Next}

	if page, err := searchPage(SearchQuery{Stores: stores, Input: `"plain"`, Paging: next}); err != nil || page.Offset != 1 {
		t.Errorf("same words: %+v, %v", page, err)
	}
	_, err = searchPage(SearchQuery{Stores: stores, Input: "alpha", Paging: next})
	assertCursorInvalid(t, "other words", err)
	_, err = searchPage(SearchQuery{Stores: []string{alpha.Key, bravo.Key}, Input: "plain", Paging: next})
	assertCursorInvalid(t, "other stores", err)
	for _, bad := range []string{"!!!", "AQ", first.Next + "A", "B" + first.Next[1:]} {
		_, err = searchPage(SearchQuery{Stores: stores, Input: "plain", Paging: Paging{Cursor: bad}})
		assertCursorInvalid(t, "altered "+bad, err)
	}

	listed, err := x.List(ctx, ListQuery{Stores: stores, Filter: PrefixFilter("d/"), Paging: Paging{Limit: 1}})
	if err != nil {
		t.Fatal(err)
	}
	listNext := Paging{Cursor: listed.Next}
	_, err = searchPage(SearchQuery{Stores: stores, Input: "plain", Paging: listNext})
	assertCursorInvalid(t, "list cursor on search", err)
	_, err = x.List(ctx, ListQuery{Stores: stores, Filter: PrefixFilter("d/"), Tree: true, Paging: listNext})
	assertCursorInvalid(t, "plain cursor on a tree", err)
	_, err = x.List(ctx, ListQuery{Stores: stores, Filter: PrefixFilter("other/"), Paging: listNext})
	assertCursorInvalid(t, "other directory", err)
	_, err = x.List(ctx, ListQuery{Stores: stores, Filter: TextFilter("d/"), Paging: listNext})
	assertCursorInvalid(t, "the same text in another form", err)
	_, err = x.List(ctx, ListQuery{Stores: stores, Names: map[string][]string{alpha.Key: {"other"}}, Filter: PrefixFilter("d/"), Paging: listNext})
	assertCursorInvalid(t, "another name of the store", err)

	update(t, x, alpha, r.commit(head, edit{"new.md": "n"}), r)
	_, err = searchPage(SearchQuery{Stores: stores, Input: "plain", Paging: next})
	assertCursorInvalid(t, "search after the index moved", err)
	_, err = x.List(ctx, ListQuery{Stores: stores, Filter: PrefixFilter("d/"), Paging: listNext})
	assertCursorInvalid(t, "list after the index moved", err)
}

// Ranking draws on every store in the file, so an update of an uncovered store
// can reorder results while the covered builds stay the same.
func TestSearchCursorIsBoundToItsMatchOrder(t *testing.T) {
	t.Parallel()
	r := newRepo()
	filler := edit{
		"short.md": "zebra x x x x x",
		"long.md":  "zebra zebra zebra " + strings.Repeat("x ", 60),
	}
	for i := range 10 {
		filler[fmt.Sprintf("f%d.md", i)] = strings.Repeat("y ", 30)
	}
	x := built(t, alpha, r.commit("", filler), r)
	q := SearchQuery{Stores: []string{alpha.Key}, Input: "zebra", Paging: Paging{Limit: 1}}
	before := paths(search(t, x, q.Stores, q.Input))
	first, err := x.Search(t.Context(), q)
	if err != nil || first.Next == "" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	q.Cursor = first.Next

	small := r.commit("", edit{"other.md": "y"})
	update(t, x, bravo, small, r)
	if got := paths(search(t, x, q.Stores, q.Input)); !slices.Equal(got, before) {
		t.Fatalf("a small store reordered the matches: %q, want %q", got, before)
	}
	if page, err := x.Search(t.Context(), q); err != nil || page.Offset != 1 {
		t.Errorf("same order: %+v, %v", page, err)
	}

	large := edit{}
	for i := range 100 {
		large[fmt.Sprintf("b%d.md", i)] = strings.Repeat("y ", 2000)
	}
	update(t, x, bravo, r.commit(small, large), r)
	if got := paths(search(t, x, q.Stores, q.Input)); slices.Equal(got, before) {
		t.Fatalf("the matches kept their order %q, so the test shows nothing", got)
	}
	_, err = x.Search(t.Context(), q)
	assertCursorInvalid(t, "search after the order moved", err)
}

func TestSearchCursorSurvivesARebuild(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{"once.md": "zebra x x", "thrice.md": "zebra zebra zebra"})
	x := built(t, alpha, head, r)
	q := SearchQuery{Stores: []string{alpha.Key}, Input: "zebra", Paging: Paging{Limit: 1}}
	first, err := x.Search(t.Context(), q)
	if err != nil || first.Next == "" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	// A second store keeps the rebuild from reusing the same document numbers.
	update(t, x, bravo, r.commit("", edit{"other.md": "y"}), r)
	if err := x.Rebuild(t.Context(), alpha, head, r); err != nil {
		t.Fatal(err)
	}
	q.Cursor = first.Next
	page, err := x.Search(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	assertPaths(t, "second page", page.Items, nil, "once.md")
}

func TestTitle(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, body, want string }{
		{"atx", "# Hello", "Hello"},
		{"closing hashes", "#  Hello ##  ", "Hello"},
		{"hash in text", "# C#", "C#"},
		{"level two first", "## No\n# Yes", "Yes"},
		{"no space", "#no", ""},
		{"indented code", "    # no", ""},
		{"fenced", "```sh\n# no\n```\n# yes", "yes"},
		{"longer fence", "````\n```\n# no\n````\n# yes", "yes"},
		{"tilde fence", "~~~\n# no\n~~~", ""},
		{"comment", "<!--\n# no\n-->\n# yes", "yes"},
		{"front matter", "---\n# no\n---\n# yes", "yes"},
		{"setext", "Two\nlines\n===\n", "Two lines"},
		{"setext after list", "- item\n===", ""},
		{"setext hashtag", "#tag\n===", "#tag"},
		{"setext after level two", "## two\n===", ""},
		{"thematic break", "***\n===", ""},
		{"bom and crlf", "\ufeff# Hi\r\n", "Hi"},
		{"empty heading", "#\n# later", ""},
		{"none", strings.Repeat("text\n", 3), ""},
		{"fence on a list line", "- ```sh\n  # install deps\n  ```\n# Real title", "Real title"},
		{"fence in a quote", "> ```sh\n> # no\n> ```\n\n# Real title", "Real title"},
		{"fence on a wide marker", "10. ```sh\n    # no\n    ```\n# Real title", "Real title"},
		{"fence in a nested item", "  - ```sh\n    # no\n    ```\n# Real title", "Real title"},
		{"blank line in an item's fence", "- ```\n\n  # no\n  ```\n# Real title", "Real title"},
		{"tab before an item's content", "-\t```\n\t# no\n\t```\n# Real title", "Real title"},
		{"fence ends with its item", "- ```sh\n  # no\n# Real title", "Real title"},
		{"fence ends with its quote", "> ```sh\n> # no\n# Real title", "Real title"},
		{"wrapped item", "- item\n  continued\n===", ""},
		{"lazy quote line", "> quote\nlazy\n===", ""},
		{"numbered item with a tab", "1.\titem\n===", ""},
		{"setext after an item ends", "- item\n\nReal title\n===", "Real title"},
		{"setext after an empty quote line", "> quote\n>\nReal title\n===", "Real title"},
		{"setext after a quoted heading", "> ## two\nReal title\n===", "Real title"},
	} {
		if got := markdownTitle(tt.body); got != tt.want {
			t.Errorf("%s: title(%q) = %q, want %q", tt.name, tt.body, got, tt.want)
		}
	}
}

func FuzzSearch(f *testing.F) {
	for _, s := range []string{"checkin flow", `a "b" OR c*`, "é naïve", "\x00\xff", "NEAR(a b, 2)"} {
		f.Add(s)
	}
	x := newIndex(f)
	r := newRepo()
	update(f, x, alpha, r.commit("", edit{idA + "-a.md": "words"}), r)
	f.Fuzz(func(t *testing.T, input string) {
		if _, err := x.Search(t.Context(), SearchQuery{Stores: []string{alpha.Key}, Input: input}); err != nil {
			t.Errorf("Search(%q): %v", input, err)
		}
	})
}

// Every word of a text must find it, so the query split cannot drift from the
// indexed one.
func FuzzSearchFindsItsOwnText(f *testing.F) {
	for _, s := range []string{"running runs", "Crème Brûlée", "a_b.c:d", "ǅ ﬁ Ⅻ ②", "x\u0301y", "🦀rust", "ȏ\x8f\xa6", "caf\xe9"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		x := newIndex(t)
		r := newRepo()
		update(t, x, alpha, r.commit("", edit{idA + "-a.md": "zz " + text}), r)
		if got := search(t, x, []string{alpha.Key}, "zz "+text); len(got) != 1 {
			t.Errorf("%q does not find itself", text)
		}
	})
}
