package docstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
)

// linkedStores is the store of metaStore, and the stores near and far, each with
// a document that relates to idA.
func linkedStores(t *testing.T) (s *Stores, st, far Store) {
	t.Helper()
	s, st = metaStore(t, docformat.PolicyExclusive)
	for name, id := range map[string]string{"near": idC, "far": "ddddddddd2"} {
		other := initStore(t, s, name, "")
		commitDocs(t, s, other, map[string]string{
			"config.cue":     configWith(name, docformat.PolicyExclusive, testFields),
			id + "-links.md": "links\n", rowPath(t, id): "related: [\"" + idA + "\"]\n",
		})
		if name == "far" {
			far = other
		}
	}
	return s, st, far
}

func addresses(refs []DocumentRef) string {
	var out []string
	for _, r := range refs {
		out = append(out, r.Address.String())
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// hide takes a store's repository away, until the returned function or the
// test's end.
func hide(t *testing.T, s *Stores, st Store) (restore func()) {
	t.Helper()
	dir := s.layout.repoDir(st.repoKey)
	// Out of the stores directory, where Doctor would report it.
	aside := filepath.Join(s.layout.Data, st.Key+".gone")
	if err := os.Rename(dir, aside); err != nil {
		t.Fatal(err)
	}
	restore = func() { _ = os.Rename(aside, dir) }
	t.Cleanup(restore)
	return restore
}

func wantUnread(t *testing.T, err error, store string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "store "+store) {
		t.Errorf("BackLinksErr = %v, want store %s", err, store)
	}
}

func TestMetaGetBesideABrokenStore(t *testing.T) {
	t.Parallel()
	s, _, far := linkedStores(t)
	read := func(want string) Metadata {
		t.Helper()
		m := metaGet(t, s, "scratch:notes/plan")
		if len(m.BackLinks) != 1 || m.BackLinks[0].Field != "related" || addresses(m.BackLinks[0].Documents) != want {
			t.Errorf("back-links = %+v, want %s", m.BackLinks, want)
		}
		if got := metaField(m, "status").Value.String(); got != `"draft"` {
			t.Errorf("status = %s", got)
		}
		return m
	}
	if m := read("far:links near:links"); m.LinksErr != nil {
		t.Errorf("BackLinksErr = %v", m.LinksErr)
	}
	restore := hide(t, s, far)
	wantUnread(t, read("near:links").LinksErr, "far")
	restore()
	if m := read("far:links near:links"); m.LinksErr != nil {
		t.Errorf("BackLinksErr = %v", m.LinksErr)
	}
}

func TestDeleteBesideABrokenStore(t *testing.T) {
	t.Parallel()
	s, _, far := linkedStores(t)
	hide(t, s, far)
	out, err := s.Delete(t.Context(), Input{Text: "scratch:notes/plan"})
	if err != nil || out.Outcome != WriteCommitted || addresses(out.ReferencedBy) != "near:links" {
		t.Errorf("delete = %+v, %v", out, err)
	}
	wantUnread(t, out.BackLinksErr, "far")
}

func TestDeleteThatItsOwnIndexCannotFollow(t *testing.T) {
	t.Parallel()
	s, st, _ := linkedStores(t)
	restore := func() {}
	s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		id, usage, err := call()
		if movesBranch(tx) {
			restore = hide(t, s, st)
		}
		return id, usage, err
	}})
	out, err := s.Delete(t.Context(), Input{Text: "scratch:notes/plan"})
	if err == nil || !strings.Contains(err.Error(), "not cleanly") || addresses(out.ReferencedBy) != "far:links near:links" {
		t.Errorf("delete = %+v, %v", out, err)
	}
	wantUnread(t, out.BackLinksErr, "scratch")
	restore()
	if out.Commit != headOf(t, s, st) {
		t.Errorf("commit = %q", out.Commit)
	}
}

func TestBackLinksBesideAHostedStore(t *testing.T) {
	t.Parallel()
	s, _, _ := linkedStores(t)
	b := newHostedBackend(t)
	s = b.open(t, s.layout, s.settings, nil)
	team := b.init(t, s, "team", "")
	const id = "eeeeeeeee2"
	b.commit(t, s, team, map[string]string{
		"config.cue":     configWith("team", docformat.PolicyExclusive, testFields),
		id + "-links.md": "links\n", rowPath(t, id): "related: [\"" + idA + "\"]\n",
	})
	all := "far:links near:links team:links"
	m, err := s.MetaGet(t.Context(), Input{Text: idA})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.BackLinks) != 1 || addresses(m.BackLinks[0].Documents) != all || m.LinksErr != nil {
		t.Errorf("back-links = %+v, %v; want those of every store", m.BackLinks, m.LinksErr)
	}
	out, err := s.Delete(t.Context(), Input{Text: idA})
	if err != nil {
		t.Fatal(err)
	}
	if got := addresses(out.ReferencedBy); got != all || out.BackLinksErr != nil {
		t.Errorf("referenced by %q, %v", got, out.BackLinksErr)
	}

	// A host that cannot be reached serves the links its store had, with a notice.
	b.commit(t, s, team, map[string]string{id + "-links.md": "changed\n"})
	s.hook(hooks{fetch: func([]string, func() error) error { return errors.New("unreachable") }})
	rd := newReading()
	links, err := s.links(t.Context(), rd, idA, nil)
	if err != nil || len(links.back) != 1 || addresses(links.back[0].Documents) != all {
		t.Errorf("back-links = %+v, %v; want those of every store", links, err)
	}
	if len(rd.notices) != 1 || rd.notices[0].Store.Name != "team" || !strings.Contains(rd.notices[0].Cause.Error(), "unreachable") {
		t.Errorf("notices = %+v", rd.notices)
	}

	// One never indexed costs only the links of its store.
	s.unhook()
	other := b.init(t, s, "other", "")
	s.hook(hooks{fetch: func([]string, func() error) error { return errors.New("unreachable") }})
	b.commit(t, s, other, map[string]string{"x" + id[1:] + "-links.md": "links\n", rowPath(t, "x"+id[1:]): "related: [\"" + idA + "\"]\n"})
	links, err = s.links(t.Context(), nil, idA, nil)
	if len(links.back) != 1 || addresses(links.back[0].Documents) != all {
		t.Errorf("back-links = %+v, want those of the stores indexed", links)
	}
	wantUnread(t, err, "other")
}

func TestBackLinksEndWithTheirContext(t *testing.T) {
	t.Parallel()
	s, _, _ := linkedStores(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if links, err := s.links(ctx, nil, idA, nil); !errors.Is(err, context.Canceled) || links.back != nil {
		t.Errorf("links = %+v, %v", links, err)
	}
}
