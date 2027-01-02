package docstore

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/internal/gittest"
)

var (
	scriptKind = Kind{StoreKind: docformat.StoreKind{Name: "script", Syntax: docformat.SyntaxPlain}, Executable: true}
	shellKind  = Kind{StoreKind: docformat.StoreKind{Name: "script", Extension: ".sh", Syntax: docformat.SyntaxPlain}}
)

// as is the Stores of a tool of another kind on the same Layout.
func as(s *Stores, kind Kind) *Stores {
	other := *s
	other.kind = kind
	return &other
}

// syncFile is the only document of the store tools, of kind script.
const syncFile = "bin/" + idC + "-sync"

// twoKinds is a store of documents named docs, as metaStore is, and a store of
// scripts named tools, whose one script has the alias s-1, with the tool for each. On
// a shared backend one repository holds both.
func (b *backend) twoKinds(t *testing.T) (kb, oi *Stores, docs, tools Store) {
	t.Helper()
	kb = b.stores(t)
	kb.settings.Vocabulary = kbVocabulary
	kb.settings.Vocabulary.KindTools = map[string]string{"script": "oi"}
	oi = as(kb, scriptKind)
	oi.settings.Vocabulary = Vocabulary{}
	if b.shared {
		// The two are then each other's neighbour.
		b.host.add(t, "docs", "repo", map[string]string{
			"docs/config.cue":  declare(testKind.StoreKind) + "name: \"docs\"\nfields: {}\n",
			"tools/config.cue": declare(scriptKind.StoreKind) + "name: \"tools\"\nfields: {}\n",
		})
		both := registerAll(t, kb, gitHubHost+"/docs/repo")
		docs, tools = both["docs"], both["tools"]
	} else {
		docs, tools = b.init(t, kb, "docs", ""), b.init(t, oi, "tools", "")
	}
	commitDocs(t, kb, docs, map[string]string{
		"config.cue": configWith("docs", docformat.PolicyExclusive, testFields), planFile: "# The plan\n", rowPath(t, idA): planRow,
		"notes/" + idB + "-other.md": "other\n", rowPath(t, idB): "order: \"a1\"\n",
	})
	commitDocs(t, oi, tools, map[string]string{
		"config.cue": toolsConfig(scriptKind), syncFile: "# Sync everything\n", rowPath(t, idC): "order: \"a0\"\naliases: [\"s-1\"]\n",
		"bin/" + idC + "-att-lib.sh": "lib\n",
	})
	return kb, oi, docs, tools
}

func toolsConfig(kind Kind) string {
	return strings.Replace(configWith("tools", docformat.PolicyExclusive, testFields), declared, declare(kind.StoreKind), 1)
}

// wantWrongKind asserts a WRONG_KIND error of store tools, and its id.
func wantWrongKind(t *testing.T, what string, err error, id string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error, want WRONG_KIND", what)
	}
	p := wantCode(t, err, "WRONG_KIND", 2)
	cause, ok := errors.AsType[*WrongKindError](err)
	if !ok || len(cause.Found) != 1 {
		t.Fatalf("%s: cause = %+v", what, cause)
	}
	if f := cause.Found[0]; f.Store.Name != "tools" || f.Kind != "script" || f.ID != id || cause.Kind != "document" {
		t.Errorf("%s: found %+v, want id %q", what, f, id)
	}
	if detail(p, "store") != "tools" || detail(p, "kind") != "script" || detail(p, "id") != id {
		t.Errorf("%s: details = %v, want id %q", what, p.Details, id)
	}
	if slices.ContainsFunc(p.Details, func(d [2]string) bool { return d[0] == "id" }) != (id != "") {
		t.Errorf("%s: details = %v, want an id only when one was found", what, p.Details)
	}
	wantHolds(t, what+" message", p.Message, "tools", "script", id)
	wantHolds(t, what+" fix", p.Fix, "oi")
	if strings.Contains(p.Message+p.Fix, "bin/") {
		t.Errorf("%s: error shows more of the document: %s; %s", what, p.Message, p.Fix)
	}
}

func TestEveryOperationOnEachKind(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind  Kind
		title string
	}{
		"markdown":       {testKind, "Sync all"},
		"with extension": {shellKind, ""},
		"with none":      {scriptKind, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onEachBackend(t, func(t *testing.T, b *backend) {
				s := as(b.stores(t), tc.kind)
				st := b.init(t, s, "scratch", "")
				ext := string(tc.kind.Extension)
				ctx := t.Context()

				co, err := s.Create(ctx, "scratch:bin/sync-all")
				if err != nil {
					t.Fatal(err)
				}
				if got := filepath.Base(co.Path); got != co.ID+"-sync-all"+ext {
					t.Errorf("the new file is %s", got)
				}
				writeFile(t, co.Path, "# Sync all\necho findme\n")
				in := checkIn(t, s, co.Path)
				if in.Address.String() != "scratch:bin/sync-all" {
					t.Errorf("address = %s", in.Address)
				}
				doc, err := s.Get(ctx, Input{Text: "sync-al"})
				if err != nil || string(doc.Body) != "# Sync all\necho findme\n" || doc.Document.Title != tc.title || doc.Kind != tc.kind.StoreKind {
					t.Errorf("Get = %+v, %v", doc, err)
				}
				if page := listAll(t, s); page.Total != 1 || page.Items[0].Document.Name != "sync-all" || page.Items[0].Document.Title != tc.title {
					t.Errorf("List = %+v", page)
				}
				if page, err := s.Search(ctx, SearchRequest{Terms: "findme"}); err != nil || page.Total != 1 || page.Items[0].ID != co.ID {
					t.Errorf("Search = %+v, %v", page, err)
				}

				edit := checkOut(t, s, co.ID)
				att, err := s.Attach(ctx, edit.Path, writeTemp(t, "lib"), "lib"+ext+".sh")
				if err != nil {
					t.Fatal(err)
				}
				if markdown := tc.kind.Syntax == docformat.SyntaxMarkdown; (att.Link != "") != markdown {
					t.Errorf("link = %q", att.Link)
				}
				writeFile(t, edit.Path, "changed\n")
				if d, err := s.Diff(ctx, edit.Path); err != nil || !strings.Contains(string(d.Text), "+changed") {
					t.Errorf("Diff = %s, %v", d.Text, err)
				}
				if out := checkIn(t, s, edit.Path); len(out.Added) != 1 {
					t.Errorf("checkin = %+v", out)
				}
				if copied, err := s.GetAttachment(ctx, Input{Text: co.ID}, att.Name); err != nil || filesIn(t, filepath.Dir(copied.Path))[filepath.Base(copied.Path)] != "lib" {
					t.Errorf("GetAttachment = %+v, %v", copied, err)
				}
				if _, err := s.Move(ctx, Input{Text: "scratch:bin/sync-all"}, "scratch:lib/sync", nil); err != nil {
					t.Fatal(err)
				}
				if got := committed(t, s, st, "lib/"+co.ID+"-sync"+ext); got != "changed" {
					t.Errorf("moved file = %q", got)
				}
				h := doctorOf(t, s)
				wantCodes(t, h)
				if h.Stores[0].Kind != tc.kind.StoreKind {
					t.Errorf("health of kind %s", h.Stores[0].Kind)
				}
				if _, err := s.Delete(ctx, Input{Text: co.ID}); err != nil {
					t.Fatal(err)
				}
				if page := listAll(t, s); page.Total != 0 {
					t.Errorf("List after the delete = %+v", page)
				}
			})
		})
	}
}

