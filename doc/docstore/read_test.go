package docstore

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/internal/gittest"
)

func TestGet(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		raw := "# Plan\r\n\n\x00 binary, no final newline"
		head := b.commit(t, s, st, map[string]string{
			"notes/" + idA + "-plan.md": raw,
			rowPath(t, idA):             "order: \"a0\"\naliases: [\"tk-ab12\"]\n",
			"loose.md":                  "unregistered",
		})
		for input, fragment := range map[string]bool{
			"scratch:notes/plan": false, idA: false, "tk-ab12": false,
			"plan": true, "scratch:PLA": true, "otes/pl": true,
		} {
			got, err := s.Get(t.Context(), Input{Text: input})
			if err != nil {
				t.Errorf("Get(%s): %v", input, err)
				continue
			}
			if string(got.Body) != raw || got.Commit != head || got.Address.String() != "scratch:notes/plan" || got.ByFragment != fragment {
				t.Errorf("Get(%s) = %q at %s, commit %s, by fragment %v", input, got.Body, got.Address, got.Commit, got.ByFragment)
			}
			if d := got.Document; d.ID != idA || d.Title != "Plan" || d.Store != st || d.Author != "Web Editor" {
				t.Errorf("Get(%s) document = %+v", input, d)
			}
		}
		if got := body(t, s, "scratch:loose"); got != "unregistered" {
			t.Errorf("unregistered body = %q", got)
		}

		b.commit(t, s, st, map[string]string{"notes/" + idA + "-plan.md": "second"})
		if got := body(t, s, "scratch:notes/plan"); got != "second" {
			t.Errorf("body after a commit = %q", got)
		}
	})
}

func TestInvalidInputs(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		b.init(t, s, "scratch", "")
		for input, fix := range map[string]string{
			"":                    "name a document",
			"./plan.md":           "kb checkin <path>",
			"/abs/plan.md":        "kb discard <path>",
			"scratch@v1:plan":     "drop @v1",
			"scratch:":            "full path",
			"scratch:a//b":        "",
			"Not A Store:a":       "",
			"scratch:../other/.x": "",
		} {
			for _, accept := range []Accept{AcceptFind, AcceptExact, AcceptNew} {
				if input == "" && accept == AcceptNew {
					continue
				}
				_, err := s.Resolve(t.Context(), Input{Text: input}, accept)
				if p := wantCode(t, err, "INVALID_ARGUMENT", 2); !strings.Contains(p.Fix, fix) {
					t.Errorf("%q: fix = %q, want %q in it", input, p.Fix, fix)
				}
			}
		}
		_, err := s.Get(t.Context(), Input{Text: "nowhere:plan"})
		if p := wantCode(t, err, "NOT_FOUND", 3); !strings.Contains(p.Fix, "kb store list") {
			t.Errorf("fix = %q", p.Fix)
		}
		if _, err := s.Resolve(t.Context(), Input{Text: "scratch:a"}, 0); err == nil {
			t.Error("an unset Accept was not refused")
		}
	})
}

func TestResolveExactAndNew(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{
			"notes/" + idA + "-plan.md": "plan",
			rowPath(t, idA):             "aliases: [\"tk-ab12\"]\n",
		})
		for _, input := range []string{"scratch:notes/plan", idA, "tk-ab12"} {
			res, err := s.Resolve(t.Context(), Input{Text: input}, AcceptExact)
			if err != nil || res.Document == nil || res.Document.ID != idA || res.ByFragment {
				t.Errorf("Resolve(%s) = %+v, %v", input, res, err)
			}
		}
		for _, input := range []string{"plan", "notes/plan", "scratch:plan", "scratch:notes/pla", idB, "aaaa"} {
			_, err := s.Resolve(t.Context(), Input{Text: input}, AcceptExact)
			p := wantCode(t, err, "NOT_FOUND", 3)
			if !strings.Contains(p.Fix, "kb search") || strings.Contains(p.Message+p.Fix, "scratch:notes/plan") {
				t.Errorf("%s: error %q with fix %q must point at search and name no candidate", input, p.Message, p.Fix)
			}
		}

		res, err := s.Resolve(t.Context(), Input{Text: "scratch:new/doc"}, AcceptNew)
		if err != nil || res.Address.String() != "scratch:new/doc" || res.Document != nil || res.Store != st {
			t.Errorf("Resolve new = %+v, %v", res, err)
		}
		for _, input := range []string{idA, "plan", "scratch:New", "scratch:a/att-b"} {
			_, err := s.Resolve(t.Context(), Input{Text: input}, AcceptNew)
			wantCode(t, err, "INVALID_ARGUMENT", 2)
		}
	})
}

