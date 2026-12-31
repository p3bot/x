package docstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/internal/gittest"
)

// loseObject deletes the object rev names from the repository in dir.
func loseObject(t *testing.T, dir, rev string) {
	t.Helper()
	id := gittest.Run(t, dir, "rev-parse", rev)
	packs, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pack := range packs {
		content, err := os.ReadFile(pack)
		if err != nil {
			t.Fatal(err)
		}
		// git does not unpack an object that the repository already has.
		for _, ext := range []string{".pack", ".idx", ".rev"} {
			if err := os.RemoveAll(strings.TrimSuffix(pack, ".pack") + ext); err != nil {
				t.Fatal(err)
			}
		}
		gittest.RunInput(t, dir, string(content), "unpack-objects", "-q")
	}
	if err := os.Remove(filepath.Join(dir, "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}
}

func wantUnreadable(t *testing.T, what string, err error, dir string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: no error", what)
		return
	}
	p := fault.Payload(err)
	if p.Code != "STORE_UNREADABLE" || p.Exit() != 78 {
		t.Errorf("%s: error %v has code %s and exit %d, want STORE_UNREADABLE and 78", what, err, p.Code, p.Exit())
	}
	if strings.Contains(p.Message, "\n") {
		t.Errorf("%s: message holds a line feed: %q", what, p.Message)
	}
	if !strings.Contains(p.Message, "store bad") || !strings.Contains(p.Message, dir) {
		t.Errorf("%s: message %q does not name the store and %s", what, p.Message, dir)
	}
	if !strings.Contains(p.Fix, dir) || !strings.Contains(p.Fix, "ask the user") || !strings.Contains(p.Fix, "another store") || strings.Contains(p.Fix, "forget") {
		t.Errorf("%s: fix = %q", what, p.Fix)
	}
}

func TestUnreadableRepository(t *testing.T) {
	t.Parallel()
	remove := func(t *testing.T, dir string) {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		damage func(t *testing.T, dir string)
		// configReads is set when config.cue can still be read.
		configReads bool
	}{
		"missing": {damage: remove},
		"empty directory": {damage: func(t *testing.T, dir string) {
			remove(t, dir)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		"no commit": {damage: func(t *testing.T, dir string) { gittest.Run(t, dir, "update-ref", "-d", "refs/heads/main") }},
		"lost tree": {damage: func(t *testing.T, dir string) { loseObject(t, dir, "main^{tree}") }},
		"lost document": {
			damage:      func(t *testing.T, dir string) { loseObject(t, dir, "main:bad/"+idA+"-plan.md") },
			configReads: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStores(t)
			bad, good := initStore(t, s, "bad", ""), initStore(t, s, "good", "")
			commitDocs(t, s, bad, map[string]string{idA + "-plan.md": "bad plan"})
			commitDocs(t, s, good, map[string]string{idB + "-note.md": "good note"})
			dir := s.layout.repoDir(bad.repoKey)
			tc.damage(t, dir)

			ctx := t.Context()
			_, err := s.Get(ctx, Input{Text: "bad:plan"})
			wantUnreadable(t, "get from the store", err, dir)
			_, err = s.Get(ctx, Input{Text: idC})
			wantUnreadable(t, "get of what no other store has", err, dir)
			_, err = s.Search(ctx, SearchRequest{Terms: "note", Stores: []string{"good", "bad"}})
			wantUnreadable(t, "search of the stores named", err, dir)
			if got := body(t, s, idB); got != "good note" {
				t.Errorf("get across stores = %q", got)
			}
			found, err := s.Search(ctx, SearchRequest{Terms: "note"})
			if err != nil || found.Total != 1 {
				t.Errorf("search across stores = %+v, %v", found, err)
			}
			wantUnreadable(t, "search across stores", wantLeftOut(t, "search across stores", found.Notices, bad), dir)
			outcomes, err := s.Reindex(ctx)
			if err != nil || len(outcomes) != 2 || outcomes[1].Err != nil {
				t.Fatalf("Reindex = %+v, %v; want only bad to fail", outcomes, err)
			}
			wantUnreadable(t, "reindex", outcomes[0].Err, dir)
			if !tc.configReads {
				_, err = s.Details(ctx, "bad")
				wantUnreadable(t, "details", err, dir)
				_, err = s.ReadConfig(ctx, "bad")
				wantUnreadable(t, "config", err, dir)
			}
			if got := body(t, s, "good:note"); got != "good note" {
				t.Errorf("body = %q", got)
			}
		})
	}
}

func TestContentLostAfterIndexing(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "bad", "")
	commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", idA + "-att-x.png": "x"})
	body(t, s, "bad:plan")
	dir := s.layout.repoDir(st.repoKey)
	loseObject(t, dir, "main:bad/"+idA+"-att-x.png")
	_, err := s.GetAttachment(t.Context(), Input{Text: "bad:plan"}, "x.png")
	wantUnreadable(t, "attachment", err, dir)
	loseObject(t, dir, "main:bad/"+idA+"-plan.md")
	_, err = s.Get(t.Context(), Input{Text: "bad:plan"})
	wantUnreadable(t, "get", err, dir)
}

// Only a config that is not committed is missing. One whose content is lost is
// damage to the repository.
func TestLostConfigIsNotAMissingOne(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "bad", "")
	commitDocs(t, s, st, map[string]string{"config.cue": declared + "name: \"bad\"\nfields: {}\n// edited\n"})
	dir := s.layout.repoDir(st.repoKey)
	loseObject(t, dir, "main:bad/config.cue")
	_, err := s.ReadConfig(t.Context(), "bad")
	wantUnreadable(t, "config", err, dir)
	_, err = s.Details(t.Context(), "bad")
	wantUnreadable(t, "details", err, dir)

	// A submodule at the path is no config, and its commit is never here.
	gittest.RunInput(t, dir, "commit refs/heads/main\ncommitter W <w@example.com> 1800000000 +0000\ndata 0\n"+
		"from refs/heads/main^0\nM 160000 "+strings.Repeat("1", 40)+" bad/config.cue\n", "fast-import", "--quiet")
	_, err = s.ReadConfig(t.Context(), "bad")
	wantCode(t, err, "STORE_CONFIG_MISSING", 78)
}

