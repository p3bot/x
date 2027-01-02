package docstore

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// listed names the documents of scratch:notes in order.
func listed(t *testing.T, s *Stores) []string {
	t.Helper()
	page, err := s.List(t.Context(), ListRequest{Filter: "scratch:notes/", Paging: Paging{Limit: 50}})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range page.Items {
		if e.Document != nil {
			out = append(out, e.Document.Name)
		}
	}
	return out
}

// orderStore holds documents in notes with the keys given, by name, and each
// with the id of its name repeated.
func (b *backend) orderStore(t *testing.T, keys map[string]string) (*Stores, Store, func(string) string) {
	t.Helper()
	s := b.stores(t)
	s.settings.Vocabulary = kbVocabulary
	st := b.init(t, s, "scratch", "")
	id := func(name string) string { return strings.Repeat(name, 9) + "2" }
	files := map[string]string{"elsewhere/" + id("z") + "-z.md": "z", rowPath(t, id("z")): "order: \"a0\"\n"}
	for name, key := range keys {
		files["notes/"+id(name)+"-"+name+".md"] = name
		if key != "" {
			files[rowPath(t, id(name))] = "order: \"" + key + "\"\n"
		}
	}
	commitDocs(t, s, st, files)
	return s, st, id
}

func TestOrder(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		keys := map[string]string{"a": "a0", "b": "a1", "c": "a1", "d": "a2", "e": ""}
		before := func(n string) Place { return Place{Rank: RankBefore, Target: Input{Text: "scratch:notes/" + n}} }
		after := func(n string) Place { return Place{Rank: RankAfter, Target: Input{Text: "scratch:notes/" + n}} }
		for name, tc := range map[string]struct {
			doc   string
			place Place
			want  string
		}{
			"first":            {"d", Place{Rank: RankFirst}, "d a b c"},
			"last":             {"a", Place{Rank: RankLast}, "b c d a"},
			"after":            {"d", after("a"), "a d b c"},
			"before":           {"d", before("a"), "d a b c"},
			"after a tie":      {"a", after("b"), "b c a d"},
			"before a tie":     {"d", before("c"), "a d b c"},
			"after the last":   {"a", after("d"), "b c d a"},
			"out of a tie":     {"c", before("b"), "a c b d"},
			"with no key":      {"e", after("a"), "a e b c d"},
			"where it already": {"d", after("c"), "a b c d"},
		} {
			t.Run(name, func(t *testing.T) {
				s, st, id := b.orderStore(t, keys)
				others := map[string]string{}
				for n := range keys {
					others[n] = committed(t, s, st, rowPath(t, id(n)))
				}
				if _, err := s.Order(t.Context(), Input{Text: "scratch:notes/" + tc.doc}, tc.place); err != nil {
					t.Fatal(err)
				}
				got := slices.DeleteFunc(listed(t, s), func(n string) bool { return n == "e" && tc.doc != "e" })
				if strings.Join(got, " ") != tc.want {
					t.Errorf("order = %v, want %s", got, tc.want)
				}
				for n, row := range others {
					if n != tc.doc && committed(t, s, st, rowPath(t, id(n))) != row {
						t.Errorf("the row of %s changed", n)
					}
				}
			})
		}

		s, _, id := b.orderStore(t, keys)
		fresh, err := s.Create(t.Context(), "scratch:notes/new")
		if err != nil {
			t.Fatal(err)
		}
		noTransactions(t, s)
		for target, want := range map[string]struct {
			code string
			exit int
			fix  string
		}{
			"scratch:elsewhere/z": {"INVALID_ARGUMENT", 2, "scratch:notes"},
			"scratch:notes/e":     {"INVALID_ARGUMENT", 2, "kb order scratch:notes/e <position>"},
			id("a"):               {"INVALID_ARGUMENT", 2, ""},
			"scratch:notes/none":  {"NOT_FOUND", 3, ""},
			fresh.ID:              {"UNREGISTERED", 5, "kb checkin"},
		} {
			_, err := s.Order(t.Context(), Input{Text: id("a")}, Place{Rank: RankAfter, Target: Input{Text: target}})
			if p := wantCode(t, err, want.code, want.exit); !strings.Contains(p.Fix, want.fix) {
				t.Errorf("%s: fix = %q", target, p.Fix)
			}
		}
	})
}

