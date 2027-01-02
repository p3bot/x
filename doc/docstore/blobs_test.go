package docstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// gitRuns counts git runs by command.
type gitRuns struct {
	mu   sync.Mutex
	runs map[string]int
}

func (g *gitRuns) trace(e githost.Event) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.runs == nil {
		g.runs = map[string]int{}
	}
	g.runs[e.Name]++
}

// take returns the runs since the last call of it.
func (g *gitRuns) take() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	runs := g.runs
	g.runs = nil
	return runs
}

// hostedStore is a hosted store of files, whose clone holds its first config.cue
// alone.
func hostedStore(t *testing.T, files map[string]string) (*backend, *Stores, Store) {
	t.Helper()
	b := newHostedBackend(t)
	s := b.stores(t)
	s.settings.Vocabulary = kbVocabulary
	st := b.init(t, s, "team", "")
	b.commit(t, s, st, files)
	return b, s, st
}

func planWithAttachments(t *testing.T) map[string]string {
	return map[string]string{
		planFile: "plan\n", rowPath(t, idA): "order: \"a0\"\n",
		"notes/" + idA + "-att-a.txt": "1", "notes/" + idA + "-att-b.txt": "22", "notes/" + idA + "-att-c.txt": "333",
		"notes/" + idA + "-att-d.txt": "22",
	}
}

// listAll lists every document, with no entry for their directories.
func listAll(t *testing.T, s *Stores) Page[Entry] {
	t.Helper()
	page, err := s.List(t.Context(), ListRequest{Tree: true})
	if err != nil {
		t.Fatal(err)
	}
	page.Items = slices.DeleteFunc(page.Items, func(e Entry) bool { return e.Kind != EntryDocument })
	page.Total = len(page.Items)
	return page
}

