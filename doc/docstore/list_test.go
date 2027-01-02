package docstore

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
)

const idReadme = "k7m2x9qwtz"

var (
	acmeFiles = map[string]string{
		"designs/api/" + idA + "-tokens.md": "tokens",
		"designs/" + idB + "-old-plan.md":   "old plan",
		"designs-old/" + idC + "-login.md":  "login",
		"plans/ddddddddd2-build-order.md":   "build order",
		"plans/eeeeeeeee2-rollout.md":       "rollout",
		idReadme + "-readme.md":             "readme",
	}
	betaFiles = map[string]string{"notes/fffffffff2-acme-login.md": "login"}
)

func (b *backend) listStores(t *testing.T) (s *Stores, acme, beta Store) {
	t.Helper()
	s = b.stores(t)
	s.settings.Vocabulary = kbVocabulary
	acme, beta = b.init(t, s, "acme", "work"), b.init(t, s, "beta-docs", "")
	b.commit(t, s, acme, acmeFiles)
	b.commit(t, s, beta, betaFiles)
	return s, acme, beta
}

// entryLabels writes each entry as a tool prints it.
func entryLabels(t *testing.T, entries []Entry) []string {
	t.Helper()
	var out []string
	for _, e := range entries {
		label := e.Address.String()
		if e.Kind == EntryDirectory {
			label += "/"
		}
		if (e.Kind == EntryDocument) != (e.Document != nil) || (e.Kind == EntryDirectory) != (e.Dir != "") || e.Store.Key == "" {
			t.Errorf("entry = %+v", e)
		}
		out = append(out, label)
	}
	return out
}

// listing joins the pages of a listing, each of limit entries.
func listing(t *testing.T, s *Stores, req ListRequest) []string {
	t.Helper()
	var out []string
	for {
		page, err := s.List(t.Context(), req)
		if err != nil {
			t.Fatalf("List(%q): %v", req.Filter, err)
		}
		if page.Offset != len(out) {
			t.Errorf("List(%q): offset = %d, want %d", req.Filter, page.Offset, len(out))
		}
		out = append(out, entryLabels(t, page.Items)...)
		if page.Next == "" {
			if page.Total != len(out) {
				t.Errorf("List(%q): total = %d, want %d", req.Filter, page.Total, len(out))
			}
			return out
		}
		req.Cursor = page.Next
	}
}

// fixOf is the fix without the hint to sync, which a hosted store's alone has.
func fixOf(t *testing.T, b *backend, p fault.ErrorPayload) string {
	t.Helper()
	fix, hint, hinted := strings.Cut(p.Fix, "; if another machine")
	if hinted != (b.host != nil) || hinted && !strings.Contains(hint, " last synced ") {
		t.Errorf("fix = %q, want the age of the last sync of a hosted store alone", p.Fix)
	}
	return fix
}