func TestMatchTiers(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{
			idA + "-go.md":                 "exact",
			"guides/" + idB + "-gopher.md": "prefix",
			"guides/" + idC + "-mango.md":  "substring",
		})
		for input, want := range map[string]string{"go": "exact", "gop": "prefix", "ngo": "substring"} {
			if got := body(t, s, input); got != want {
				t.Errorf("Get(%s) = %q, want %q", input, got, want)
			}
		}
		_, err := s.Get(t.Context(), Input{Text: "scratch:guides"})
		p := wantCode(t, err, "AMBIGUOUS", 2)
		if want := []string{"scratch:guides/gopher", "scratch:guides/mango"}; !slices.Equal(p.ValidValues, want) {
			t.Errorf("valid values = %v, want %v", p.ValidValues, want)
		}
	})
}

// hosted registers a GitHub store whose clone holds every blob, so that a read of
// it needs no host.
func hosted(t *testing.T, s *Stores, name, owner string, files map[string]string) Store {
	t.Helper()
	dir, _ := gittest.BareWithTree(t, files)
	st := Store{
		Key: name + "-" + idC, Name: name, Directory: testDir, Backend: BackendGitHub,
		Repo:    Repo{Host: "github.com", Owner: owner, Name: "kb"},
		repoKey: repoKey(name + "-" + idB),
	}
	reg, err := s.updateRegistry(t.Context(), func(reg registry) (registry, error) {
		return reg.with(st), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.layout.reposDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, s.layout.repoDir(st.repoKey)); err != nil {
		t.Fatal(err)
	}
	return reg.byKey(st.Key)
}

func TestAmbiguousOrder(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		for _, name := range []string{"beta", "alpha"} {
			b.commit(t, s, b.init(t, s, name, ""), map[string]string{"notes/" + idA + "-plan.md": name})
		}
		local := []string{"alpha:notes/plan", "beta:notes/plan"}
		for _, remote := range []string{"", "git@github.com:p3bot/x.git"} {
			// An id in several stores is ordered as a fragment is.
			for _, input := range []string{"plan", idA} {
				_, err := s.Get(t.Context(), Input{Text: input, Remote: remote})
				if got := wantCode(t, err, "AMBIGUOUS", 2).ValidValues; !slices.Equal(got, local) {
					t.Errorf("%s with remote %q = %v, want %v", input, remote, got, local)
				}
			}
		}
	})
}

func TestAmbiguousOrderPutsTheRemotesOwnerFirst(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	files := map[string]string{"notes/" + idA + "-plan.md": "plan"}
	for _, name := range []string{"beta", "alpha"} {
		commitDocs(t, s, initStore(t, s, name, ""), files)
	}
	hosted(t, s, "zeta", "P3bot", map[string]string{configPath: declared + "name: \"zeta\"\nfields: {}\n", ".docstore/notes/" + idA + "-plan.md": "plan"})
	first := []string{"zeta:notes/plan", "alpha:notes/plan", "beta:notes/plan"}
	last := []string{"alpha:notes/plan", "beta:notes/plan", "zeta:notes/plan"}
	for remote, want := range map[string][]string{
		"https://github.com/p3bot/x.git": first,
		"git@GitHub.com:p3BOT/x.git":     first,
		"https://github.com/other/x.git": last,
		"https://gitlab.com/p3bot/x.git": last,
		"":                               last,
	} {
		_, err := s.Get(t.Context(), Input{Text: "plan", Remote: remote})
		if got := wantCode(t, err, "AMBIGUOUS", 2).ValidValues; !slices.Equal(got, want) {
			t.Errorf("candidates with remote %q = %v, want %v", remote, got, want)
		}
	}
}

func TestRemoteOwner(t *testing.T) {
	t.Parallel()
	for remote, want := range map[string]string{
		"https://github.com/p3bot/x.git":         "github.com p3bot",
		"https://user:pw@github.com:443/p3bot/x": "github.com p3bot",
		"ssh://git@github.com:22/p3bot/x.git":    "github.com p3bot",
		"git@github.com:p3bot/x.git":             "github.com p3bot",
		"github.com:/p3bot/x.git/":               "github.com p3bot",
		"https://gitlab.com/group/sub/x.git":     "gitlab.com group/sub",
		"":                                       " ",
		"/srv/git/x.git":                         " ",
		"../x":                                   " ",
		"file:///srv/git/x.git":                  " ",
		"https://github.com/x":                   " ",
		"https://%zz/a/b":                        " ",
	} {
		host, owner := remoteOwner(remote)
		if got := host + " " + owner; got != want {
			t.Errorf("remoteOwner(%q) = %q, want %q", remote, got, want)
		}
	}
}