// A file added with git gets an id at its first checkin, by the rules of the
// store's kind, and a file that the kind does not make a document gets none.
func TestLooseFileOfEachKind(t *testing.T) {
	t.Parallel()
	for name, kind := range map[string]Kind{"markdown": testKind, "with extension": shellKind, "with none": scriptKind} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := as(newStores(t), kind)
			s.settings.Vocabulary = kbVocabulary
			st := initStore(t, s, "scratch", "")
			ext := string(kind.Extension)
			commitDocs(t, s, st, map[string]string{"bin/loose" + ext: "x\n", "bin/pic.png": "x"})
			h := doctorOf(t, s)
			wantCodes(t, h, "UNREGISTERED", CheckOwnerlessFile)
			co := checkOut(t, s, "scratch:bin/loose")

			// A file that is misnamed is told its name by the same rules.
			wrong := filepath.Join(filepath.Dir(co.Path), "My Loose"+ext)
			if err := os.Rename(co.Path, wrong); err != nil {
				t.Fatal(err)
			}
			p, _ := refuseCheckin(t, s, st, co.Path, "INVALID_FILENAME", 2, "")
			if want := co.ID + "-my-loose" + ext; detail(p, "filename") != want {
				t.Errorf("filename = %q, want %q", detail(p, "filename"), want)
			}
			if err := os.Rename(wrong, filepath.Join(filepath.Dir(co.Path), co.ID+"-tidy"+ext)); err != nil {
				t.Fatal(err)
			}
			checkIn(t, s, filepath.Dir(co.Path))
			if got := committed(t, s, st, "bin/"+co.ID+"-tidy"+ext); got != "x" {
				t.Errorf("committed %q", got)
			}
			if got := committed(t, s, st, "bin/loose"+ext); got != gone {
				t.Errorf("the loose file is still there: %q", got)
			}
		})
	}
}

// indexed renders what the index holds of a store.
func indexed(t *testing.T, s *Stores, st Store) string {
	t.Helper()
	db, err := sql.Open("sqlite", s.layout.indexFile())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var out strings.Builder
	for _, q := range []string{
		`SELECT key || '|' || name || '|' || kind || '|' || extension || '|' || syntax || '|' || built FROM stores WHERE key = ?`,
		`SELECT path || '|' || address || '|' || id || '|' || title || '|' || modified FROM documents WHERE store = ? ORDER BY path`,
		`SELECT f.title || '|' || f.name || '|' || f.path || '|' || f.body FROM fts f JOIN documents d ON d.doc = f.rowid WHERE d.store = ? ORDER BY d.path`,
		`SELECT id || '|' || alias FROM aliases WHERE store = ? ORDER BY 1`,
		`SELECT path || '|' || name FROM attachments WHERE store = ? ORDER BY 1`,
	} {
		rows, err := db.QueryContext(t.Context(), q, st.Key)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, line)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

func TestIndexIsTheSameWhicheverToolBuildsIt(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, docs, tools := b.twoKinds(t)
		// An alias lookup covers every store, so this tool builds both.
		_, err := kb.Get(t.Context(), Input{Text: "s-1"})
		wantWrongKind(t, "get", err, idC)
		byKB := []string{indexed(t, kb, docs), indexed(t, kb, tools)}
		if !strings.Contains(byKB[1], syncFile+"|bin/sync|"+idC+"||") {
			t.Errorf("index of tools:\n%s", byKB[1])
		}
		if _, err := oi.Reindex(t.Context()); err != nil {
			t.Fatal(err)
		}
		if byOI := []string{indexed(t, oi, docs), indexed(t, oi, tools)}; !slices.Equal(byKB, byOI) {
			t.Errorf("one tool built\n%s\nand the other\n%s", byKB, byOI)
		}
	})
}

// A kind changed by a push made with git rebuilds the index whole.
func TestChangedKindReindexesTheStore(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		_, oi, _, tools := b.twoKinds(t)
		if page := listAll(t, oi); page.Total != 1 || page.Items[0].Document.Name != "sync" {
			t.Fatalf("List = %+v", page)
		}
		commitDocs(t, oi, tools, map[string]string{"config.cue": toolsConfig(shellKind), "run.sh": "x"})
		if page := listAll(t, as(oi, shellKind)); page.Total != 1 || page.Items[0].Document.Name != "run" {
			t.Errorf("List = %+v, want what the new kind makes documents of", page)
		}
	})
}