func TestLacking(t *testing.T) {
	t.Parallel()
	b, s, st := hostedStore(t, map[string]string{"a.md": "same", "b.md": "same", "c.md": "c", "empty.md": ""})
	git := &gitRuns{}
	s = b.open(t, s.layout, s.settings, git.trace)
	r := s.repo(st)
	tr, err := r.tree(t.Context(), st.at(headOf(t, s, st)))
	if err != nil {
		t.Fatal(err)
	}
	files := slices.Collect(maps.Values(tr))
	git.take()
	missing := func(files []treeFile) (paths []string) {
		t.Helper()
		got, err := r.lacking(t.Context(), files)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range got {
			paths = append(paths, f.path)
		}
		return paths
	}
	if got := missing(files); !slices.Equal(got, []string{"a.md", "c.md", "empty.md"}) {
		t.Errorf("lacking %v, want each missing blob once", got)
	}
	if runs := git.take(); !maps.Equal(runs, map[string]int{"git rev-list": 1}) {
		t.Errorf("git runs = %v, want one that fetches nothing", runs)
	}
	err = s.fetching(t.Context(), nil, func() (lack, error) {
		return s.lacking(t.Context(), st, func() ([]treeFile, error) { return files, nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	if runs := git.take(); !maps.Equal(runs, map[string]int{"git rev-list": 2, "git fetch": 1}) {
		t.Errorf("git runs = %v, want one fetch and a second look", runs)
	}
	if got := missing(files); got != nil {
		t.Errorf("lacking %v after the fetch", got)
	}
	git.take()
	if got := missing(nil); got != nil || git.take() != nil {
		t.Errorf("no files lack %v, or ran git", got)
	}
}

func TestLocalReadsLookForNoMissingBlob(t *testing.T) {
	t.Parallel()
	s, st := metaStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{"notes/" + idA + "-att-x.png": "x"})
	body(t, s, idA)
	git := &gitRuns{}
	s = openTraced(t, s.layout, s.settings, git.trace)
	ctx := t.Context()
	for name, tc := range map[string]struct {
		read func() error
		want map[string]int
	}{
		"get":        {func() error { _, err := s.Get(ctx, Input{Text: idA}); return err }, map[string]int{"git rev-parse": 1, "git cat-file": 1}},
		"attachment": {func() error { _, err := s.GetAttachment(ctx, Input{Text: idA}, "x.png"); return err }, map[string]int{"git rev-parse": 1, "git cat-file": 1}},
		"config":     {func() error { _, err := s.ReadConfig(ctx, "scratch"); return err }, map[string]int{"git rev-parse": 1, "git ls-tree": 1, "git cat-file": 1}},
	} {
		git.take()
		if err := tc.read(); err != nil {
			t.Fatal(err)
		}
		if got := git.take(); !maps.Equal(got, tc.want) {
			t.Errorf("%s ran %v, want %v", name, got, tc.want)
		}
	}
}

func TestFirstIndexBuildFetchesOnce(t *testing.T) {
	t.Parallel()
	files := map[string]string{"notes/aaaaaaaa22-att-x.png": "never read by the index"}
	var indexed []string
	for i := range 40 {
		id := fmt.Sprintf("aaaaaaaa%c%c", 'a'+i/8, '2'+i%8)
		doc := "notes/" + id + "-doc.md"
		files[doc], files[rowPath(t, id)] = "# Document "+id, "order: \"a0\"\nsummary: \""+id+"\"\n"
		indexed = append(indexed, doc, rowPath(t, id))
	}
	b, s, st := hostedStore(t, files)
	git := &gitRuns{}
	s = b.open(t, s.layout, s.settings, git.trace)
	fetches := recordFetches(s, nil)
	if page := listAll(t, s); page.Total != 40 {
		t.Errorf("listed %d documents, want 40", page.Total)
	}
	fetches.want(t, "the first build", b.blobs(t, s, st, indexed...))
	if n := git.take()["git fetch"]; n != 1 {
		t.Errorf("the first build ran %d git fetches", n)
	}
	for range 2 {
		if page, err := s.Search(t.Context(), SearchRequest{Terms: "document"}); err != nil || page.Total != 40 {
			t.Errorf("Search = %+v, %v", page, err)
		}
		if _, err := s.Reindex(t.Context()); err != nil {
			t.Error(err)
		}
	}
	fetches.want(t, "a later read")
	if n := git.take()["git fetch"]; n != 0 {
		t.Errorf("a later read ran %d git fetches", n)
	}
}

func TestIndexUpdateFetchesWhatChanged(t *testing.T) {
	t.Parallel()
	b, s, st := hostedStore(t, planWithAttachments(t))
	listAll(t, s)
	fetches := recordFetches(s, nil)

	b.commit(t, s, st, map[string]string{planFile: "second\n"})
	superseded := b.blobs(t, s, st, planFile)
	b.commit(t, s, st, map[string]string{planFile: "third\n", "notes/" + idA + "-att-a.txt": "changed"})
	if got := body(t, s, idA); got != "third\n" {
		t.Errorf("body = %q", got)
	}
	fetches.want(t, "a changed document", b.blobs(t, s, st, planFile))
	left, err := s.repo(st).lacking(t.Context(), []treeFile{{path: planFile, blob: superseded[0]}})
	if err != nil || len(left) != 1 {
		t.Errorf("the clone holds the superseded version: %v, %v", left, err)
	}

	config := declared + "name: \"team\"\nfields: {}\n// edited\n"
	b.commit(t, s, st, map[string]string{planFile: "fourth\n", docformat.ConfigFile: config})
	listAll(t, s)
	fetches.want(t, "a changed document and config", b.blobs(t, s, st, planFile, docformat.ConfigFile))
	b.host.repo("team").Close()
	if src, err := s.ReadConfig(t.Context(), "team"); err != nil || string(src.Source) != config {
		t.Errorf("ReadConfig with the host down = %q, %v", src.Source, err)
	}
	if got := body(t, s, idA); got != "fourth\n" {
		t.Errorf("body with the host down = %q", got)
	}
}

func TestGetAttachmentFetchesItAlone(t *testing.T) {
	t.Parallel()
	b, s, st := hostedStore(t, planWithAttachments(t))
	listAll(t, s)
	fetches := recordFetches(s, nil)
	get := func() {
		t.Helper()
		got, err := s.GetAttachment(t.Context(), Input{Text: idA}, "b.txt")
		if err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(got.Path); err != nil || string(data) != "22" {
			t.Errorf("attachment = %q, %v", data, err)
		}
	}
	get()
	fetches.want(t, "an attachment", b.blobs(t, s, st, "notes/"+idA+"-att-b.txt"))
	get()
	_, err := s.GetAttachment(t.Context(), Input{Text: idA}, "none.txt")
	wantCode(t, err, "NOT_FOUND", 3)
	fetches.want(t, "an attachment held, and one that is not there")
}

func TestMetaGetFetchesAttachmentsOnce(t *testing.T) {
	t.Parallel()
	b, s, st := hostedStore(t, planWithAttachments(t))
	listAll(t, s)
	fetches := recordFetches(s, nil)
	for range 2 {
		want := []string{"a.txt 1 text/plain", "b.txt 2 text/plain", "c.txt 3 text/plain", "d.txt 2 text/plain"}
		if m := metaGet(t, s, idA); !slices.Equal(attachmentLines(m.Attachments), want) || m.LinksErr != nil {
			t.Errorf("metadata = %+v", m)
		}
	}
	att := "notes/" + idA + "-att-"
	fetches.want(t, "two metadata reads", b.blobs(t, s, st, att+"a.txt", att+"b.txt", att+"c.txt"))
}

func TestConfigReadsFetchTheConfig(t *testing.T) {
	t.Parallel()
	for name, read := range map[string]func(*Stores) error{
		"ReadConfig": func(s *Stores) error { _, err := s.ReadConfig(t.Context(), "team"); return err },
		"Details": func(s *Stores) error {
			d, err := s.Details(t.Context(), "team")
			return errors.Join(err, d.ConfigErr)
		},
	} {
		b, s, st := hostedStore(t, map[string]string{"a.md": "a", docformat.ConfigFile: declared + "name: \"team\"\nfields: {}\n// edited\n"})
		fetches := recordFetches(s, nil)
		for range 2 {
			if err := read(s); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		fetches.want(t, name, b.blobs(t, s, st, docformat.ConfigFile))
	}
}

func TestEachStoreIsFetchedOnce(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	var want [][]string
	for _, name := range []string{"one", "two"} {
		st := b.init(t, s, name, "")
		b.commit(t, s, st, map[string]string{idA + "-x.md": "word of " + name, idB + "-y.md": "word too of " + name})
		want = append(want, b.blobs(t, s, st, idA+"-x.md", idB+"-y.md"))
	}
	fetches := recordFetches(s, nil)
	if page, err := s.Search(t.Context(), SearchRequest{Terms: "word"}); err != nil || page.Total != 4 {
		t.Errorf("Search = %+v, %v", page, err)
	}
	fetches.want(t, "a search of two stores", want...)
}

func TestHeadWithoutAStore(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "team", "")
		b.commit(t, s, st, map[string]string{planFile: "plan\n"})
		if b.shared {
			// A read by id covers the neighbour, whose content is not what is judged.
			if _, err := s.Reindex(t.Context(), neighbour("team")); err != nil {
				t.Fatal(err)
			}
		}
		indexFirst := func(t *testing.T, first bool) {
			if first {
				listAll(t, s)
			}
			fetches := recordFetches(s, nil)
			b.commit(t, s, st, map[string]string{planFile: gone, docformat.ConfigFile: gone})
			_, err := s.List(t.Context(), ListRequest{})
			wantCode(t, err, "STORE_CONFIG_MISSING", 78)
			_, err = s.Get(t.Context(), Input{Text: idA})
			wantCode(t, err, "STORE_CONFIG_MISSING", 78)
			_, err = s.ReadConfig(t.Context(), "team")
			wantCode(t, err, "STORE_CONFIG_MISSING", 78)
			fetches.want(t, "a head with no store")
		}
		indexFirst(t, false)
		b.commit(t, s, st, map[string]string{planFile: "plan\n", docformat.ConfigFile: teamConfig})
		indexFirst(t, true)
	})
}

// reads is a read of each kind that fetches, of the store of planWithAttachments.
func reads(ctx context.Context, s *Stores) map[string]struct {
	file string
	read func() error
} {
	doc := Input{Text: idA}
	return map[string]struct {
		file string
		read func() error
	}{
		"list":       {planFile, func() error { _, err := s.List(ctx, ListRequest{}); return err }},
		"attachment": {"notes/" + idA + "-att-a.txt", func() error { _, err := s.GetAttachment(ctx, doc, "a.txt"); return err }},
		"metadata":   {"notes/" + idA + "-att-a.txt", func() error { _, err := s.MetaGet(ctx, doc); return err }},
		"config":     {docformat.ConfigFile, func() error { _, err := s.ReadConfig(ctx, "team"); return err }},
	}
}

func TestBlobThatTheHostDoesNotHold(t *testing.T) {
	t.Parallel()
	for name := range reads(t.Context(), nil) {
		t.Run(name, func(t *testing.T) {
			b, s, st := hostedStore(t, planWithAttachments(t))
			listAll(t, s)
			op := reads(t.Context(), s)[name]
			content := "lost\n"
			if op.file == docformat.ConfigFile {
				content = teamConfig + "// lost\n"
			}
			b.commit(t, s, st, map[string]string{op.file: content})
			if op.file != planFile && op.file != docformat.ConfigFile {
				listAll(t, s)
			}
			id := b.blobs(t, s, st, op.file)[0]
			loseObject(t, b.repoDir(s, st), id)
			p := wantCode(t, op.read(), "STORE_UNREADABLE", 78)
			wantHolds(t, "message", p.Message, "store team", id, "team/"+op.file)
			wantHolds(t, "fix", p.Fix, "rewritten", "run kb sync team", "run kb store reclone team",
				"ask the user to restore team/"+op.file, "then run the command again", "what they restore differs")
			if strings.Index(p.Fix, "kb sync") > strings.Index(p.Fix, "kb store reclone") {
				t.Errorf("fix = %q, want the sync before a new clone", p.Fix)
			}

			// The fix works.
			gittest.RunInput(t, b.repoDir(s, st), content, "hash-object", "-w", "--stdin")
			if err := op.read(); err != nil {
				t.Error(err)
			}
		})
	}
}

func packs(t *testing.T, dir string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestDamagedCloneKeepsItsFix(t *testing.T) {
	t.Parallel()
	for name, contentOnly := range map[string]bool{"every pack": false, "the packs of blobs": true} {
		t.Run(name, func(t *testing.T) {
			b, s, st := hostedStore(t, planWithAttachments(t))
			b.commit(t, s, st, map[string]string{docformat.ConfigFile: teamConfig + "// edited\n"})
			dir := s.layout.repoDir(st.repoKey)
			history := packs(t, dir)
			metaGet(t, s, idA)
			fetches := recordFetches(s, nil)
			damaged := packs(t, dir)
			if contentOnly {
				damaged = slices.DeleteFunc(damaged, func(p string) bool { return slices.Contains(history, p) })
			}
			if len(damaged) == 0 {
				t.Fatal("there is no pack to damage")
			}
			for _, pack := range damaged {
				content, err := os.ReadFile(pack)
				if err != nil {
					t.Fatal(err)
				}
				// Past the header, so that git opens the pack.
				for i := 12; i < len(content)-20; i++ {
					content[i] ^= 0xff
				}
				if err := errors.Join(os.Chmod(pack, 0o600), os.WriteFile(pack, content, 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			ctx, doc := t.Context(), Input{Text: idA}
			for name, read := range map[string]func() error{
				"get":        func() error { _, err := s.Get(ctx, doc); return err },
				"attachment": func() error { _, err := s.GetAttachment(ctx, doc, "a.txt"); return err },
				"metadata":   func() error { _, err := s.MetaGet(ctx, doc); return err },
				"config":     func() error { _, err := s.ReadConfig(ctx, "team"); return err },
				"reindex": func() error {
					outcomes, err := s.Reindex(ctx)
					if err != nil || len(outcomes) != 1 {
						t.Fatalf("Reindex = %+v, %v", outcomes, err)
					}
					return outcomes[0].Err
				},
			} {
				p := wantCode(t, read(), "STORE_UNREADABLE", 78)
				if !strings.Contains(p.Fix, "run kb store reclone team") || strings.Contains(p.Fix, "forget") {
					t.Errorf("%s: fix = %q", name, p.Fix)
				}
			}
			fetches.want(t, "a damaged clone")
		})
	}
}

// The index and the clones are in different directories, so one can be restored or
// cleaned without the other.
func TestBlobsLostFromACloneAfterIndexing(t *testing.T) {
	t.Parallel()
	config := configWith("team", docformat.PolicyExclusive, testFields)
	files := planWithAttachments(t)
	files[docformat.ConfigFile] = config
	files[idB+"-links.md"], files[rowPath(t, idB)] = "links\n", "related: [\""+idA+"\"]\n"
	att := "notes/" + idA + "-att-"
	for name, tc := range map[string]struct {
		read func(*Stores) error
		want []string
	}{
		"get":        {func(s *Stores) error { _, err := s.Get(t.Context(), Input{Text: idA}); return err }, []string{planFile}},
		"attachment": {func(s *Stores) error { _, err := s.GetAttachment(t.Context(), Input{Text: idA}, "a.txt"); return err }, []string{att + "a.txt"}},
		"metadata": {func(s *Stores) error { _, err := s.MetaGet(t.Context(), Input{Text: idA}); return err },
			[]string{docformat.ConfigFile, rowPath(t, idA), att + "a.txt", att + "b.txt", att + "c.txt"}},
		"back-links": {func(s *Stores) error {
			links, err := s.links(t.Context(), nil, idA, nil)
			if len(links.back) != 1 || links.back[0].Field != "related" {
				t.Errorf("back-links = %+v", links)
			}
			return err
		}, []string{docformat.ConfigFile}},
		"list": {func(s *Stores) error { _, err := s.List(t.Context(), ListRequest{}); return err }, nil},
		"reindex": {func(s *Stores) error {
			outcomes, err := s.Reindex(t.Context())
			return errors.Join(err, outcomes[0].Err)
		}, []string{docformat.ConfigFile, planFile, rowPath(t, idA), idB + "-links.md", rowPath(t, idB)}},
	} {
		t.Run(name, func(t *testing.T) {
			b, s, st := hostedStore(t, files)
			dir := s.layout.repoDir(st.repoKey)
			history := packs(t, dir)
			metaGet(t, s, idA)
			for _, pack := range packs(t, dir) {
				if slices.Contains(history, pack) {
					continue
				}
				for _, ext := range []string{".pack", ".idx", ".rev", ".promisor"} {
					if err := os.RemoveAll(strings.TrimSuffix(pack, ".pack") + ext); err != nil {
						t.Fatal(err)
					}
				}
			}
			fetches := recordFetches(s, nil)
			if err := tc.read(s); err != nil {
				t.Error(err)
			}
			var want [][]string
			if tc.want != nil {
				want = [][]string{b.blobs(t, s, st, tc.want...)}
			}
			fetches.want(t, name, want...)
		})
	}
}

func TestReadOfAnIndexedHeadLooksAtNoOtherFile(t *testing.T) {
	t.Parallel()
	b, s, _ := hostedStore(t, planWithAttachments(t))
	listAll(t, s)
	git := &gitRuns{}
	s = b.open(t, s.layout, s.settings, git.trace)
	listAll(t, s)
	if runs := git.take(); !maps.Equal(runs, map[string]int{"git rev-parse": 1}) {
		t.Errorf("a list ran %v, want the head read alone", runs)
	}
}

// A hosted document gets its id from a checkin, as a local one does, so the fix
// names the checkout unless the policy refuses one.
func TestRelationToAHostedDocumentWithNoID(t *testing.T) {
	t.Parallel()
	for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyReadonly} {
		s, _ := metaStore(t, docformat.PolicyExclusive)
		b := newHostedBackend(t)
		s = b.open(t, s.layout, s.settings, nil)
		b.commit(t, s, b.init(t, s, "team", ""), map[string]string{"loose.md": "loose", docformat.ConfigFile: configWith("team", policy, "")})
		ctx, doc, loose := t.Context(), Input{Text: idA}, Input{Text: "team:loose"}
		for name, op := range map[string]func() error{
			"add":    func() error { _, err := s.MetaAdd(ctx, doc, "related", loose.Text); return err },
			"remove": func() error { _, err := s.MetaRemove(ctx, doc, "related", loose.Text); return err },
			"create": func() error {
				_, err := s.Create(ctx, "scratch:new", FieldValue{"related", loose.Text})
				return err
			},
			"order": func() error { _, err := s.Order(ctx, doc, Place{Rank: RankAfter, Target: loose}); return err },
		} {
			p := wantCode(t, op(), "UNREGISTERED", 5)
			if policy == docformat.PolicyReadonly {
				wantHolds(t, name+" fix", p.Fix, "change the policy")
			} else {
				wantHolds(t, name+" fix", p.Fix, "run kb checkout team:loose", "which gives it an id")
			}
			if strings.Contains(p.Fix, "upgrade") {
				t.Errorf("%s under %s: fix = %q", name, policy, p.Fix)
			}
		}
	}
}

func TestRelationToAHostedDocument(t *testing.T) {
	t.Parallel()
	s, st := metaStore(t, docformat.PolicyExclusive)
	b := newHostedBackend(t)
	s = b.open(t, s.layout, s.settings, nil)
	b.commit(t, s, b.init(t, s, "team", ""), map[string]string{idC + "-far.md": "far", rowPath(t, idC): "aliases: [\"far-1\"]\n"})
	for _, target := range []string{"team:far", "far-1", idC} {
		write(t, s, st, WriteCommitted, func() (Written, error) { return s.MetaAdd(t.Context(), Input{Text: idA}, "related", target) })
		if got := fields(t, s, st, idA)["related"]; got != `["`+idC+`"]` {
			t.Errorf("related to %s = %s", target, got)
		}
		write(t, s, st, WriteCommitted, func() (Written, error) { return s.MetaRemove(t.Context(), Input{Text: idA}, "related", target) })
	}
}

func TestFailedFetchKeepsTheHostsCode(t *testing.T) {
	t.Parallel()
	for code, tc := range map[string]struct {
		exit   int
		fix    string
		change func(*backend, *Stores)
	}{
		"NOT_FOUND":       {3, "check the address github.com/team/repo", func(b *backend, _ *Stores) { b.host.repo("team").Hide() }},
		"UNAUTHENTICATED": {4, "GITHUB_TOKEN", func(_ *backend, s *Stores) { s.gitHub.Env = githost.Env{} }},
	} {
		b, s, _ := hostedStore(t, planWithAttachments(t))
		tc.change(b, s)
		for name, read := range map[string]func() error{
			"list": func() error { _, err := s.List(t.Context(), ListRequest{}); return err },
			"reindex": func() error {
				outcomes, err := s.Reindex(t.Context())
				if err != nil || len(outcomes) != 1 {
					t.Fatalf("Reindex = %+v, %v", outcomes, err)
				}
				return outcomes[0].Err
			},
		} {
			if p := wantCode(t, read(), code, tc.exit); !strings.Contains(p.Fix, tc.fix) || !strings.Contains(p.Message, "store team") {
				t.Errorf("%s: payload = %+v", name, p)
			}
		}
	}
}

// After a fetch that failed, the missing blobs are not looked up.
func TestFailedFetchIsTheLastGitRun(t *testing.T) {
	t.Parallel()
	b, s, _ := hostedStore(t, planWithAttachments(t))
	git := &gitRuns{}
	s = b.open(t, s.layout, s.settings, git.trace)
	failed := errors.New("unreachable")
	s.hook(hooks{fetch: func([]string, func() error) error { git.take(); return failed }})
	if _, err := s.List(t.Context(), ListRequest{}); err == nil {
		t.Error("the list succeeded")
	}
	if runs := git.take(); runs != nil {
		t.Errorf("git ran after the failure: %v", runs)
	}
}

// A fetch that says it succeeded and brings nothing is not run for ever.
func TestFetchThatBringsNothing(t *testing.T) {
	t.Parallel()
	_, s, _ := hostedStore(t, planWithAttachments(t))
	fetches := 0
	s.hook(hooks{fetch: func([]string, func() error) error { fetches++; return nil }})
	_, err := s.List(t.Context(), ListRequest{})
	wantCode(t, err, "STORE_UNREADABLE", 78)
	if fetches != 1 {
		t.Errorf("%d fetches, want 1", fetches)
	}
}

func TestNoLockIsHeldDuringAFetch(t *testing.T) {
	t.Parallel()
	for name := range reads(t.Context(), nil) {
		t.Run(name, func(t *testing.T) {
			b, s, st := hostedStore(t, planWithAttachments(t))
			if name == "config" {
				b.commit(t, s, st, map[string]string{docformat.ConfigFile: teamConfig + "// edited\n"})
			} else if name != "list" {
				listAll(t, s)
			}
			other := b.open(t, s.layout, s.settings, nil)
			held := 0
			recordFetches(s, func() {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				if err := other.withStore(ctx, st, func() error { held++; return nil }); err != nil {
					t.Errorf("the repository's lock during the fetch: %v", err)
				}
				if _, err := other.SetAlias(ctx, "team", "t"); err != nil {
					t.Errorf("the Layout lock during the fetch: %v", err)
				}
			})
			if err := reads(t.Context(), s)[name].read(); err != nil {
				t.Error(err)
			}
			if held != 1 {
				t.Errorf("the lock was taken during %d fetches, want 1", held)
			}
		})
	}
}

// What a read found before its fetch may be gone from the head after it.
func TestHeadThatMovesDuringAFetch(t *testing.T) {
	t.Parallel()
	for name, read := range map[string]func(*testing.T, *Stores) Resolution{
		"attachment": func(t *testing.T, s *Stores) Resolution {
			got, err := s.GetAttachment(t.Context(), Input{Text: idA}, "a.txt")
			if err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(got.Path); err != nil || string(data) != "moved" || got.Commit != headOf(t, s, got.Store) {
				t.Errorf("attachment = %q at %s, %v", data, got.Commit, err)
			}
			return got.Resolution
		},
		"metadata": func(t *testing.T, s *Stores) Resolution {
			m := metaGet(t, s, idA)
			if len(m.Attachments) != 1 || *m.Attachments[0].Size != 5 || m.Commit != headOf(t, s, m.Store) || metaField(m, "order").Value.String() != `"a5"` {
				t.Errorf("metadata = %+v", m)
			}
			return m.Resolution
		},
		"index": func(t *testing.T, s *Stores) Resolution {
			page := listAll(t, s)
			if page.Total != 1 {
				t.Fatalf("List = %+v", page)
			}
			return Resolution{Address: page.Items[0].Address}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, s, st := hostedStore(t, planWithAttachments(t))
			if name != "index" {
				listAll(t, s)
			}
			moved := false
			recordFetches(s, func() {
				if moved {
					return
				}
				moved = true
				files := map[string]string{
					"live/" + idA + "-renamed.md": "moved plan\n", "live/" + idA + "-att-a.txt": "moved", rowPath(t, idA): "order: \"a5\"\n",
				}
				for p := range planWithAttachments(t) {
					if strings.HasPrefix(p, "notes/") {
						files[p] = gone
					}
				}
				b.commit(t, s, st, files)
			})
			if got := read(t, s).Address.String(); got != "team:live/renamed" || !moved {
				t.Errorf("read %s, want the document where the new head has it", got)
			}
		})
	}
}

func TestStoreForgottenDuringAFetch(t *testing.T) {
	t.Parallel()
	for name, fails := range map[string]bool{"the fetch fails": true, "the fetch ends well": false} {
		t.Run(name, func(t *testing.T) {
			b, s, _ := hostedStore(t, planWithAttachments(t))
			other := b.open(t, s.layout, s.settings, nil)
			s.hook(hooks{fetch: func([]string, func() error) error {
				if _, err := other.Forget(t.Context(), "team"); err != nil {
					t.Error(err)
				}
				if fails {
					return errors.New("no such directory")
				}
				return nil
			}})
			_, err := s.List(t.Context(), ListRequest{})
			if p := wantCode(t, err, "NOT_FOUND", 3); !strings.Contains(p.Message, "forgotten") {
				t.Errorf("message = %q", p.Message)
			}
		})
	}
}

func TestCancelledFetch(t *testing.T) {
	t.Parallel()
	_, s, _ := hostedStore(t, planWithAttachments(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	recordFetches(s, cancel)
	if _, err := s.List(ctx, ListRequest{}); !errors.Is(err, context.Canceled) || fault.Payload(err).Code == "STORE_UNREADABLE" {
		t.Errorf("List = %v, want the cancellation", err)
	}
}

func TestBackendThatCannotBeFetchedFrom(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := Store{Key: "team-" + idA, Name: "team", AddressName: "team", Backend: BackendGitLab, Repo: Repo{Host: "gitlab.com", Owner: "o", Name: "r"}}
	err := s.fetch(t.Context(), lack{st: st, files: []treeFile{{path: "a.md", blob: strings.Repeat("1", 40)}}})
	if p := wantCode(t, err, "INVALID_ARGUMENT", 2); !strings.Contains(p.Message, "gitlab") {
		t.Errorf("message = %q", p.Message)
	}
}
