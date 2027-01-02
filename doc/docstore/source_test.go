package docstore

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/internal/gittest"
)

func changesOf(t *testing.T, s *Stores, st Store, since, head string) (string, error) {
	t.Helper()
	var out []string
	for c, err := range (source{repo: s.repo(st), dir: st.Directory}).Changes(t.Context(), st.Key, since, head) {
		if err != nil {
			return "", err
		}
		mark := "+"
		if c.Removed {
			mark = "-"
		}
		if c.Removed != (c.Blob == "") {
			t.Errorf("change %+v has a blob and a removal", c)
		}
		out = append(out, mark+c.Path)
	}
	return strings.Join(out, " "), nil
}

func TestChanges(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	dir := s.layout.repoDir(st.repoKey)
	run := func(args ...string) string { return gittest.Run(t, dir, args...) }
	first := run("rev-parse", "main")

	second := commitDocs(t, s, st, map[string]string{"a.md": "a", "tab\tand \"quote\".md": "b"})
	outside := commitTo(t, dir, map[string]string{"main.go": "package main", "scratch-not/x.md": "x"})
	// A merge counts as one commit, compared with its first parent.
	run("branch", "side", second)
	side := gittest.RunInput(t, dir, "", "commit-tree", run("rev-parse", "side^{tree}"), "-p", second, "-m", "side")
	merged := commitDocs(t, s, st, map[string]string{"merged.md": "m"})
	merge := run("commit-tree", merged+"^{tree}", "-p", outside, "-p", side, "-m", "merge")
	run("update-ref", "refs/heads/main", merge)
	last := commitDocs(t, s, st, map[string]string{"a.md": gone, "b/c.md": "a"})

	for _, tc := range []struct{ since, head, want string }{
		{"", last, "+config.cue +a.md +tab\tand \"quote\".md +merged.md -a.md +b/c.md"},
		{first, last, "+a.md +tab\tand \"quote\".md +merged.md -a.md +b/c.md"},
		{outside, merge, "+merged.md"},
		{second, outside, ""},
		{last, last, ""},
	} {
		if got, err := changesOf(t, s, st, tc.since, tc.head); err != nil || got != tc.want {
			t.Errorf("changes from %.7s to %.7s = %q, %v; want %q", tc.since, tc.head, got, err, tc.want)
		}
	}
	for name, since := range map[string]string{
		"second parent": side,
		"descendant":    last,
		"missing":       strings.Repeat("1", 40),
		"not an id":     "--all",
	} {
		if got, err := changesOf(t, s, st, since, merge); !errors.Is(err, docindex.ErrNotAncestor) {
			t.Errorf("%s: changes = %q, %v; want ErrNotAncestor", name, got, err)
		}
	}
	if _, err := changesOf(t, s, st, "", strings.Repeat("1", 40)); err == nil || errors.Is(err, docindex.ErrNotAncestor) {
		t.Errorf("a missing head = %v, want a plain failure", err)
	}
}

func TestChangeAuthorAndTime(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	head := commitDocs(t, s, st, map[string]string{"a.md": "a"})
	changes, err := s.repo(st).changes(t.Context(), st.Directory, "", head)
	if err != nil {
		t.Fatal(err)
	}
	c := changes[len(changes)-1]
	if c.Author != "Web Editor" || c.Time.Format(time.RFC3339) != "2027-01-15T18:00:00+10:00" {
		t.Errorf("change = %+v", c)
	}
}

// A symlink or a submodule is not a document, and one that takes a document's
// place removes it.
func TestOnlyRegularFilesAreContent(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	head := commitDocs(t, s, st, map[string]string{"a.md": "a", "b.md": "b"})
	if got := body(t, s, "scratch:a"); got != "a" {
		t.Fatalf("body = %q", got)
	}
	gittest.RunInput(t, s.layout.repoDir(st.repoKey), fmt.Sprintf(`commit refs/heads/main
committer Web Editor <web@example.com> 1800000000 +1000
data 0
from refs/heads/main^0
M 120000 inline scratch/a.md
data 4
b.md
M 160000 %s scratch/sub.md
`, head), "fast-import", "--quiet")
	page, err := s.List(t.Context(), ListRequest{Filter: "scratch:"})
	if err != nil || page.Total != 1 || page.Items[0].Address.String() != "scratch:b" {
		t.Errorf("List = %+v, %v; want only b", page, err)
	}
}

func TestBlobsReportsAMissingBlob(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	if _, err := (source{repo: s.repo(st), dir: st.Directory}).Blobs(t.Context(), st.Key, []string{strings.Repeat("1", 40)}); err == nil {
		t.Error("a missing blob was not reported")
	}
}

func TestCommitTimeInAnUnwritableZone(t *testing.T) {
	t.Parallel()
	if got := commitTime("1700000000", "2023-11-18T01:43:20+99:30"); !got.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("commitTime = %v", got)
	}
}

// Whatever a commit has for a date, its content is read.
func TestUnusableCommitDates(t *testing.T) {
	t.Parallel()
	for name, committer := range map[string]string{
		"year 10000":   "committer W <w@example.com> 253402300800 +0000",
		"over 64 bits": "committer W <w@example.com> 9223372036854775808 +0000",
		"not a number": "committer W <w@example.com> junk",
		"no date":      "committer W <w@example.com>",
		"no committer": "",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStores(t)
			commitDocs(t, s, initStore(t, s, "other", ""), map[string]string{"near.md": "shared words"})
			st := initStore(t, s, "scratch", "")
			commitDocs(t, s, st, map[string]string{"far.md": "shared words"})
			dir := s.layout.repoDir(st.repoKey)
			var lines []string
			for line := range strings.Lines(gittest.Run(t, dir, "cat-file", "commit", "main") + "\n") {
				if !strings.HasPrefix(line, "committer ") {
					lines = append(lines, line)
				} else if committer != "" {
					lines = append(lines, committer+"\n")
				}
			}
			id := gittest.RunInput(t, dir, strings.Join(lines, ""), "hash-object", "-t", "commit", "-w", "--literally", "--stdin")
			gittest.Run(t, dir, "update-ref", "refs/heads/main", id)

			got, err := s.Get(t.Context(), Input{Text: "scratch:far"})
			if err != nil {
				t.Fatal(err)
			}
			if string(got.Body) != "shared words" || !got.Document.Modified.IsZero() {
				t.Errorf("Get = %q modified %v, want no modified time", got.Body, got.Document.Modified)
			}
			if page, err := s.List(t.Context(), ListRequest{Filter: "scratch:"}); err != nil || page.Total != 1 {
				t.Errorf("List = %+v, %v", page, err)
			}
			if page, err := s.Search(t.Context(), SearchRequest{Terms: "shared"}); err != nil || page.Total != 2 {
				t.Errorf("Search = %+v, %v; want both stores' documents", page, err)
			}
		})
	}
}

// git looks for a repository in the directories above the one it runs in.
func TestHeadIgnoresAnEnclosingRepository(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	gittest.Run(t, s.layout.Data, "init", "--quiet", "--initial-branch=main")
	gittest.Run(t, s.layout.Data, "commit", "--quiet", "--allow-empty", "-m", "enclosing")
	dir := s.layout.repoDir(st.repoKey)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if head, err := s.repo(st).head(t.Context()); err == nil {
		t.Errorf("head = %s, read from the enclosing repository", head)
	}
}
