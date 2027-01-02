package docindex

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/doc/docformat"
)

// dump renders everything the index holds, search terms and scores included,
// independent of the rowids it was built with. Every document of the fixture
// stores matches the scored query, by its store's name.
func dump(t testing.TB, x *Index) string {
	t.Helper()
	var out strings.Builder
	err := x.read(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(),
			`CREATE VIRTUAL TABLE temp.v USING fts5vocab('main', 'fts', 'instance')`); err != nil {
			return err
		}
		for _, q := range []string{
			`SELECT key, name, kind, extension, syntax, built FROM stores ORDER BY 1`,
			`SELECT store, path, dir, name, address, id, title, modified, author FROM documents ORDER BY 1, 2`,
			`SELECT d.store, d.path, f.title, f.name, f.path, f.body, f.fields FROM fts f
			 LEFT JOIN documents d ON d.doc = f.rowid ORDER BY 1, 2`,
			`SELECT d.store, d.path, ` + rank + ` FROM fts
			 LEFT JOIN documents d ON d.doc = fts.rowid WHERE fts MATCH 'alpha OR bravo' ORDER BY 1, 2`,
			`SELECT store, id, data, error, order_key FROM rows ORDER BY 1, 2`,
			`SELECT * FROM aliases ORDER BY 1, 2, 3`,
			`SELECT * FROM edges ORDER BY 1, 2, 3, 4`,
			`SELECT * FROM attachments ORDER BY 1, 2`,
			`SELECT d.store, d.path, v.col, v.offset, v.term FROM temp.v v
			 LEFT JOIN documents d ON d.doc = v.doc ORDER BY 1, 2, 3, 4, 5`,
		} {
			lines, err := collect(t.Context(), tx, func(rows *sql.Rows) (string, error) {
				cols, err := rows.Columns()
				if err != nil {
					return "", err
				}
				values := make([]any, len(cols))
				for i := range values {
					values[i] = new(any)
				}
				if err := rows.Scan(values...); err != nil {
					return "", err
				}
				for i := range values {
					values[i] = *values[i].(*any)
				}
				return fmt.Sprintf("%q", values), nil
			}, q)
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, "-- %s\n%s\n", q, strings.Join(lines, "\n"))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func assertFresh(t testing.TB, x *Index, s Store, head string, r *repo) {
	t.Helper()
	got, want := dump(t, x), dump(t, built(t, s, head, r))
	if got != want {
		t.Errorf("updated index differs from a fresh build at %s\n got:\n%s\nwant:\n%s", head, got, want)
	}
}

func lastSince(r *repo) string { return r.sinces[len(r.sinces)-1] }

func TestUpdateAfterRenameAndRowEditMatchesFreshBuild(t *testing.T) {
	t.Parallel()
	r := newRepo()
	base := r.commit("", edit{
		"designs/" + idA + "-old.md": "# Old\nbody",
		"designs/" + idB + "-b.md":   "# B",
		rowPath(t, idA):              `status: "draft"`,
		rowPath(t, idB):              `status: "draft"`,
	})
	x := built(t, alpha, base, r)
	head := r.commit(base, edit{
		"designs/" + idA + "-old.md": gone,
		"designs/" + idA + "-new.md": "# Old\nbody",
		rowPath(t, idB):              `status: "accepted"`,
	})
	update(t, x, alpha, head, r)
	if lastSince(r) != base {
		t.Errorf("since = %q, want an incremental update from %q", lastSince(r), base)
	}
	assertFresh(t, x, alpha, head, r)
}

// The source contract reduces a merge to its diff against the first parent, so
// to the index a merge is one commit that writes and removes several paths.
// Real merge behaviour belongs to the tests of docstore's source.
func TestUpdateAcrossMultiPathCommitMatchesFreshBuild(t *testing.T) {
	t.Parallel()
	r := newRepo()
	base := r.commit("", edit{idA + "-a.md": "base", idB + "-b.md": "base"})
	x := built(t, alpha, base, r)
	multiPath := r.commit(base, edit{idA + "-a.md": "changed", idB + "-b.md": gone, idC + "-c.md": "added"})
	update(t, x, alpha, multiPath, r)
	if lastSince(r) != base {
		t.Errorf("since = %q, want %q", lastSince(r), base)
	}
	assertFresh(t, x, alpha, multiPath, r)
}

func TestUpdateFromAnotherHistoryBuildsInFull(t *testing.T) {
	t.Parallel()
	r := newRepo()
	old := r.commit("", edit{idA + "-a.md": "old history", rowPath(t, idA): `status: "draft"`})
	x := built(t, alpha, old, r)
	rewritten := r.commit("", edit{idB + "-b.md": "new history"})
	update(t, x, alpha, rewritten, r)
	if got := r.sinces[len(r.sinces)-2:]; !slices.Equal(got, []string{old, ""}) {
		t.Errorf("since of the last calls = %q, want the old commit and then a full build", got)
	}
	assertFresh(t, x, alpha, rewritten, r)
	docs, err := x.ByID(t.Context(), []string{alpha.Key}, idA)
	if err != nil || len(docs) != 0 {
		t.Errorf("document of the old history: %v, %v", docs, err)
	}
}

func TestFullBuildRequestsOnlyPresentDocumentAndRowBlobs(t *testing.T) {
	t.Parallel()
	r := newRepo()
	base := r.commit("", edit{
		idA + "-a.md": "first version", idB + "-b.md": "removed later",
		idA + "-att-x.png": "attachment one", rowPath(t, idA): `status: "old"`,
		"config.cue": `name: "alpha"`, idA + "-bad.txt": "invalid",
	})
	head := r.commit(base, edit{
		idA + "-a.md": "second version", idB + "-b.md": gone,
		idA + "-att-y.png": "attachment two", rowPath(t, idA): `status: "new"`,
	})
	built(t, alpha, head, r)
	want := []string{blobID("second version"), blobID(`status: "new"`)}
	slices.Sort(want)
	if len(r.requested) != 1 || !slices.Equal(r.requested[0], want) {
		t.Errorf("requested %q, want one call for %q", r.requested, want)
	}
}

func TestFailedRebuildKeepsPreviousBuild(t *testing.T) {
	t.Parallel()
	r := newRepo()
	base := r.commit("", edit{idA + "-a.md": "# Kept\noriginal"})
	x := built(t, alpha, base, r)
	want := dump(t, x)
	head := r.commit(base, edit{idA + "-a.md": "changed", idB + "-b.md": "added"})

	t.Run("source fails", func(t *testing.T) {
		r.blobsErr = errors.New("fetch failed")
		defer func() { r.blobsErr = nil }()
		if err := x.Rebuild(t.Context(), alpha, head, r); !errors.Is(err, r.blobsErr) {
			t.Fatalf("err = %v", err)
		}
		if got := dump(t, x); got != want {
			t.Errorf("index changed:\n%s", got)
		}
	})

	t.Run("write fails midway", func(t *testing.T) {
		_, err := x.db.ExecContext(t.Context(), `
CREATE TRIGGER fail BEFORE INSERT ON documents WHEN new.name = 'b'
BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		if err != nil {
			t.Fatal(err)
		}
		if err := x.Rebuild(t.Context(), alpha, head, r); err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("err = %v", err)
		}
		if got := dump(t, x); got != want {
			t.Errorf("index changed:\n%s", got)
		}
	})
}

func TestUpdateRereadsWhenAnotherWriterMovesTheStore(t *testing.T) {
	t.Parallel()
	r := newRepo()
	base := r.commit("", edit{idA + "-a.md": "one"})
	x := built(t, alpha, base, r)
	middle := r.commit(base, edit{idB + "-b.md": "two"})
	head := r.commit(middle, edit{idC + "-c.md": "three"})
	r.onBlobs = func() { update(t, x, alpha, middle, r) }
	update(t, x, alpha, head, r)
	if lastSince(r) != middle {
		t.Errorf("since = %q, want the retry to start at %q", lastSince(r), middle)
	}
	assertFresh(t, x, alpha, head, r)
}

// Ranking weighs a document's length against the average, which must not keep
// the length of text since replaced.
func TestRankingMatchesAFreshBuildAfterManyUpdates(t *testing.T) {
	t.Parallel()
	r := newRepo()
	short, long, other := idA+"-short.md", idB+"-long.md", idC+"-other.md"
	head := r.commit("", edit{
		short: "walrus " + strings.Repeat("x ", 20),
		long:  strings.Repeat("walrus ", 3) + strings.Repeat("x ", 200),
		other: "filler",
	})
	x := built(t, alpha, head, r)
	for i := range 30 {
		head = r.commit(head, edit{other: strings.Repeat("filler ", 2000) + fmt.Sprint(i)})
		update(t, x, alpha, head, r)
	}
	head = r.commit(head, edit{other: "filler"})
	check := func(when string) {
		t.Helper()
		docs := search(t, x, []string{alpha.Key}, "walrus")
		assertPaths(t, when, docs, nil, short, long)
		assertFresh(t, x, alpha, head, r)
	}
	update(t, x, alpha, head, r)
	check("after updates")
	if err := x.Rebuild(t.Context(), alpha, head, r); err != nil {
		t.Fatal(err)
	}
	check("after a rebuild")
}

func TestStoreNameChangeRebuildsAndIsSearchable(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{idA + "-a.md": "text"})
	x := built(t, alpha, head, r)
	renamed := Store{Key: alpha.Key, Name: "zulu", Kind: document}
	update(t, x, renamed, head, r)
	assertSearch(t, x, []string{alpha.Key}, "zulu", idA+"-a.md")
	assertSearch(t, x, []string{alpha.Key}, "alpha")
}

func TestUpdateToTheSameHeadReadsNothing(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{idA + "-a.md": "text"})
	x := built(t, alpha, head, r)
	calls := len(r.sinces)
	update(t, x, alpha, head, r)
	if len(r.sinces) != calls {
		t.Errorf("Changes was called again")
	}
}

func TestForgetAndRebuildAreIndependentPerStore(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{idA + "-a.md": "shared text"})
	x := built(t, alpha, head, r)
	update(t, x, bravo, head, r)
	if err := x.Forget(t.Context(), alpha.Key); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{alpha.Key: "", bravo.Key: head} {
		if got, err := x.Built(t.Context(), key); err != nil || got.Commit != want {
			t.Errorf("Built(%s) = %q, %v, want %q", key, got, err, want)
		}
	}
	assertFresh(t, x, bravo, head, r)
}

func TestModifiedFollowsTheLatestChange(t *testing.T) {
	t.Parallel()
	r := newRepo()
	doc, att := "notes/"+idA+"-a.md", idA+"-att-x.png"
	c1 := r.commit("", edit{doc: "body", att: "png", rowPath(t, idA): `status: "draft"`})
	x := built(t, alpha, c1, r)
	check := func(head string) {
		t.Helper()
		update(t, x, alpha, head, r)
		docs, err := x.ByID(t.Context(), []string{alpha.Key}, idA)
		if err != nil || len(docs) != 1 {
			t.Fatalf("ByID = %v, %v", docs, err)
		}
		c := r.commits[head]
		if docs[0].Author != c.author || !docs[0].Modified.Equal(c.time) {
			t.Errorf("at %s: modified %v by %s, want %v by %s",
				head, docs[0].Modified, docs[0].Author, c.time, c.author)
		}
		assertFresh(t, x, alpha, head, r)
	}
	c2 := r.commit(c1, edit{rowPath(t, idA): `status: "accepted"`})
	check(c2)
	c3 := r.commit(c2, edit{att: gone})
	check(c3)
	c4 := r.commit(c3, edit{doc: "new body"})
	check(c4)
	c5 := r.commit(c4, edit{rowPath(t, idA): gone})
	check(c5)
}

// Any Source time is read back as the same instant, or as no time when RFC 3339
// cannot write it, whether the body or an attachment was the latest change.
func TestModifiedIsAlwaysReadable(t *testing.T) {
	t.Parallel()
	zone := func(hours int) *time.Location { return time.FixedZone("", hours*3600) }
	last := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	for name, tc := range map[string]struct{ in, want time.Time }{
		"last second":                     {last, last},
		"last second, year 9999 in zone":  {last.In(zone(-10)), last},
		"last second, year 10000 in zone": {last.In(zone(10)), last},
		"year 10000":                      {last.Add(time.Second), time.Time{}},
		"year 10000, year 9999 in zone":   {last.Add(time.Second).In(zone(-10)), last.Add(time.Second)},
		"largest":                         {time.Unix(1<<63-1, 0), time.Time{}},
		"before year 0":                   {time.Date(-1, 12, 31, 0, 0, 0, 0, time.UTC), time.Time{}},
		"unwritable zone":                 {last.In(zone(-25)), last},
		"zone with seconds":               {last.In(time.FixedZone("", -3601)), last},
		"none":                            {time.Time{}, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRepo()
			at := func(head string) string {
				c := r.commits[head]
				c.time = tc.in
				r.commits[head] = c
				return head
			}
			c1 := at(r.commit("", edit{idA + "-a.md": "body"}))
			c2 := r.commit(c1, edit{idA + "-a.md": "new body"})
			c3 := at(r.commit(c2, edit{idA + "-att-x.png": "png"}))
			x := newIndex(t)
			for _, head := range []string{c1, c3} {
				update(t, x, alpha, head, r)
				docs, err := x.ByID(t.Context(), []string{alpha.Key}, idA)
				if err != nil || len(docs) != 1 {
					t.Fatalf("ByID at %s = %v, %v", head, docs, err)
				}
				if got := docs[0].Modified; !got.Equal(tc.want) || got.IsZero() != tc.want.IsZero() {
					t.Errorf("modified at %s = %v, want %v", head, got, tc.want)
				}
			}
		})
	}
}

// Random histories of every kind of change, updated at random points, must
// always match a fresh build.
func TestUpdatesMatchFreshBuilds(t *testing.T) {
	t.Parallel()
	ids := []string{idA, idB, idC}
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 1))
			pick := func(s []string) string { return s[rng.IntN(len(s))] }
			var paths []string
			for _, id := range ids {
				for _, dir := range []string{"", "d/", "d/e/"} {
					paths = append(paths, dir+id+"-one.md", dir+id+"-two.md", dir+id+"-att-f.png")
				}
				paths = append(paths, rowPath(t, id))
			}
			paths = append(paths, "plain.md", "d/plain.md", "config.cue")
			contents := []string{
				gone, gone, "# Title\nalpha words", "beta words", `status: "draft", order: "a0"`,
				`tags: ["x", "y"], related: ["` + idB + `"], aliases: ["old-1"], order: "a1"`, "not { cue",
			}

			r := newRepo()
			heads := []string{r.commit("", edit{})}
			x := built(t, alpha, heads[0], r)
			for range 12 {
				for range 1 + rng.IntN(3) {
					e := edit{}
					for range 1 + rng.IntN(4) {
						e[pick(paths)] = pick(contents)
					}
					// A parent off the tip makes a rewritten history.
					parent := heads[len(heads)-1]
					if rng.IntN(8) == 0 {
						parent = pick(heads)
					}
					heads = append(heads, r.commit(parent, e))
				}
				head := heads[len(heads)-1]
				update(t, x, alpha, head, r)
				assertFresh(t, x, alpha, head, r)
				if t.Failed() {
					return
				}
			}
		})
	}
}

// TestKindDecidesDocumentsAndTitles holds that the store's kind alone says which
// files are documents and what they are titled.
func TestKindDecidesDocumentsAndTitles(t *testing.T) {
	t.Parallel()
	files := edit{
		idA + "-a.md":              "# Markdown\n",
		idB + "-b.sh":              "# Shell\n",
		idC + "-c":                 "# Bare\n",
		"loose":                    "# Loose\n",
		"README.md":                "# Readme\n",
		"x/" + idA + "-att-lib.sh": "lib",
	}
	for name, tt := range map[string]struct {
		kind docformat.StoreKind
		want []string
	}{
		"markdown":        {document, []string{"README|Readme", "a|Markdown"}},
		"plain":           {docformat.StoreKind{Name: "script", Extension: ".sh", Syntax: docformat.SyntaxPlain}, []string{"b|"}},
		"plain, no dot":   {docformat.StoreKind{Name: "script", Syntax: docformat.SyntaxPlain}, []string{"c|", "loose|"}},
		"markdown titles": {docformat.StoreKind{Name: "note", Syntax: docformat.SyntaxMarkdown}, []string{"c|Bare", "loose|Loose"}},
	} {
		r := newRepo()
		head := r.commit("", files)
		st := Store{Key: alpha.Key, Name: alpha.Name, Kind: tt.kind}
		page, err := built(t, st, head, r).List(t.Context(), ListQuery{Stores: []string{st.Key}, Tree: true})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range page.Items {
			if e.Kind != EntryDocument {
				continue
			}
			got = append(got, e.Document.Name+"|"+e.Document.Title)
			if e.Store != st || e.Document.Store != st {
				t.Errorf("%s: store %+v and %+v, want %+v", name, e.Store, e.Document.Store, st)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: documents = %q, want %q", name, got, tt.want)
		}
	}
}

// The source reads one directory, so changes since a build of another one say
// nothing of what that build held.
func TestChangedDirectoryRebuildsWhole(t *testing.T) {
	t.Parallel()
	r := newRepo()
	head := r.commit("", edit{idA + "-a.md": "# A"})
	x := built(t, alpha, head, r)
	st := alpha
	st.Directory = "elsewhere"
	update(t, x, st, head, r)
	if lastSince(r) != "" {
		t.Errorf("since = %q, want a full build at the same head", lastSince(r))
	}
	if b, err := x.Built(t.Context(), st.Key); err != nil || b.Store != st || b.Commit != head {
		t.Errorf("Built = %+v, %v; want %+v at %s", b, err, st, head)
	}
	assertFresh(t, x, st, head, r)
}

func TestChangedKindRebuildsWhole(t *testing.T) {
	t.Parallel()
	r := newRepo()
	base := r.commit("", edit{idA + "-a.md": "# A", idB + "-b.txt": "# B"})
	x := built(t, alpha, base, r)
	for _, kind := range []docformat.StoreKind{
		{Name: "document", Extension: ".txt", Syntax: docformat.SyntaxMarkdown},
		{Name: "document", Extension: ".txt", Syntax: docformat.SyntaxPlain},
		{Name: "other", Extension: ".txt", Syntax: docformat.SyntaxPlain},
	} {
		head := r.commit(base, edit{"unrelated.png": "x"})
		st := Store{Key: alpha.Key, Name: alpha.Name, Kind: kind}
		update(t, x, st, head, r)
		if lastSince(r) != "" {
			t.Errorf("kind %s: since = %q, want a full build", kind, lastSince(r))
		}
		assertFresh(t, x, st, head, r)
		base = head
	}
	if err := x.Update(t.Context(), Store{Key: "k", Name: "n"}, base, r); err == nil {
		t.Error("Update accepted a store with no kind")
	}
}