// Files added outside docstore can share an address or an id, and can have a
// path that no address is written for.
func TestFilesAddedOutside(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{
			idA + "-plan.md":          "a",
			idB + "-plan.md":          "b",
			"copy/" + idA + "-old.md": "copy",
			"odd\tname.md":            "odd",
		})
		_, err := s.Get(t.Context(), Input{Text: "scratch:plan"})
		if p := wantCode(t, err, "AMBIGUOUS", 2); !slices.Equal(p.ValidValues, []string{idA, idB}) {
			t.Errorf("one address: valid values = %v, want the ids", p.ValidValues)
		}
		_, err = s.Get(t.Context(), Input{Text: idA})
		if p := wantCode(t, err, "AMBIGUOUS", 2); !slices.Equal(p.ValidValues, []string{"scratch:copy/old", "scratch:plan"}) {
			t.Errorf("one id: valid values = %v, want the addresses", p.ValidValues)
		}
		_, err = s.Get(t.Context(), Input{Text: "odd"})
		wantCode(t, err, "NOT_FOUND", 3)
		page, err := s.List(t.Context(), ListRequest{Dir: "scratch:"})
		if err != nil || page.Total != 4 {
			t.Errorf("List = %+v, %v; want the oddly named file listed", page, err)
		}
	})
}

// A fragment's matches are counted and listed as documents, though several can
// share an address.
func TestAmbiguousFragmentListsDocuments(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		files := map[string]string{
			"a/" + idA + "-plan.md": "a",
			"a/" + idB + "-plan.md": "b",
			"b/" + idC + "-plan.md": "c",
			"c/" + idC + "-note.md": "registered",
			"c/note.md":             "unregistered",
		}
		for _, dir := range []string{"d", "e", "f", "g", "h", "i"} {
			files[dir+"/"+idA+"-memo.md"] = "memo"
			files[dir+"/"+idB+"-memo.md"] = "memo"
		}
		b.commit(t, s, st, files)
		for input, want := range map[string][]string{
			"plan": {idA, idB, "scratch:b/plan"},
			// With no id, only the shared address can name the file.
			"note": {"scratch:c/note", idC},
		} {
			_, err := s.Get(t.Context(), Input{Text: input})
			if p := wantCode(t, err, "AMBIGUOUS", 2); !slices.Equal(p.ValidValues, want) {
				t.Errorf("%s: valid values = %v, want %v", input, p.ValidValues, want)
			}
		}
		_, err := s.Get(t.Context(), Input{Text: "memo"})
		if p := wantCode(t, err, "AMBIGUOUS", 2); detail(p, "matches") != "12" || len(p.ValidValues) != 0 {
			t.Errorf("memo: matches = %q with valid values %v, want only the count 12", detail(p, "matches"), p.ValidValues)
		}
	})
}

func TestGetAttachment(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{
			"notes/" + idA + "-plan.md":       "plan",
			"notes/" + idA + "-att-flow.png":  "beside",
			"stray/" + idA + "-att-flow.png":  "stray",
			"stray/" + idA + "-att-readme.md": "far",
			"notes/" + idB + "-bare.md":       "bare",
			"loose.md":                        "loose",
		})
		for name, want := range map[string]string{"flow.png": "beside", "readme.md": "far"} {
			for range 2 {
				att, err := s.GetAttachment(t.Context(), Input{Text: "scratch:notes/plan"}, name)
				if err != nil {
					t.Fatal(err)
				}
				if b, err := os.ReadFile(att.Path); err != nil || string(b) != want || !filepath.IsAbs(att.Path) {
					t.Errorf("%s = %q, %v at %s; want %q", name, b, err, att.Path, want)
				}
			}
		}
		for doc, values := range map[string][]string{
			"scratch:notes/plan": {"flow.png", "readme.md"}, "scratch:notes/bare": nil, "scratch:loose": nil,
		} {
			_, err := s.GetAttachment(t.Context(), Input{Text: doc}, "../../x.png")
			if p := wantCode(t, err, "NOT_FOUND", 3); !slices.Equal(p.ValidValues, values) {
				t.Errorf("%s: valid values = %v, want %v", doc, p.ValidValues, values)
			}
		}
	})
}