func TestOrderKeyBounds(t *testing.T) {
	t.Parallel()
	const least = "A00000000000000000000000000"
	k := orderKeys{"x": least, "y": least + "V"}
	for name, between := range map[string]func() (string, error){
		"after the least key":      func() (string, error) { return k.between(least, k.next(least), "") },
		"last after the least key": func() (string, error) { return orderKeys{"x": least}.last("") },
	} {
		if key, err := between(); err != nil || key <= least {
			t.Errorf("%s = %q, %v", name, key, err)
		}
	}
	_, err := k.between("", least, "")
	wantCode(t, err, "CONFLICT", 5)
}

func TestStagedOrder(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st, id := b.orderStore(t, map[string]string{"a": "a0", "b": "a1"})
		co := checkOut(t, s, id("b"))
		write(t, s, st, WriteStaged, func() (Written, error) { return s.Order(t.Context(), Input{Text: id("b")}, Place{Rank: RankFirst}) })
		if got := listed(t, s); !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("order = %v", got)
		}
		checkIn(t, s, co.Path)
		if got := listed(t, s); !slices.Equal(got, []string{"b", "a"}) {
			t.Errorf("order = %v", got)
		}
	})
}

// Two machines that insert between the same neighbours make equal keys.
func TestEqualInsertsFromTwoClones(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		keys := map[string]string{"a": "a0", "b": "a1", "c": "a5", "d": "a6"}
		merged := map[string]string{"a": "a0", "b": "a1"}
		for _, name := range []string{"d", "c"} {
			s, st, id := b.orderStore(t, keys)
			if _, err := s.Order(t.Context(), Input{Text: id(name)}, Place{Rank: RankAfter, Target: Input{Text: id("a")}}); err != nil {
				t.Fatal(err)
			}
			merged[name] = field(t, s, st, id(name), "order")
		}
		if merged["c"] != merged["d"] {
			t.Fatalf("keys = %v", merged)
		}
		s, _, _ := b.orderStore(t, merged)
		if got := listed(t, s); !slices.Equal(got, []string{"a", "c", "d", "b"}) {
			t.Errorf("order = %v", got)
		}
	})
}

// changedIn lists what a commit did to each file.
func changedIn(t *testing.T, s *Stores, st Store, commit string) []string {
	t.Helper()
	out := gittest.Run(t, s.layout.repoDir(st.repoKey), "diff-tree", "-r", "--no-commit-id", "--name-status", "--no-renames", commit)
	return strings.Split(strings.ReplaceAll(strings.ReplaceAll(out, "\t", " "), "scratch/", ""), "\n")
}

func (b *backend) movable(t *testing.T) (*Stores, Store) {
	t.Helper()
	s, st := b.metaStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{
		"notes/" + idA + "-att-x.png": "x", "stray/" + idA + "-att-y.png": "y",
		"live/" + idC + "-held.md": "held", rowPath(t, idC): "order: \"a3\"\nrelated: [\"" + idA + "\"]\n",
	})
	return s, st
}

func TestMove(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.movable(t)
		s.settings.CommitPrefix = "kb: "
		plan := Input{Text: "scratch:notes/plan"}

		out, err := s.Move(t.Context(), plan, "scratch:notes/renamed", nil)
		if err != nil {
			t.Fatal(err)
		}
		if out.Address.String() != "scratch:notes/renamed" || out.From.Address.String() != "scratch:notes/plan" || out.ID != idA || out.Outcome != WriteCommitted {
			t.Errorf("rename = %+v", out)
		}
		if got := changedIn(t, s, st, out.Commit); !slices.Equal(got, []string{"D " + planFile, "A notes/" + idA + "-renamed.md"}) {
			t.Errorf("rename changed %v", got)
		}

		out, err = s.Move(t.Context(), Input{Text: idA}, "scratch:live/plan", nil)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"M " + rowPath(t, idA), "A live/" + idA + "-att-x.png", "A live/" + idA + "-att-y.png", "A live/" + idA + "-plan.md",
			"D notes/" + idA + "-att-x.png", "D notes/" + idA + "-renamed.md", "D stray/" + idA + "-att-y.png",
		}
		if got := changedIn(t, s, st, out.Commit); !slices.Equal(got, want) {
			t.Errorf("move changed %v", got)
		}
		if got := fields(t, s, st, idA); got["order"] != `"a4"` || got["status"] != `"draft"` || field(t, s, st, idA, "created") != createdAt {
			t.Errorf("row = %v", got)
		}
		if got := gittest.Run(t, s.layout.repoDir(st.repoKey), "log", "-1", "--format=%s"); got != "kb: move scratch:notes/renamed scratch:live/plan" {
			t.Errorf("message = %s", got)
		}

		if out, err := s.Move(t.Context(), Input{Text: idA}, "scratch:live/plan", nil); err != nil || out.Outcome != WriteUnchanged {
			t.Errorf("move to itself = %+v, %v", out, err)
		}
		if _, err := s.Move(t.Context(), Input{Text: idA}, "scratch:notes/plan", &Place{Rank: RankBefore, Target: Input{Text: idB}}); err != nil {
			t.Fatal(err)
		}
		if got := listed(t, s); !slices.Equal(got, []string{"plan", "other"}) {
			t.Errorf("order = %v", got)
		}
		wantNothingLeft(t, s, st)
	})
}