func TestStoresOfAnotherKindAreLeftOut(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, _, _, _ := b.twoKinds(t)
		if page := listAll(t, kb); page.Total != 2 || len(page.Notices) > 0 {
			t.Errorf("List = %+v", page)
		}
		if page, err := kb.List(t.Context(), ListRequest{}); err != nil || page.Total != 1 {
			t.Errorf("List = %+v, %v", page, err)
		}
		if page, err := kb.Search(t.Context(), SearchRequest{Terms: "everything"}); err != nil || page.Total != 0 {
			t.Errorf("Search = %+v, %v", page, err)
		}
		_, err := kb.Get(t.Context(), Input{Text: "bin/syn"})
		wantCode(t, err, "NOT_FOUND", 3)
	})
}

// A listing asks nothing of the host of a store that it leaves out.
func TestAListingDoesNotSyncAnotherKind(t *testing.T) {
	t.Parallel()
	kb, _, _, tools := newHostedBackend(t).twoKinds(t)
	listAll(t, kb)
	if err := kb.withStore(t.Context(), tools, func() error { return kb.writeSync(tools.repoKey, syncRecord{}) }); err != nil {
		t.Fatal(err)
	}
	if page := listAll(t, kb); len(page.Notices) > 0 {
		t.Errorf("notices = %+v", page.Notices)
	}
	if rec := lastSync(t, kb, tools); !rec.Synced.IsZero() {
		t.Error("the listing synced the store of another kind")
	}
}

func TestNamedStoreOfAnotherKindIsRefused(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		ctx := t.Context()
		lockElsewhere(t, oi, tools, idB[:9]+"3")
		before := tipOf(t, oi, tools)
		op := func(_ any, err error) error { return err }
		doc := func(text string) map[string]error {
			in := Input{Text: text}
			return map[string]error{
				"resolve":       op(kb.Resolve(ctx, in, AcceptFind)),
				"resolve exact": op(kb.Resolve(ctx, in, AcceptExact)),
				"get":           op(kb.Get(ctx, in)),
				"attachment":    op(kb.GetAttachment(ctx, in, "lib.sh")),
				"meta get":      op(kb.MetaGet(ctx, in)),
				"checkout":      op(kb.Checkout(ctx, in)),
				"meta set":      op(kb.MetaSet(ctx, in, "status", "draft")),
				"meta add":      op(kb.MetaAdd(ctx, in, "tags", "x")),
				"order":         op(kb.Order(ctx, in, Place{Rank: RankLast})),
				"order beside":  op(kb.Order(ctx, Input{Text: idA}, Place{Rank: RankAfter, Target: in})),
				"alias":         op(kb.AddAliases(ctx, in, "new-1")),
				"move":          op(kb.Move(ctx, in, "docs:x", nil)),
				"delete":        op(kb.Delete(ctx, in)),
				"lock":          op(kb.GetLock(ctx, in)),
				"release":       op(kb.ForceRelease(ctx, in)),
			}
		}
		for _, text := range []string{"tools:bin/sync", idC, "s-1"} {
			for name, err := range doc(text) {
				wantWrongKind(t, name+" of "+text, err, idC)
			}
		}
		for name, err := range doc("tools:none") {
			wantWrongKind(t, name+" of an address with no document", err, "")
		}
		for name, err := range map[string]error{
			"list":             op(kb.List(ctx, ListRequest{Filter: "tools:bin/"})),
			"list of nothing":  op(kb.List(ctx, ListRequest{Filter: "tools:none/"})),
			"search":           op(kb.Search(ctx, SearchRequest{Terms: "sync", Stores: []string{"docs", "tools"}})),
			"id prefix":        op(kb.ResolveIDPrefix(ctx, "tools:bin", idC[:5])),
			"locks":            op(kb.ListLocks(ctx, "tools")),
			"new address":      op(kb.Resolve(ctx, Input{Text: "tools:bin/sync"}, AcceptNew)),
			"create":           op(kb.Create(ctx, "tools:bin/sync")),
			"create with body": op(kb.CreateWithBody(ctx, "tools:new", []byte("x"))),
			"move to":          op(kb.Move(ctx, Input{Text: idA}, "tools:bin/sync", nil)),
		} {
			wantWrongKind(t, name, err, "")
		}
		if tipOf(t, oi, tools) != before {
			t.Error("a refused command wrote to the store")
		}
		if got, err := oi.Get(ctx, Input{Text: "s-1"}); err != nil || got.Document.ID != idC {
			t.Errorf("its own tool reads %+v, %v", got, err)
		}
	})
}

func TestLockOfAnotherKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		const orphan = "dddddddddd"
		lockElsewhere(t, oi, tools, idC)
		lockElsewhere(t, oi, tools, orphan)
		for _, id := range []string{idC, orphan} {
			state, err := kb.GetLock(t.Context(), Input{Text: id})
			wantWrongKind(t, "show", err, id)
			if state.Lock != nil {
				t.Errorf("GetLock shows %+v", state.Lock)
			}
			_, releaseErr := kb.ForceRelease(t.Context(), Input{Text: id})
			wantWrongKind(t, "release", releaseErr, id)
			if text := err.Error() + releaseErr.Error() + fmt.Sprint(fault.Payload(err).Details); strings.Contains(text, "Bob") || strings.Contains(text, "desktop") {
				t.Errorf("the holder is shown: %s", text)
			}
		}
		if got := locksOf(t, oi, tools); len(got) != 2 {
			t.Errorf("locks = %v, want both still held", got)
		}
		if got, err := oi.GetLock(t.Context(), Input{Text: orphan}); err != nil || got.Lock == nil {
			t.Errorf("its own tool finds %+v, %v", got, err)
		}
	})
}