func TestListOrderAndPaging(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.init(t, s, "empty", "")
		b.commit(t, s, st, map[string]string{
			"notes/" + idA + "-last.md":  "# Last",
			rowPath(t, idA):              "order: \"a1\"\n",
			"notes/" + idC + "-tie.md":   "# Tie",
			rowPath(t, idC):              "order: \"a0\"\nstatus: \"draft\"\n",
			"notes/" + idB + "-first.md": "# First",
			rowPath(t, idB):              "order: \"a0\"\n",
			"notes/deep/sub/loose.md":    "loose",
		})
		list := func(req ListRequest) (lines []string, page Page[Entry]) {
			page, err := s.List(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range page.Items {
				line := e.Address.String()
				if e.Document == nil {
					line += "/"
				}
				lines = append(lines, line)
			}
			return lines, page
		}
		if got, want := strings.Join(list1(list(ListRequest{Dir: "scratch:notes"})), " "),
			"scratch:notes/deep/ scratch:notes/first scratch:notes/tie scratch:notes/last"; got != want {
			t.Errorf("listing = %s, want %s", got, want)
		}
		if got := list1(list(ListRequest{})); !slices.Equal(got, []string{"scratch:notes/"}) {
			t.Errorf("every root = %v", got)
		}
		if got := list1(list(ListRequest{Dir: "scratch:", Recursive: true})); len(got) != 4 {
			t.Errorf("recursive = %v", got)
		}
		if got, page := list(ListRequest{Dir: "empty:"}); len(got) != 0 || page.Total != 0 {
			t.Errorf("the top of an empty store = %v", got)
		}

		var paged []string
		req := ListRequest{Dir: "scratch:notes", Paging: Paging{Limit: 3}}
		lines, page := list(req)
		paged = append(paged, lines...)
		if page.Total != 4 || page.Next == "" {
			t.Fatalf("page = %+v", page)
		}
		if status, ok := page.Items[2].Document.Row["status"].Text(); !ok || status != "draft" {
			t.Errorf("row = %v", page.Items[2].Document.Row)
		}
		req.Cursor = page.Next
		lines, page = list(req)
		paged = append(paged, lines...)
		if len(paged) != 4 || page.Next != "" {
			t.Errorf("paged = %v, next %q", paged, page.Next)
		}

		b.commit(t, s, st, map[string]string{"other.md": "moves the head"})
		_, err := s.List(t.Context(), req)
		wantCode(t, err, "CURSOR_INVALID", 5)
		for dir, code := range map[string]string{"scratch": "INVALID_ARGUMENT", "scratch@v1:": "INVALID_ARGUMENT", "nowhere:": "NOT_FOUND"} {
			_, err := s.List(t.Context(), ListRequest{Dir: dir})
			if err == nil {
				t.Fatalf("List(%s) succeeded", dir)
			}
			wantCode(t, err, code, map[string]int{"INVALID_ARGUMENT": 2, "NOT_FOUND": 3}[code])
		}
	})
}