func TestListFilter(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, acme, _ := b.listStores(t)
		tree := []string{
			"acme:designs/", "acme:designs/api/", "acme:designs/api/tokens", "acme:designs/old-plan",
			"acme:designs-old/", "acme:designs-old/login",
		}
		for filter, want := range map[string][]string{
			"":               {"acme:designs/", "acme:designs-old/", "acme:plans/", "acme:readme", "beta-docs:notes/"},
			"acme:":          {"acme:designs/", "acme:designs-old/", "acme:plans/", "acme:readme"},
			"acme:designs":   {"acme:designs/", "acme:designs-old/"},
			"acme:designs/":  {"acme:designs/api/", "acme:designs/old-plan"},
			"acme:designs/o": {"acme:designs/old-plan"},
			"acme:designs/a": {"acme:designs/api/tokens"},
			"acme:p":         {"acme:plans/build-order", "acme:plans/rollout"},
			"acme:P":         {"acme:plans/build-order", "acme:plans/rollout"},
			"acme:readme":    {"acme:readme"},
			"work:designs":   {"acme:designs/", "acme:designs-old/"},
			"plan":           {"acme:designs/old-plan", "acme:plans/"},
			"PLAN":           {"acme:designs/old-plan", "acme:plans/"},
			"/plan":          {"acme:plans/build-order", "acme:plans/rollout"},
			"/login":         {"acme:designs-old/login"},
			"acme":           {"acme:", "beta-docs:notes/acme-login"},
			"beta":           {"beta-docs:notes/"},
			// The alias alone matches, and the rows have the name of the addresses.
			"work":   {"acme:designs/", "acme:designs-old/", "acme:plans/", "acme:readme"},
			idReadme: {"acme:readme"},
		} {
			if got := listing(t, s, ListRequest{Filter: filter}); !slices.Equal(got, want) {
				t.Errorf("%q = %q, want %q", filter, got, want)
			}
		}
		if got := listing(t, s, ListRequest{Filter: "acme:designs", Tree: true}); !slices.Equal(got, tree) {
			t.Errorf("tree = %q, want %q", got, tree)
		}
		for _, filter := range []string{"", "acme:", "acme:p", "acme:designs", "plan", "acme", "beta", "/"} {
			for _, tree := range []bool{false, true} {
				whole := listing(t, s, ListRequest{Filter: filter, Tree: tree})
				for limit := 1; limit <= len(whole); limit++ {
					req := ListRequest{Filter: filter, Tree: tree, Paging: Paging{Limit: limit}}
					if got := listing(t, s, req); !slices.Equal(got, whole) {
						t.Errorf("%q, tree %t, pages of %d = %q, want %q", filter, tree, limit, got, whole)
					}
				}
			}
		}
		b.commit(t, s, acme, map[string]string{"notes/ggggggggg2-acme-login.md": "login"})
		want := []string{"acme:", "acme:notes/acme-login", "beta-docs:notes/acme-login"}
		if got := listing(t, s, ListRequest{Filter: "acme"}); !slices.Equal(got, want) {
			t.Errorf("acme = %q, want %q", got, want)
		}
	})
}

func TestListCursorIsBoundToTheRequest(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, acme, _ := b.listStores(t)
		first, err := s.List(t.Context(), ListRequest{Filter: "acme:designs", Paging: Paging{Limit: 1}})
		if err != nil || first.Next == "" {
			t.Fatalf("List = %+v, %v", first, err)
		}
		next := ListRequest{Filter: "acme:designs", Paging: Paging{Cursor: first.Next}}
		refused := func(what string, req ListRequest) {
			t.Helper()
			req.Cursor = first.Next
			_, err := s.List(t.Context(), req)
			if p := fault.Payload(err); err == nil || p.Code != "CURSOR_INVALID" {
				t.Errorf("%s: error = %v", what, err)
			}
		}
		refused("another filter", ListRequest{Filter: "acme:design"})
		refused("a filter that matches nothing", ListRequest{Filter: "acme:x"})
		refused("the tree", ListRequest{Filter: "acme:designs", Tree: true})
		if _, err := s.List(t.Context(), next); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetAlias(t.Context(), "acme", "elsewhere"); err != nil {
			t.Fatal(err)
		}
		refused("another alias", next)
		if _, err := s.SetAlias(t.Context(), "acme", "work"); err != nil {
			t.Fatal(err)
		}
		b.commit(t, s, acme, map[string]string{"more.md": "more"})
		refused("other content", next)
	})
}

// A second store with the real name of the first has the rows of the first print its
// alias, though nothing of the first changed.
func TestListCursorIsBoundToTheNameThatRowsPrint(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _, _ := b.listStores(t)
		req := ListRequest{Filter: "work:designs", Paging: Paging{Limit: 1}}
		first, err := s.List(t.Context(), req)
		if err != nil || first.Next == "" || !slices.Equal(entryLabels(t, first.Items), []string{"acme:designs/"}) {
			t.Fatalf("List = %+v, %v", first, err)
		}
		initStore(t, s, "acme", "other")
		again, err := s.List(t.Context(), req)
		if err != nil || !slices.Equal(entryLabels(t, again.Items), []string{"work:designs/"}) {
			t.Fatalf("List = %+v, %v", again, err)
		}
		req.Cursor = first.Next
		_, err = s.List(t.Context(), req)
		wantCode(t, err, "CURSOR_INVALID", 5)
	})
}