// A script that is still being created has no address, and only its id names it.
func TestNewDocumentOfAnotherKind(t *testing.T) {
	t.Parallel()
	kb, oi, _, _ := (&backend{}).twoKinds(t)
	co, err := oi.Create(t.Context(), "tools:bin/new")
	if err != nil {
		t.Fatal(err)
	}
	_, err = kb.Get(t.Context(), Input{Text: co.ID})
	wantWrongKind(t, "get", err, co.ID)
	_, err = kb.MetaAdd(t.Context(), Input{Text: idA}, "related", co.ID)
	p := wantCode(t, err, "UNREGISTERED", 5)
	wantHolds(t, "fix", p.Fix, "oi")
	if strings.Contains(p.Fix, "kb ") {
		t.Errorf("fix = %q", p.Fix)
	}
}

func TestStoreManagementCoversEveryKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, _, _, tools := b.twoKinds(t)
		ctx := t.Context()
		all, err := kb.ListStores(ctx)
		if err != nil || len(all) != 2 || all[0].Kind != testKind.StoreKind || all[1].Kind != scriptKind.StoreKind || all[1].KindErr != nil {
			t.Errorf("ListStores = %+v, %v", all, err)
		}
		if d, err := kb.Details(ctx, "tools"); err != nil || d.Kind != scriptKind.StoreKind || d.Config == nil {
			t.Errorf("Details = %+v, %v", d, err)
		}
		if f, err := kb.ReadConfig(ctx, "tools"); err != nil || len(f.Source) == 0 {
			t.Errorf("ReadConfig = %+v, %v", f, err)
		}
		if out := syncAll(t, kb, "tools"); out[0].Err != nil {
			t.Error(out[0].Err)
		}
		if out, err := kb.Reindex(ctx, "tools"); err != nil || out[0].Err != nil {
			t.Errorf("Reindex = %+v, %v", out, err)
		}
		if st, err := kb.SetAlias(ctx, "tools", "mine"); err != nil || st.Alias != "mine" {
			t.Errorf("SetAlias = %+v, %v", st, err)
		}
		if _, err := kb.ClearAlias(ctx, "mine"); err != nil {
			t.Error(err)
		}
		co, err := kb.CheckoutConfig(ctx, "tools")
		if err != nil {
			t.Fatal(err)
		}
		if co.New || !co.Config {
			t.Errorf("checkout = %+v", co)
		}
		if info, err := os.Stat(co.Path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("config.cue has mode %v, %v", info.Mode(), err)
		}
		writeFile(t, co.Path, toolsConfig(scriptKind)+"size_cap: \"1MiB\"\n")
		if d, err := kb.Diff(ctx, co.Path); err != nil || !strings.Contains(string(d.Text), "size_cap") {
			t.Errorf("Diff = %s, %v", d.Text, err)
		}
		checkIn(t, kb, co.Path)
		if co, err = kb.CheckoutConfig(ctx, "tools"); err != nil {
			t.Fatal(err)
		}
		if _, err := kb.Discard(ctx, co.Path); err != nil {
			t.Error(err)
		}
		h := doctorOf(t, kb)
		wantCodes(t, h)
		if h.Stores[1].Kind != scriptKind.StoreKind {
			t.Errorf("health of kind %s", h.Stores[1].Kind)
		}
		if _, err := kb.Forget(ctx, "tools"); err != nil {
			t.Fatal(err)
		}
		if b.host != nil {
			for _, existing := range []bool{false, true} {
				got, err := kb.Register(ctx, tools.Repo.String(), nil)
				i := slices.IndexFunc(got.Stores, func(out RegisterOutcome) bool { return out.Name == "tools" })
				if err != nil || i < 0 || got.Stores[i].Kind != scriptKind.StoreKind || got.Stores[i].Existing != existing {
					t.Errorf("Register = %+v, %v; want tools with existing %v", got, err, existing)
				}
			}
		}
	})
}

func TestCheckoutOfAnotherKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		ctx := t.Context()
		co, own := checkOut(t, oi, idC), checkOut(t, kb, "plan")
		if co.Address.String() != "tools:bin/sync" {
			t.Errorf("address = %s", co.Address)
		}
		op := func(_ any, err error) error { return err }
		for name, err := range map[string]error{
			"diff":    op(kb.Diff(ctx, co.Path)),
			"checkin": op(kb.Checkin(ctx, co.Path)),
			"discard": op(kb.Discard(ctx, co.Path)),
			"attach":  op(kb.Attach(ctx, co.Path, writeTemp(t, "x"), "x.txt")),
		} {
			wantWrongKind(t, name, err, idC)
		}
		if got, err := kb.ListCheckouts(ctx); err != nil || len(got) != 1 || got[0].Path != own.Path {
			t.Errorf("ListCheckouts = %+v, %v", got, err)
		}
		config, err := oi.CheckoutConfig(ctx, "tools")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := kb.ListCheckouts(ctx); err != nil || len(got) != 2 || got[1].Path != config.Path || got[1].KindErr != nil {
			t.Errorf("ListCheckouts = %+v, %v", got, err)
		}
		_, err = kb.Forget(ctx, "tools")
		p := wantCode(t, err, "CHECKED_OUT", 5)
		wantHolds(t, "fix", p.Fix, "end it in oi")
		if strings.Contains(p.Fix, "kb ") {
			t.Errorf("fix = %q", p.Fix)
		}
		if _, err := oi.Discard(ctx, co.Path); err != nil {
			t.Error(err)
		}
		if got := locksOf(t, oi, tools); len(got) != 0 {
			t.Errorf("locks = %v", got)
		}
	})
}