func TestMoveRefusals(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.movable(t)
		b.init(t, s, "far", "")
		noTransactions(t, s)
		head := headOf(t, s, st)
		for name, tc := range map[string]struct {
			from, to string
			code     string
			exit     int
		}{
			"name taken by a move":   {idA, "scratch:live/held", "NAME_TAKEN", 5},
			"name taken by a rename": {idA, "scratch:notes/other", "NAME_TAKEN", 5},
			"another store":          {idA, "far:plan", "INVALID_ARGUMENT", 2},
			"bad address":            {idA, "scratch:Notes/Plan", "INVALID_ARGUMENT", 2},
			"fragment":               {"plan", "scratch:notes/new", "NOT_FOUND", 3},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := s.Move(t.Context(), Input{Text: tc.from}, tc.to, nil)
				wantCode(t, err, tc.code, tc.exit)
			})
		}
		if headOf(t, s, st) != head {
			t.Error("the branch moved")
		}
	})
}

func TestPolicyOfAMove(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.movable(t)
		commitDocs(t, s, st, map[string]string{"config.cue": declared + "name: \"scratch\"\npolicy: {default: \"optimistic\", paths: {frozen: \"readonly\", busy: \"exclusive\"}}\nfields: {" + testFields + "}\n"})
		noTransactions(t, s)
		_, err := s.Move(t.Context(), Input{Text: idA}, "scratch:frozen/plan", nil)
		if p := wantCode(t, err, "READONLY", 4); !strings.Contains(p.Message, "scratch:frozen/plan") {
			t.Errorf("message = %q", p.Message)
		}
		for _, step := range []struct {
			to      string
			settles bool
		}{{"scratch:busy/plan", true}, {"scratch:notes/plan", true}, {"scratch:live/plan", false}} {
			settled := false
			s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
				if movesBranch(tx) {
					settled = slices.ContainsFunc(tx.Updates, func(u githost.RefUpdate) bool { return u.Name == lockRef(st, idA) && u.New.IsAbsent() })
				}
				return call()
			}})
			if _, err := s.Move(t.Context(), Input{Text: idA}, step.to, nil); err != nil || settled != step.settles {
				t.Errorf("move to %s = %v, settled a lock %v", step.to, err, settled)
			}
			wantNothingLeft(t, s, st)
		}
	})
}

func TestConcurrentEditMovesToo(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, to := range map[string]string{"move": "live", "rename": "notes"} {
			t.Run(name, func(t *testing.T) {
				s, st := b.movable(t)
				meanwhile(s, func() {
					commitDocs(t, s, st, map[string]string{
						planFile: "theirs\n", "notes/" + idA + "-att-x.png": "new x", "notes/" + idA + "-att-z.png": "z",
						rowPath(t, idA): strings.NewReplacer("draft", "accepted", "a0", "a0V").Replace(planRow),
					})
				})
				out, err := s.Move(t.Context(), Input{Text: idA}, "scratch:"+to+"/moved", nil)
				if err != nil || out.Cost.BranchAttempts != 2 {
					t.Fatalf("move = %+v, %v", out, err)
				}
				if got := body(t, s, "scratch:"+to+"/moved"); got != "theirs\n" {
					t.Errorf("body = %q", got)
				}
				if committed(t, s, st, to+"/"+idA+"-att-x.png") != "new x" || committed(t, s, st, to+"/"+idA+"-att-z.png") != "z" {
					t.Error("a concurrent attachment was lost")
				}
				order := map[string]string{"live": "a4", "notes": "a0V"}[to]
				if field(t, s, st, idA, "status") != "accepted" || field(t, s, st, idA, "order") != order {
					t.Errorf("row = %v", fields(t, s, st, idA))
				}
			})
		}
	})
}