func TestListFindsNothing(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, acme, _ := b.listStores(t)
		b.init(t, s, "empty", "")
		b.commit(t, s, acme, map[string]string{"Bad Dir/e.md": "added with git", "stray/" + idA + "-att-x.png": "attachment"})
		const (
			right    = " to find the right path"
			anywhere = " to look for the name in every store, at any depth"
			content  = "run kb search <terms> to find a document by its content"
		)
		for filter, want := range map[string][2]string{
			"acme:login":          {`no name at the top of acme starts with "login"`, "run kb list acme:" + right + ", or run kb list login" + anywhere},
			"work:login":          {`no name at the top of acme starts with "login"`, "run kb list acme:" + right + ", or run kb list login" + anywhere},
			"empty:login":         {`no name at the top of empty starts with "login"`, "run kb list empty:" + right + ", or run kb list login" + anywhere},
			"acme:designs/login":  {`no name in acme:designs/ starts with "login"`, "run kb list acme:designs/" + right + ", or run kb list login" + anywhere},
			"acme:nodir/login":    {"no directory acme:nodir/ exists", "run kb list acme:" + right + ", or run kb list login" + anywhere},
			"acme:nodir/":         {"no directory acme:nodir/ exists", "run kb list acme:" + right + ", or run kb list nodir/" + anywhere},
			"empty:nodir/":        {"no directory empty:nodir/ exists", "run kb list empty:" + right + ", or run kb list nodir/" + anywhere},
			"acme:stray/":         {"no directory acme:stray/ exists", "run kb list acme:" + right + ", or run kb list stray/" + anywhere},
			"acme:Designs/no/x y": {"no directory acme:Designs/no/ exists", "run kb list acme:designs/" + right + ", or run kb list 'x y'" + anywhere},
			"acme:bad dir/x":      {`no name in acme:Bad Dir/ starts with "x"`, "run kb list 'acme:Bad Dir/'" + right + ", or run kb list x" + anywhere},
			// Alone, each of these would be an address, a path, or a flag.
			"acme:a:b":   {`no name at the top of acme starts with "a:b"`, "run kb list acme:" + right},
			"acme:~me":   {`no name at the top of acme starts with "~me"`, "run kb list acme:" + right},
			"acme:-all":  {`no name at the top of acme starts with "-all"`, "run kb list acme:" + right},
			"zebra":      {`no store, directory, or document has a name that contains "zebra"`, content},
			"acme/":      {`no store, directory, or document has a name that contains "acme/"`, content},
			"/home/x":    {`no store, directory, or document has a name that contains "/home/x"`, content},
			"p%n":        {`no store, directory, or document has a name that contains "p%n"`, content},
			"benchmarks": {`no document has the id "benchmarks", and no store, directory, or document has a name that contains it`, content},
		} {
			for _, tree := range []bool{false, true} {
				page, err := s.List(t.Context(), ListRequest{Filter: filter, Tree: tree})
				p := wantCode(t, err, "NOT_FOUND", 3)
				if fix := fixOf(t, b, p); p.Message != want[0] || fix != want[1] || len(page.Items) != 0 || page.Total != 0 {
					t.Errorf("%q: %q with fix %q; want %q with fix %q", filter, p.Message, fix, want[0], want[1])
				}
			}
		}
		_, err := s.List(t.Context(), ListRequest{Filter: "acme:designs/old-plan/"})
		p := wantCode(t, err, "NOT_FOUND", 3)
		if p.Message != "acme:designs/old-plan is a document, not a directory" || p.Fix != "run kb get acme:designs/old-plan to see what it holds" {
			t.Errorf("a document: %q with fix %q", p.Message, p.Fix)
		}
		s.settings.Vocabulary = Vocabulary{}
		_, err = s.List(t.Context(), ListRequest{Filter: "acme:login"})
		p = wantCode(t, err, "NOT_FOUND", 3)
		if fix := fixOf(t, b, p); fix != "list acme:"+right+`, or list the names that contain "login"`+anywhere {
			t.Errorf("neutral fix = %q", fix)
		}
		// A directory beside a document of its name is still listed.
		b.commit(t, s, acme, map[string]string{"designs/old-plan/part.md": "part"})
		if got := listing(t, s, ListRequest{Filter: "acme:designs/old-plan/"}); !slices.Equal(got, []string{"acme:designs/old-plan/part"}) {
			t.Errorf("a directory with the name of a document = %q", got)
		}
		for _, filter := range []string{"empty:", "empty", "mpt"} {
			if got := listing(t, s, ListRequest{Filter: filter, Tree: true}); len(got) != 0 {
				t.Errorf("%q = %q, want the empty store", filter, got)
			}
		}
	})
}