// A symlink is no config, and the fix names the last commit that held a real
// one, however often the symlink changed since.
func TestASymlinkIsNotAConfig(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	dir := s.layout.repoDir(st.repoKey)
	link := func(target, from string) {
		t.Helper()
		gittest.RunInput(t, dir, fmt.Sprintf("commit refs/heads/main\ncommitter A <a@example.com> 1800000000 +0000\ndata 1\nx\n"+
			"%sM 120000 inline scratch/config.cue\ndata %d\n%s\n", from, len(target), target), "fast-import", "--quiet", "--force")
	}
	check := func(last string) {
		t.Helper()
		src, err := s.ReadConfig(t.Context(), "scratch")
		p := wantCode(t, err, "STORE_CONFIG_MISSING", 78)
		if src.Source != nil || strings.Contains(p.Fix, "from commit") != (last != "") || !strings.Contains(p.Fix, last) {
			t.Errorf("ReadConfig = %q with the fix %q, want commit %q in it", src.Source, p.Fix, last)
		}
		details, err := s.Details(t.Context(), "scratch")
		if err != nil {
			t.Fatal(err)
		}
		wantCode(t, details.ConfigErr, "STORE_CONFIG_MISSING", 78)
	}
	held := commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
	link("one.cue", "from refs/heads/main^0\n")
	check(held)
	link("two.cue", "from refs/heads/main^0\n")
	check(held)
	link("root.cue", "")
	check("")
}

// The repository is not at fault when the read never ran to its end.
func TestReadErrorsThatAreNotTheRepositorys(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.repo(st).head(ctx)
	if !errors.Is(err, context.Canceled) || fault.Payload(err).Code == "STORE_UNREADABLE" {
		t.Errorf("head of a cancelled context = %v", err)
	}
	noGit, err := New(Options{Kind: testKind, Layout: s.layout})
	if err != nil {
		t.Fatal(err)
	}
	_, err = noGit.repo(st).head(t.Context())
	wantCode(t, err, "GIT_UNAVAILABLE", 78)
	_, err = noGit.repo(st).objects(t.Context(), []string{strings.Repeat("1", 40)})
	wantCode(t, err, "GIT_UNAVAILABLE", 78)
}