func TestRelationsCrossKinds(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, docs, _ := b.twoKinds(t)
		ctx := t.Context()
		script := DocumentRef{ID: idC, Kind: "script"}
		script.Address, _ = docaddress.New("tools", "", "bin/sync")
		plan := DocumentRef{ID: idA, Title: "The plan", Kind: "document"}
		plan.Address, _ = docaddress.New("docs", "", "notes/plan")
		for _, target := range []string{"tools:bin/sync", idC, "s-1"} {
			write(t, kb, docs, WriteCommitted, func() (Written, error) { return kb.MetaAdd(ctx, Input{Text: idA}, "related", target) })
			f := metaField(metaGet(t, kb, "docs:notes/plan"), "related")
			if f.Value.String() != `["`+idC+`"]` || len(f.Links) != 1 || f.Links[0] != (Link{DocumentRef: script}) || f.StagedLinks != nil {
				t.Errorf("related by %s = %+v", target, f)
			}
			if m := metaGet(t, oi, idC); len(m.BackLinks) != 1 || !slices.Equal(m.BackLinks[0].Documents, []DocumentRef{plan}) || m.LinksErr != nil {
				t.Errorf("back-links = %+v, %v", m.BackLinks, m.LinksErr)
			}
			wantCodes(t, doctorOf(t, kb))
			write(t, kb, docs, WriteCommitted, func() (Written, error) { return kb.MetaRemove(ctx, Input{Text: idA}, "related", target) })
		}
		for _, target := range []string{"tools:none", "dddddddddd", "tools:bin/syn"} {
			_, err := kb.MetaAdd(ctx, Input{Text: idA}, "related", target)
			if p := wantCode(t, err, "NOT_FOUND", 3); strings.HasPrefix(target, "tools:") {
				wantHolds(t, "fix", p.Fix, "oi")
			}
		}

		// Staged values have links too, also those of a document being created.
		co, err := kb.Create(ctx, "docs:new", FieldValue{"related", "s-1"})
		if err != nil {
			t.Fatal(err)
		}
		if f := metaField(metaGet(t, kb, co.ID), "related"); len(f.StagedLinks) != 1 || f.StagedLinks[0] != (Link{DocumentRef: script}) || f.Links != nil {
			t.Errorf("related of the new document = %+v", f)
		}
		if _, err := kb.Discard(ctx, co.Path); err != nil {
			t.Fatal(err)
		}

		write(t, kb, docs, WriteCommitted, func() (Written, error) { return kb.MetaAdd(ctx, Input{Text: idA}, "related", idC) })
		out, err := oi.Delete(ctx, Input{Text: idC})
		if err != nil || !slices.Equal(out.ReferencedBy, []DocumentRef{plan}) {
			t.Errorf("Delete = %+v, %v", out, err)
		}
		if f := metaField(metaGet(t, kb, "docs:notes/plan"), "related"); len(f.Links) != 1 || f.Links[0] != (Link{DocumentRef: DocumentRef{ID: idC}}) {
			t.Errorf("related to a deleted document = %+v", f)
		}
	})
}

// A target that is gone is told from one that could not be looked up.
func TestLinksToAStoreThatCannotBeRead(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, breakIt := range map[string]func(*testing.T, *Stores, Store){
			"no kind": func(t *testing.T, s *Stores, st Store) {
				commitDocs(t, s, st, map[string]string{"config.cue": "name: \"tools\"\nfields: {}\n"})
			},
			"no repository": func(t *testing.T, s *Stores, st Store) {
				_, _ = s.Reindex(t.Context())
				hide(t, s, st)
			},
		} {
			if b.shared && name == "no repository" {
				// The two have one clone, so neither can be read without it.
				continue
			}
			kb, _, docs, tools := b.twoKinds(t)
			setRow(t, kb, docs, "related: [\"dddddddddd\", \""+idC+"\"]\n")
			breakIt(t, kb, tools)
			m := metaGet(t, kb, "docs:notes/plan")
			f := metaField(m, "related")
			if len(f.Links) != 2 {
				t.Fatalf("%s: links = %+v", name, f.Links)
			}
			if f.Links[0] != (Link{DocumentRef: DocumentRef{ID: "dddddddddd"}}) {
				t.Errorf("%s: deleted target = %+v", name, f.Links[0])
			}
			if l := f.Links[1]; l.ID != idC || l.Address != (docaddress.Address{}) || l.Err == nil {
				t.Errorf("%s: unread target = %+v", name, l)
			}
			if m.LinksErr == nil {
				t.Errorf("%s: no error names the store", name)
			}
		}
	})
}