// A word can have the shape of an id.
func TestListOfAWordShapedLikeAnID(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _, beta := b.listStores(t)
		b.commit(t, s, beta, map[string]string{"old/benchmarks/x.md": "x", "aliased/" + idB + "-y.md": "y", rowPath(t, idB): "aliases: [\"benchmarks\"]\n"})
		if got := listing(t, s, ListRequest{Filter: "benchmarks"}); !slices.Equal(got, []string{"beta-docs:old/benchmarks/x"}) {
			t.Errorf("benchmarks = %q", got)
		}
		// Each document with an id is an entry.
		if got := listing(t, s, ListRequest{Filter: idB, Tree: true}); !slices.Equal(got, []string{"acme:designs/old-plan", "beta-docs:aliased/y"}) {
			t.Errorf("an id of two documents = %q", got)
		}
	})
}

func TestListAndStoresOfAnotherKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		_, err := kb.List(t.Context(), ListRequest{Filter: idC})
		wantWrongKind(t, "the id of a script", err, idC)
		for _, name := range []string{"sync", "tools", "bin/"} {
			_, err := kb.List(t.Context(), ListRequest{Filter: name})
			wantCode(t, err, "NOT_FOUND", 3)
		}
		// Looking this up as an id reads the store of scripts, whose names stay unmatched.
		commitDocs(t, oi, tools, map[string]string{"bin/hhhhhhhhh2-benchmarks" + string(scriptKind.Extension): "x\n"})
		_, err = kb.List(t.Context(), ListRequest{Filter: "benchmarks"})
		wantCode(t, err, "NOT_FOUND", 3)
		co, err := oi.Create(t.Context(), "tools:bin/new")
		if err != nil {
			t.Fatal(err)
		}
		_, err = kb.List(t.Context(), ListRequest{Filter: co.ID})
		wantWrongKind(t, "the id of a new script", err, co.ID)
	})
}

// Only a filter that can be an id asks the host of a store of another kind.
func TestListSyncsAnotherKindOnlyForAnID(t *testing.T) {
	t.Parallel()
	kb, _, _, tools := newHostedBackend(t).twoKinds(t)
	listAll(t, kb)
	for filter, synced := range map[string]bool{"": false, "notes": false, "docs:notes/": false, idA: true} {
		if err := kb.withStore(t.Context(), tools, func() error { return kb.writeSync(tools.repoKey, syncRecord{}) }); err != nil {
			t.Fatal(err)
		}
		listing(t, kb, ListRequest{Filter: filter})
		if got := !lastSync(t, kb, tools).Synced.IsZero(); got != synced {
			t.Errorf("%q: synced the store of another kind = %t", filter, got)
		}
	}
}