func TestDelete(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.movable(t)
		far := b.init(t, s, "far", "")
		commitDocs(t, s, far, map[string]string{
			"config.cue":         configWith("far", docformat.PolicyExclusive, "sees: {type: \"relation\"}, also: {type: \"relation\"}"),
			"dd-x.md":            "x",
			"ddddddddd2-away.md": "away", rowPath(t, "ddddddddd2"): "sees: [\"" + idA + "\"]\nalso: [\"" + idA + "\"]\n",
		})
		out, err := s.Delete(t.Context(), Input{Text: "scratch:notes/plan"})
		if err != nil {
			t.Fatal(err)
		}
		var refs []string
		for _, r := range out.ReferencedBy {
			refs = append(refs, r.Address.String())
		}
		slices.Sort(refs)
		if !slices.Equal(refs, []string{"far:away", "scratch:live/held"}) {
			t.Errorf("referenced by %v", refs)
		}
		want := []string{"D " + rowPath(t, idA), "D notes/" + idA + "-att-x.png", "D " + planFile, "D stray/" + idA + "-att-y.png"}
		if got := changedIn(t, s, st, out.Commit); !slices.Equal(got, want) || out.Address.String() != "scratch:notes/plan" {
			t.Errorf("delete changed %v, %+v", got, out)
		}
		_, err = s.Delete(t.Context(), Input{Text: "scratch:notes/plan"})
		wantCode(t, err, "NOT_FOUND", 3)
		wantNothingLeft(t, s, st)
	})
}

func TestDeleteOfACopyKeepsWhatItShares(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.movable(t)
		commitDocs(t, s, st, map[string]string{"live/" + idA + "-copy.md": "copy"})
		out, err := s.Delete(t.Context(), Input{Text: "scratch:live/copy"})
		if err != nil {
			t.Fatal(err)
		}
		if got := changedIn(t, s, st, out.Commit); !slices.Equal(got, []string{"D live/" + idA + "-copy.md"}) {
			t.Errorf("delete changed %v", got)
		}
	})
}

func TestDocumentChangedDuringAMoveOrDelete(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		moved := map[string]string{planFile: gone, "notes/" + idA + "-elsewhere.md": "plan\n"}
		deleted := map[string]string{planFile: gone}
		row := func(t *testing.T) string { return rowPath(t, idA) }
		for name, tc := range map[string]struct {
			change       map[string]string
			row          string
			move, delete string
		}{
			"moved":              {moved, "", "CONFLICT", "CONFLICT"},
			"deleted":            {deleted, "", "DELETED_AT_HEAD", "DELETED_AT_HEAD"},
			"body":               {map[string]string{planFile: "theirs\n"}, "", "", "CONFLICT"},
			"attachment changed": {map[string]string{"notes/" + idA + "-att-x.png": "new"}, "", "", "CONFLICT"},
			"attachment added":   {map[string]string{"notes/" + idA + "-att-n.png": "new"}, "", "", "CONFLICT"},
			"metadata":           {map[string]string{}, "status: \"draft\"\n", "", "CONFLICT"},
		} {
			for command, code := range map[string]string{"move": tc.move, "rename": tc.move, "delete": tc.delete} {
				if code == "" {
					continue
				}
				t.Run(name+" "+command, func(t *testing.T) {
					s, st := b.movable(t)
					change := maps.Clone(tc.change)
					if tc.row != "" {
						change[row(t)] = tc.row
					}
					var head string
					meanwhile(s, func() { head = commitDocs(t, s, st, change) })
					p := wantCode(t, writes(t)[command](s, idA), code, 5)
					if !strings.Contains(p.Fix, "kb get") || !strings.Contains(p.Fix, "again") || headOf(t, s, st) != head {
						t.Errorf("fix = %q", p.Fix)
					}
					wantNothingLeft(t, s, st)
				})
			}
		}
	})
}