func TestListOfNoDirectory(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{
			"a/" + idA + "-login.md":        "login",
			"both/" + idB + "-plan.md":      "plan",
			"both/plan/" + idC + "-part.md": "part",
			"stray/" + idA + "-att-x.png":   "attachment",
			"Bad Dir/e.md":                  "added with git",
		})
		// The sync hint of a hosted store has its own test; a local store never has one.
		fixOf := func(p fault.ErrorPayload) string {
			if st.Backend == BackendLocal {
				return p.Fix
			}
			fix, _, _ := strings.Cut(p.Fix, "; if another machine")
			return fix
		}
		for _, recursive := range []bool{false, true} {
			for dir, want := range map[string]struct{ message, fix, neutral string }{
				"nothing":       {"no document is in scratch:nothing", "run kb list scratch: to find the right path", "list scratch: to find the right path"},
				"M":             {"no document is in scratch:M", "run kb list scratch: to find the right path", "list scratch: to find the right path"},
				".meta":         {"no document is in scratch:.meta", "run kb list scratch: to find the right path", "list scratch: to find the right path"},
				"stray":         {"no document is in scratch:stray", "run kb list scratch: to find the right path", "list scratch: to find the right path"},
				"bot":           {"no document is in scratch:bot", "run kb list scratch: to find the right path", "list scratch: to find the right path"},
				"a/nope/deeper": {"no document is in scratch:a/nope/deeper", "run kb list scratch:a to find the right path", "list scratch:a to find the right path"},
				"Bad Dir/x":     {"no document is in scratch:Bad Dir/x", "run kb list 'scratch:Bad Dir' to find the right path", "list scratch:Bad Dir to find the right path"},
				"a/login":       {"scratch:a/login is a document, not a directory", "run kb get scratch:a/login to see what it holds", "read scratch:a/login to see what it holds"},
			} {
				req := ListRequest{Dir: "scratch:" + dir, Recursive: recursive, Paging: Paging{Limit: 1}}
				for vocabulary, fix := range map[*Vocabulary]string{&kbVocabulary: want.fix, {}: want.neutral} {
					s.settings.Vocabulary = *vocabulary
					page, err := s.List(t.Context(), req)
					p := wantCode(t, err, "NOT_FOUND", 3)
					if p.Message != want.message || fixOf(p) != fix || len(page.Items) != 0 || page.Total != 0 {
						t.Errorf("%s, recursive %t: %q with fix %q and page %+v; want %q with fix %q",
							dir, recursive, p.Message, p.Fix, page, want.message, fix)
					}
				}
			}
			for dir, want := range map[string]string{"Bad Dir": "scratch:Bad Dir/e", "both/plan": "scratch:both/plan/part"} {
				page, err := s.List(t.Context(), ListRequest{Dir: "scratch:" + dir, Recursive: recursive})
				if err != nil || page.Total != 1 || page.Items[0].Address.String() != want {
					t.Errorf("%s, recursive %t = %+v, %v; want %s", dir, recursive, page, err, want)
				}
			}
		}
	})
}

func list1(lines []string, _ Page[Entry]) []string { return lines }

func TestSearch(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		for _, name := range []string{"one", "two"} {
			b.commit(t, s, b.init(t, s, name, ""), map[string]string{
				idA + "-zebra.md": "# Striped\n\nOf " + name,
				idB + "-other.md": "# Other\n\nMentions a zebra crossing, with many more words to dilute the match.",
			})
		}
		search := func(req SearchRequest) Page[Document] {
			page, err := s.Search(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			return page
		}
		page := search(SearchRequest{Terms: "zebra", Paging: Paging{Limit: 3}})
		if page.Total != 4 || len(page.Items) != 3 || page.Items[0].Name != "zebra" || page.Items[1].Name != "zebra" {
			t.Errorf("search = %+v", page)
		}
		rest := search(SearchRequest{Terms: "zebra", Paging: Paging{Limit: 3, Cursor: page.Next}})
		if rest.Offset != 3 || len(rest.Items) != 1 || rest.Next != "" {
			t.Errorf("second page = %+v", rest)
		}
		for _, stores := range [][]string{{"two"}, {"two", "two"}} {
			if page := search(SearchRequest{Terms: "zebra", Stores: stores}); page.Total != 2 || page.Items[0].Store.Name != "two" {
				t.Errorf("search of %v = %+v", stores, page)
			}
		}
		if page := search(SearchRequest{Terms: `"AND (`}); page.Total != 0 {
			t.Errorf("search with operators = %+v", page)
		}
		_, err := s.Search(t.Context(), SearchRequest{Terms: "x", Stores: []string{"three"}})
		wantCode(t, err, "NOT_FOUND", 3)
	})
}

func TestResolveIDPrefix(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		b.commit(t, s, st, map[string]string{
			"t/" + idA + "-one.md":    "one",
			"t/aaaab23456-two.md":     "two",
			"t/in/aaaac23456-deep.md": "deep",
		})
		res, err := s.ResolveIDPrefix(t.Context(), "scratch:t", "aaaab")
		if err != nil || res.Address.String() != "scratch:t/two" || res.ByFragment {
			t.Errorf("ResolveIDPrefix = %+v, %v", res, err)
		}
		_, err = s.ResolveIDPrefix(t.Context(), "scratch:t", "aaaa")
		if p := wantCode(t, err, "AMBIGUOUS", 2); !slices.Equal(p.ValidValues, []string{"scratch:t/one", "scratch:t/two"}) {
			t.Errorf("valid values = %v", p.ValidValues)
		}
		_, err = s.ResolveIDPrefix(t.Context(), "scratch:t", "aaa")
		wantCode(t, err, "INVALID_ARGUMENT", 2)
		_, err = s.ResolveIDPrefix(t.Context(), "scratch:t", "zzzz")
		wantCode(t, err, "NOT_FOUND", 3)
	})
}