func TestDocumentNeverCheckedIn(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, acme, _ := b.listStores(t)
		clock := &testClock{t: time.Now()}
		s.now = clock.now
		co, err := s.Create(t.Context(), "acme:notes/new")
		if err != nil {
			t.Fatal(err)
		}
		b.commit(t, s, acme, map[string]string{"about-" + co.ID + "/x.md": "x"})
		in := Input{Text: co.ID}
		var first fault.ErrorPayload
		for i, read := range []func(context.Context) error{
			func(ctx context.Context) error { _, err := s.Get(ctx, in); return err },
			func(ctx context.Context) error { _, err := s.GetAttachment(ctx, in, "x.png"); return err },
			func(ctx context.Context) error { _, err := s.List(ctx, ListRequest{Filter: co.ID}); return err },
		} {
			p := wantCode(t, read(t.Context()), "NOT_FOUND", 3)
			if i == 0 {
				first = p
				if p.Message != "document "+co.ID+" was never checked in, and is being created at "+co.Path || detail(p, "checkout_path") != co.Path || detail(p, "age") == "" {
					t.Errorf("payload = %+v", p)
				}
				wantHolds(t, "fix", p.Fix, "if this session holds the checkout, run kb checkin <path> or run kb discard <path>",
					"otherwise another session may be editing it, so report the path and age to the user")
			}
			if p.Message != first.Message || p.Fix != first.Fix || !slices.Equal(p.Details, first.Details) {
				t.Errorf("read %d: payload = %+v, want %+v", i, p, first)
			}
		}
	})
}

func TestListBesideABrokenStore(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _, beta := b.listStores(t)
		commitDocs(t, s, beta, map[string]string{"config.cue": gone})
		for filter, want := range map[string][]string{
			"plan": {"acme:designs/old-plan", "acme:plans/"}, idReadme: {"acme:readme"},
		} {
			page, err := s.List(t.Context(), ListRequest{Filter: filter})
			if err != nil || !slices.Equal(entryLabels(t, page.Items), want) {
				t.Errorf("%q = %+v, %v", filter, page, err)
			}
			wantCode(t, wantLeftOut(t, filter, page.Notices, beta), "STORE_CONFIG_MISSING", 78)
		}
		for _, filter := range []string{"beta", "zebra", "benchmarks"} {
			page, err := s.List(t.Context(), ListRequest{Filter: filter})
			wantCode(t, err, "STORE_CONFIG_MISSING", 78)
			if len(page.Notices) != 0 {
				t.Errorf("%q: notices = %+v, want the error alone", filter, page.Notices)
			}
		}
		// A store that was named needs no other.
		_, err := s.List(t.Context(), ListRequest{Filter: "acme:zebra"})
		wantCode(t, err, "NOT_FOUND", 3)
	})
}

// A list that finds nothing answers again when another process indexed a match
// before it returned. Its last look at the clock is for the words of the error.
func TestListWhileTheIndexMoves(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s, acme, _ := b.listStores(t)
	listAll(t, s)
	other := b.open(t, s.layout, s.settings, nil)
	looks, last := 0, 0
	s.now = func() time.Time {
		if looks++; looks == last {
			b.commit(t, s, acme, map[string]string{"zebra.md": "zebra"})
			listAll(t, other)
		}
		return time.Now()
	}
	_, err := s.List(t.Context(), ListRequest{Filter: "zebra"})
	wantCode(t, err, "NOT_FOUND", 3)
	looks, last = 0, looks
	if got := listing(t, s, ListRequest{Filter: "zebra"}); !slices.Equal(got, []string{"acme:zebra"}) {
		t.Errorf("zebra = %q", got)
	}
}

// A store whose host is down still answers, also that a name is not in it.
func TestListWithTheHostDown(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s, _, _ := b.listStores(t)
	listAll(t, s)
	b.down(true)
	s.now = func() time.Time { return time.Now().Add(2 * DefaultSyncTTL) }
	for _, filter := range []string{"plan", idReadme} {
		page, err := s.List(t.Context(), ListRequest{Filter: filter})
		if err != nil || page.Total == 0 || len(page.Notices) != 2 {
			t.Errorf("%q = %+v, %v; want a notice for each store", filter, page, err)
		}
	}
	_, err := s.List(t.Context(), ListRequest{Filter: "zebra"})
	wantCode(t, err, "NOT_FOUND", 3)
	if n := noticesOf(t, err); len(n) != 2 || !hasCode(n[0].Cause, fault.CodeUpstreamError) {
		t.Errorf("notices = %+v", n)
	}
}