func TestAliasAcrossKinds(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, docs, tools := b.twoKinds(t)
		ctx := t.Context()
		_, err := kb.AddAliases(ctx, Input{Text: idA}, "s-1")
		wantCode(t, err, "CONFLICT", 5)
		co := checkOut(t, oi, idC)
		write(t, oi, tools, WriteStaged, func() (Written, error) { return oi.AddAliases(ctx, Input{Text: idC}, "s-2") })
		_, err = kb.AddAliases(ctx, Input{Text: idA}, "s-2")
		p := wantCode(t, err, "CONFLICT", 5)
		wantHolds(t, "fix", p.Fix, "end it with oi")
		if strings.Contains(p.Fix, "kb ") {
			t.Errorf("fix = %q", p.Fix)
		}
		if _, err := oi.Discard(ctx, co.Path); err != nil {
			t.Fatal(err)
		}

		// A push made with git can leave both with it.
		setRow(t, kb, docs, "order: \"a0\"\naliases: [\"s-1\"]\n")
		if got, err := kb.Get(ctx, Input{Text: "s-1"}); err != nil || got.Document.ID != idA {
			t.Errorf("Get = %+v, %v; want the tool's own document", got, err)
		}
		if got, err := oi.Get(ctx, Input{Text: "s-1"}); err != nil || got.Document.ID != idC {
			t.Errorf("Get = %+v, %v; want the other tool's own document", got, err)
		}
		_, err = kb.MetaAdd(ctx, Input{Text: idB}, "related", "s-1")
		wantCode(t, err, "AMBIGUOUS", 2)

		// An alias of another kind is never read as part of a path.
		commitDocs(t, oi, tools, map[string]string{rowPath(t, idC): "aliases: [\"othe\"]\n"})
		_, err = kb.Get(ctx, Input{Text: "othe"})
		wantWrongKind(t, "an alias that is also a fragment", err, idC)
		if got, err := kb.Get(ctx, Input{Text: "oth"}); err != nil || got.Document.ID != idB {
			t.Errorf("Get = %+v, %v", got, err)
		}

		// Several documents of the other kind can hold one alias.
		commitDocs(t, oi, tools, map[string]string{"bin/dddddddddd-more": "x", rowPath(t, "dddddddddd"): "aliases: [\"othe\"]\n"})
		_, err = kb.Get(ctx, Input{Text: "othe"})
		p = wantCode(t, err, "WRONG_KIND", 2)
		if cause, ok := errors.AsType[*WrongKindError](err); !ok || len(cause.Found) != 2 {
			t.Errorf("cause = %+v", cause)
		}
		wantHolds(t, "message", p.Message, idC, "dddddddddd")
	})
}

func TestConfigCheckinKeepsTheKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, _, _, tools := b.twoKinds(t)
		ctx := t.Context()
		for state, current := range map[string]string{
			"valid": toolsConfig(scriptKind), "invalid elsewhere": toolsConfig(scriptKind) + "later: 1\n",
		} {
			commitDocs(t, kb, tools, map[string]string{"config.cue": current})
			co, err := kb.CheckoutConfig(ctx, "tools")
			if err != nil {
				t.Fatal(err)
			}
			for change, kind := range map[string]docformat.StoreKind{
				"name":      {Name: "document", Syntax: docformat.SyntaxPlain},
				"extension": {Name: "script", Extension: ".sh", Syntax: docformat.SyntaxPlain},
				"syntax":    {Name: "script", Syntax: docformat.SyntaxMarkdown},
			} {
				writeFile(t, co.Path, toolsConfig(Kind{StoreKind: kind}))
				p, _ := refuseCheckin(t, kb, tools, co.Path, "CONFIG_REJECTED", 2, "")
				wantHolds(t, state+", "+change, p.Fix, "restore the kind in the checkout", scriptKind.String(), "kb checkin")
			}
			writeFile(t, co.Path, "format: \"docstore\"\nname: \"tools\"\nfields: {}\n")
			p, _ := refuseCheckin(t, kb, tools, co.Path, "CONFIG_REJECTED", 2, "")
			wantHolds(t, "fix", p.Fix, "restore the kind")
			writeFile(t, co.Path, toolsConfig(scriptKind)+"size_cap: \"1MiB\"\n")
			checkIn(t, kb, co.Path)
		}
	})
}

// A store whose kind cannot be read serves no document, says how to mend it, and
// strands no checkout.
func TestStoreWithNoReadableKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, config := range map[string]string{
			"no kind": "name: \"tools\"\nfields: {}\n", "not CUE": "name: \"tools\n",
		} {
			kb, oi, _, tools := b.twoKinds(t)
			ctx := t.Context()
			script, own := checkOut(t, oi, idC), checkOut(t, kb, "plan")
			commitDocs(t, kb, tools, map[string]string{"config.cue": config})
			op := func(_ any, err error) error { return err }
			for what, err := range map[string]error{
				"read":           op(kb.Get(ctx, Input{Text: "tools:bin/sync"})),
				"read by id":     op(kb.Get(ctx, Input{Text: idC})),
				"list":           op(kb.List(ctx, ListRequest{Filter: "tools:"})),
				"search":         op(kb.Search(ctx, SearchRequest{Terms: "plan", Stores: []string{"tools"}})),
				"create":         op(kb.Create(ctx, "tools:x")),
				"locks":          op(kb.ListLocks(ctx, "tools")),
				"diff":           op(kb.Diff(ctx, script.Path)),
				"checkin":        op(kb.Checkin(ctx, script.Path)),
				"attach":         op(kb.Attach(ctx, script.Path, writeTemp(t, "x"), "x.txt")),
				"its own tool's": op(oi.Get(ctx, Input{Text: "tools:bin/sync"})),
			} {
				p := wantCode(t, err, "STORE_CONFIG_INVALID", 78)
				if !strings.HasPrefix(what, "its own") {
					wantHolds(t, name+", "+what, p.Fix, "run kb store config checkout tools")
				}
			}
			if got := body(t, kb, "docs:notes/plan"); got != "# The plan\n" {
				t.Errorf("a read of another store = %q", got)
			}
			got, err := kb.ListCheckouts(ctx)
			if err != nil || len(got) != 2 {
				t.Fatalf("ListCheckouts = %+v, %v", got, err)
			}
			for _, co := range got {
				if co.Path != own.Path && co.Path != script.Path || (co.Path == script.Path) != (co.KindErr != nil) || co.Missing {
					t.Errorf("checkout = %+v", co)
				}
			}
			wantCode(t, got[0].KindErr, "STORE_CONFIG_INVALID", 78)
			if all, err := kb.ListStores(ctx); err != nil || all[1].KindErr == nil || all[1].Kind != (docformat.StoreKind{}) {
				t.Errorf("ListStores = %+v, %v", all, err)
			}
			if out, err := kb.Discard(ctx, script.Path); err != nil || out.Lock != LockReleased || out.Address.String() != "tools:bin/sync" {
				t.Errorf("Discard = %+v, %v", out, err)
			}

			// Following the fix makes the store readable again, whatever the kind.
			co, err := kb.CheckoutConfig(ctx, "tools")
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, co.Path, toolsConfig(scriptKind))
			checkIn(t, kb, co.Path)
			if got := body(t, oi, "tools:bin/sync"); got != "# Sync everything\n" {
				t.Errorf("body = %q", got)
			}
			listAll(t, kb)
		}
	})
}

func TestStoreWithNoConfig(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, _, docs, _ := b.twoKinds(t)
		commitDocs(t, kb, docs, map[string]string{"config.cue": gone})
		_, err := kb.Get(t.Context(), Input{Text: "docs:notes/plan"})
		p := wantCode(t, err, "STORE_CONFIG_MISSING", 78)
		if b.host == nil {
			wantHolds(t, "fix", p.Fix, "restore the store at docs/config.cue with git in", ", the last that held it")
			return
		}
		wantHolds(t, "fix", p.Fix, "run kb store register github.com/docs/repo again")
	})
}

// A store whose kind has the tool's name and another definition is refused,
// managed, and never sent to a config checkout.
func TestStoreWithAnotherDefinitionOfTheKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		ctx := t.Context()
		script := checkOut(t, oi, idC)
		sh := as(kb, shellKind)
		op := func(_ any, err error) error { return err }
		wantMismatch := func(what string, err error) {
			t.Helper()
			p := wantCode(t, err, "KIND_MISMATCH", 78)
			wantHolds(t, what+" message", p.Message, scriptKind.String(), shellKind.String())
			wantHolds(t, what+" fix", p.Fix, "ask the user which definition is right", "upgrade this tool", "correct the kind in tools/config.cue")
			if strings.Contains(p.Fix, "config checkout") || strings.Contains(p.Fix, "kb sync tools") != (b.host != nil) {
				t.Errorf("%s: fix = %q", what, p.Fix)
			}
		}
		for what, err := range map[string]error{
			"get": op(sh.Get(ctx, Input{Text: "tools:bin/sync"})), "get by id": op(sh.Get(ctx, Input{Text: idC})),
			"list": op(sh.List(ctx, ListRequest{})), "search": op(sh.Search(ctx, SearchRequest{Terms: "x"})),
			"create": op(sh.Create(ctx, "tools:x")), "locks": op(sh.ListLocks(ctx, "tools")), "lock": op(sh.GetLock(ctx, Input{Text: idC})),
			"diff": op(sh.Diff(ctx, script.Path)), "checkin": op(sh.Checkin(ctx, script.Path)),
			"attach": op(sh.Attach(ctx, script.Path, writeTemp(t, "x"), "x.txt")),
		} {
			wantMismatch(what, err)
		}
		if got, err := sh.ListCheckouts(ctx); err != nil || len(got) != 1 {
			t.Errorf("ListCheckouts = %+v, %v", got, err)
		} else {
			wantMismatch("ListCheckouts", got[0].KindErr)
		}
		wantMismatch("doctor", mismatchOf(t, sh))
		if out, err := sh.Discard(ctx, script.Path); err != nil || out.Lock != LockReleased {
			t.Errorf("Discard = %+v, %v", out, err)
		}
		if d, err := sh.Details(ctx, "tools"); err != nil || d.Kind != scriptKind.StoreKind {
			t.Errorf("Details = %+v, %v", d, err)
		}
		if out := syncAll(t, sh, "tools"); out[0].Err != nil {
			t.Error(out[0].Err)
		}
		co, err := sh.CheckoutConfig(ctx, "tools")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, co.Path, toolsConfig(shellKind))
		refuseCheckin(t, sh, tools, co.Path, "CONFIG_REJECTED", 2, "")
		writeFile(t, co.Path, toolsConfig(scriptKind)+"size_cap: \"1MiB\"\n")
		checkIn(t, sh, co.Path)
	})
}

// A checkin refused for what the store's config says of its kind keeps the checkout
// and says so, and works once the config is mended.
func TestCheckinRefusedForTheKindKeepsTheCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, tc := range map[string]struct {
			config, code string
			exit         int
			kept         string
		}{
			"not CUE":            {"name: \"docs\n", "STORE_CONFIG_INVALID", 78, "checkout, staged row, lock"},
			"no kind":            {"name: \"docs\"\nfields: {}\n", "STORE_CONFIG_INVALID", 78, "checkout, staged row, lock"},
			"no config":          {gone, "STORE_CONFIG_MISSING", 78, "checkout, staged row, lock"},
			"another definition": {declare(docformat.StoreKind{Name: testKind.Name, Extension: ".txt", Syntax: testKind.Syntax}) + "name: \"docs\"\nfields: {}\n", "KIND_MISMATCH", 78, "checkout, staged row, lock"},
			// A usage error says nothing of what was kept.
			"another kind": {declare(scriptKind.StoreKind) + "name: \"docs\"\nfields: {}\n", "WRONG_KIND", 2, ""},
		} {
			t.Run(name, func(t *testing.T) {
				kb, _, docs, _ := b.twoKinds(t)
				co := checkOut(t, kb, "plan")
				writeFile(t, co.Path, "mine\n")
				write(t, kb, docs, WriteStaged, func() (Written, error) { return kb.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted") })
				commitDocs(t, kb, docs, map[string]string{"config.cue": tc.config})
				_, out := refuseCheckin(t, kb, docs, co.Path, tc.code, tc.exit, tc.kept)
				if out.CheckoutInfo != co.CheckoutInfo || !slices.Equal(out.StagedFields, []string{"status"}) {
					t.Errorf("CheckedIn = %+v, want the checkout %+v with its staged status", out, co.CheckoutInfo)
				}

				commitDocs(t, kb, docs, map[string]string{"config.cue": configWith("docs", docformat.PolicyExclusive, testFields)})
				if out := checkIn(t, kb, co.Path); out.Commit == "" || out.Lock != LockReleased {
					t.Errorf("Checkin = %+v", out)
				}
				if got := body(t, kb, "docs:notes/plan"); got != "mine\n" {
					t.Errorf("body = %q", got)
				}
			})
		}
	})
}

// A clone that cannot be read hides the kind too.
func TestCheckinFromADamagedCloneKeepsTheCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, _, docs, _ := b.twoKinds(t)
		co := checkOut(t, kb, "plan")
		if err := os.RemoveAll(filepath.Join(kb.layout.repoDir(docs.repoKey), "objects")); err != nil {
			t.Fatal(err)
		}
		out, err := kb.Checkin(t.Context(), co.Path)
		if p := wantCode(t, err, "STORE_UNREADABLE", 78); detail(p, "kept") != "checkout, lock" {
			t.Errorf("kept = %q", detail(p, "kept"))
		}
		if v, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(v, out) || out.CheckoutInfo != co.CheckoutInfo {
			t.Errorf("carries %+v, %v, want the checkout %+v", v, ok, co.CheckoutInfo)
		}
	})
}

// mismatchOf is the KIND_MISMATCH result of the checks, as an error.
func mismatchOf(t *testing.T, s *Stores) error {
	t.Helper()
	r := resultOf(t, doctorOf(t, s), "KIND_MISMATCH")
	if r.Level != LevelError || r.Subject != "tools" {
		t.Errorf("result = %+v", r)
	}
	return CodeKindMismatch.New(r.Problem, r.Fix)
}

// The host's kind decides a write, not the clone's older one.
func TestKindIsJudgedAtTheHostsHead(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	kb, oi, docs, tools := b.twoKinds(t)
	plan := checkOut(t, kb, "plan")
	writeFile(t, plan.Path, "mine\n")
	hostCommit(t, b, docs, map[string]string{"config.cue": strings.Replace(configWith("docs", docformat.PolicyExclusive, ""), declared, declare(scriptKind.StoreKind), 1)})
	_, err := kb.Checkin(t.Context(), plan.Path)
	wantCode(t, err, "WRONG_KIND", 2)

	// A clone that is behind does not refuse what the host now allows.
	commitDocs(t, oi, tools, map[string]string{"config.cue": "name: \"tools\"\nfields: {}\n"})
	hostCommit(t, b, tools, map[string]string{"config.cue": toolsConfig(scriptKind)})
	if _, err := oi.Create(t.Context(), "tools:new"); err != nil {
		t.Error(err)
	}
}

// A checkout made before the store's extension changed is not checked in under the
// old one.
func TestExtensionChangedUnderACheckout(t *testing.T) {
	t.Parallel()
	_, oi, _, tools := (&backend{}).twoKinds(t)
	co := checkOut(t, oi, idC)
	writeFile(t, co.Path, "mine\n")
	commitDocs(t, oi, tools, map[string]string{"config.cue": toolsConfig(shellKind)})
	p, _ := refuseCheckin(t, as(oi, shellKind), tools, co.Path, "CONFLICT", 5, "checkout, lock")
	wantInOrder(t, p.Fix, "copy out", "discard")
}

func TestNewDocumentStartsAsItsToolSays(t *testing.T) {
	t.Parallel()
	kb, oi, _, _ := (&backend{}).twoKinds(t)
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	co, err := kb.Create(t.Context(), "docs:my-new-doc")
	if err != nil || read(co.Path) != "# My new doc\n" {
		t.Errorf("Create = %q, %v", read(co.Path), err)
	}
	if co, err = oi.Create(t.Context(), "tools:my-new-doc"); err != nil || read(co.Path) != "" {
		t.Errorf("Create = %q, %v", read(co.Path), err)
	}
	_, err = oi.Checkin(t.Context(), co.Path)
	wantCode(t, err, "DOCUMENT_EMPTY", 2)
	if _, err := kb.CreateWithBody(t.Context(), "docs:given", []byte("given\n")); err != nil {
		t.Fatal(err)
	}
	if got := body(t, kb, "docs:given"); got != "given\n" {
		t.Errorf("body = %q", got)
	}
}

func TestExecutableCopies(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		mode := func(path string) os.FileMode {
			t.Helper()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			return info.Mode().Perm()
		}
		if co := checkOut(t, kb, "plan"); mode(co.Path) != 0o600 {
			t.Errorf("a document's copy has mode %v", mode(co.Path))
		}
		co := checkOut(t, oi, idC)
		if mode(co.Path) != 0o700 {
			t.Errorf("the copy has mode %v", mode(co.Path))
		}
		if err := os.WriteFile(co.Path, []byte("# Sync everything\nmine\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		commitDocs(t, oi, tools, map[string]string{syncFile: "theirs\n# Sync everything\n"})
		_, err := oi.Checkin(t.Context(), co.Path)
		if err == nil {
			t.Fatal("the checkin did not rebase")
		}
		if mode(co.Path) != 0o700 {
			t.Errorf("after a rebase the copy has mode %v", mode(co.Path))
		}
		if err := os.WriteFile(co.Path, []byte("done\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		checkIn(t, oi, co.Path)
		if got := gittest.Run(t, hostDir(t, oi, tools), "ls-tree", "HEAD", "tools/"+syncFile); !strings.HasPrefix(got, "100644 ") {
			t.Errorf("committed as %s", got)
		}
	})
}

func TestToolMustDefineItsKind(t *testing.T) {
	t.Parallel()
	for name, kind := range map[string]docformat.StoreKind{
		"none": {}, "no name": {Extension: ".md", Syntax: docformat.SyntaxMarkdown}, "no syntax": {Name: "document"},
		"bad extension": {Name: "document", Extension: "md", Syntax: docformat.SyntaxMarkdown},
	} {
		if _, err := New(Options{Layout: testLayout(t), Kind: Kind{StoreKind: kind}}); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
}
