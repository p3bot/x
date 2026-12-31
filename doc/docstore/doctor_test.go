package docstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
	"github.com/p3bot/x/internal/gittest"
)

func doctorOf(t *testing.T, s *Stores) Health {
	t.Helper()
	h, err := s.Doctor(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range h.Results() {
		if r.Code == "" || r.Problem == "" || r.Fix == "" || strings.Contains(r.Subject+r.Problem+r.Fix, "\n") {
			t.Errorf("malformed result %+v", r)
		}
		if !utf8.ValidString(r.Subject) || !utf8.ValidString(r.Problem) || !utf8.ValidString(r.Fix) {
			t.Errorf("result is not valid UTF-8: %+q", r)
		}
		if strings.ContainsFunc(r.Subject+r.Problem+r.Fix, func(c rune) bool {
			return unicode.IsControl(c) || unicode.In(c, unicode.Zl, unicode.Zp, unicode.Bidi_Control)
		}) {
			t.Errorf("result holds a character that alters how it reads: %+q", r)
		}
		if (r.Level != LevelError && r.Level != LevelWarning) || strings.Contains(r.Fix, "repair") {
			t.Errorf("result = %+v", r)
		}
	}
	return h
}

func codes(results []CheckResult) string {
	out := make([]string, len(results))
	for i, r := range results {
		out[i] = r.Code
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// wantCodes asserts the codes of every result, sorted.
func wantCodes(t *testing.T, h Health, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := codes(h.Results()); got != strings.Join(want, " ") {
		t.Errorf("codes = %s, want %v\n%+v", got, want, h)
	}
}

func resultOf(t *testing.T, h Health, code string) CheckResult {
	t.Helper()
	var found []CheckResult
	for _, r := range h.Results() {
		if r.Code == code {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d results have code %s, want 1:\n%+v", len(found), code, h)
	}
	return found[0]
}

func wantHolds(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s = %q, want it to hold %q", what, text, part)
		}
	}
}

func wantHealth(t *testing.T, h Health, healthy bool) {
	t.Helper()
	err := FoldChecks(h.Results())
	if healthy && err != nil {
		t.Errorf("fold = %v", err)
	}
	if !healthy {
		wantCode(t, err, "UNHEALTHY", 1)
	}
}

// chmod gives a path a mode until the test ends.
func chmod(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	restrict(t, p, mode)
}

func readOnlyHere(t *testing.T, s *Stores) {
	t.Helper()
	setReadOnly(t, s, "scratch", true)
}

// doctorStore is a store whose documents are sound, at the top and in notes.
func doctorStore(t *testing.T, policy docformat.Policy) (*Stores, Store) {
	t.Helper()
	return (&backend{}).doctorStore(t, policy)
}

func (b *backend) doctorStore(t *testing.T, policy docformat.Policy) (*Stores, Store) {
	t.Helper()
	s, st := b.metaStore(t, policy)
	body(t, s, "plan")
	return s, st
}

func TestDoctorOfSoundStoresFindsAndChangesNothing(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		initStore(t, s, "empty", "")
		s.settings.LockAgeWarning = new(time.Hour)
		checkOut(t, s, "plan")
		before := snapshot(t, s.layout)
		h := doctorOf(t, s)
		wantCodes(t, h)
		wantHealth(t, h, true)
		if len(h.Stores) != 1+b.total(1) || h.Stores[0].Store.Name != "empty" || h.Stores[1].Store.Name != "scratch" {
			t.Errorf("stores = %+v", h.Stores)
		}
		// A hosted store's clone is given the objects that it is judged by.
		if b.host != nil {
			wantOnlyObjectsAdded(t, s, st, before)
		} else {
			wantUnchanged(t, s, before)
		}
	})
}

// wantUnchanged asserts that nothing under the Layout changed but what SQLite
// keeps beside the index.
func wantUnchanged(t *testing.T, s *Stores, before map[string]string) {
	t.Helper()
	wantSnapshot(t, s, before, snapshot(t, s.layout))
}

// wantSnapshot asserts that two snapshots differ only in what SQLite keeps beside
// the index.
func wantSnapshot(t *testing.T, s *Stores, before, after map[string]string) {
	t.Helper()
	for _, side := range docindex.SideFiles(s.layout.indexFile()) {
		delete(before, side)
		delete(after, side)
	}
	for p := range after {
		if was, held := before[p]; !held || was != after[p] {
			t.Errorf("%s changed", p)
		}
		delete(before, p)
	}
	for p := range before {
		t.Errorf("%s is gone", p)
	}
}

func TestDoctorOfANewMachineCreatesNothing(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	wantCodes(t, doctorOf(t, s))
	if len(snapshot(t, s.layout)) != 1 {
		t.Errorf("left %v", snapshot(t, s.layout))
	}
}

func TestFoldChecks(t *testing.T) {
	t.Parallel()
	warning := CheckResult{Level: LevelWarning, Code: "X"}
	if err := FoldChecks([]CheckResult{warning}); err != nil {
		t.Error(err)
	}
	p := wantCode(t, FoldChecks([]CheckResult{warning, {Level: LevelError}, {Level: LevelError}}), "UNHEALTHY", 1)
	wantHolds(t, "message", p.Message, "2 ")
}

// The content rows of the table, each from one fault committed outside docstore.
func TestDoctorContent(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		row := func(order string) string { return "order: \"" + order + "\"\n" }
		docC := "notes/" + idC + "-third.md"
		for name, tc := range map[string]struct {
			files                map[string]string
			code, subject        string
			problem, fix, absent []string
		}{
			"bad directory": {
				files: map[string]string{"Bad Dir/sub/x-y.txt": "x", "Bad Dir/z.txt": "x"},
				code:  CheckBadDirectoryName, subject: "scratch:Bad Dir", fix: []string{"ask the user to rename the directory with git"},
			},
			"unregistered": {
				files: map[string]string{"notes/loose.md": "x"},
				code:  "UNREGISTERED", subject: "scratch:notes/loose", fix: []string{"run kb checkout scratch:notes/loose, then run kb checkin <path>"},
			},
			"unregistered with a bad name": {
				files: map[string]string{"notes/My File.md": "x"},
				code:  "UNREGISTERED", subject: "scratch:notes/My File", fix: []string{"run kb checkout 'scratch:notes/My File', then rename the file in the checkout to <id>-my-file.md"},
			},
			"ownerless": {
				files: map[string]string{"notes/My Pic.PNG": "x"},
				code:  CheckOwnerlessFile, subject: "scratch:notes/My Pic.PNG", fix: []string{"remove it", "<id>-att-my-pic.png", "with git"},
			},
			"invalid filename with a suggestion": {
				files: map[string]string{"notes/" + idA + "-chart.png": "x"},
				code:  "INVALID_FILENAME", subject: "scratch:notes/" + idA + "-chart.png", fix: []string{"with git", "to " + idA + "-att-chart.png"},
			},
			"invalid document filename": {
				files: map[string]string{"notes/" + idC + "-Bad Name.md": "x"},
				code:  "INVALID_FILENAME", subject: "scratch:notes/" + idC + "-Bad Name.md", fix: []string{idC + "-<name>.md"},
			},
			"duplicate id": {
				files: map[string]string{"copies/" + idA + "-plan.md": "x"},
				code:  CheckDuplicateID, subject: "scratch:" + idA, problem: []string{"scratch:copies/plan", "scratch:notes/plan"},
				fix: []string{"ask the user which copy to keep", "kb delete scratch:copies/plan --force", "kb delete scratch:notes/plan --force"},
			},
			"one name twice": {
				files: map[string]string{"notes/" + idC + "-plan.md": "x", rowPath(t, idC): row("a5")},
				code:  "NAME_TAKEN", subject: "scratch:notes/plan", problem: []string{idA, idC},
				fix:    []string{"another name in the same directory", "run kb move " + idA + " <new address>", "run kb move " + idC + " <new address>"},
				absent: []string{"with git", "kb move <id>"},
			},
			"misplaced attachment": {
				files: map[string]string{idA + "-att-x.png": "x"},
				code:  CheckMisplacedAttachment, subject: "scratch:" + idA + "-att-x.png", problem: []string{"scratch:notes/plan"},
				fix: []string{"to scratch/notes/" + idA + "-att-x.png", "with git"},
			},
			"attachment of no document": {
				files: map[string]string{"notes/" + idC + "-att-x.png": "x"},
				code:  CheckOwnerlessFile, subject: "scratch:notes/" + idC + "-att-x.png", problem: []string{idC},
				fix: []string{"ask the user", "deleted on purpose, to remove the attachment", "restore the document", "rename it to <id>-att-x.png", "with git"},
			},
			"row of no document": {
				files: map[string]string{rowPath(t, idC): row("a5")},
				code:  CheckOwnerlessRow, subject: "scratch:" + idC, problem: []string{rowPath(t, idC)},
				fix: []string{"ask the user", "deleted on purpose, to remove the row", "restore the document", "with git"}, absent: []string{"rename"},
			},
			"row that does not decode": {
				files: map[string]string{rowPath(t, idA): "order: string\n"},
				code:  "SCHEMA_INVALID", subject: "scratch:notes/plan", fix: []string{"ask the user to correct scratch/" + rowPath(t, idA) + " with git"}, absent: []string{"kb "},
			},
			"row with a bad order key": {
				files: map[string]string{rowPath(t, idA): row("!")},
				code:  "SCHEMA_INVALID", subject: "scratch:notes/plan", fix: []string{"run kb order scratch:notes/plan --last"}, absent: []string{"checkout", "git"},
			},
			"row with every kind of violation": {
				files: map[string]string{rowPath(t, idA): "created: \"then\"\nchanged: 3\naliases: \"a\"\norder: \"!\"\nstatus: \"lost\"\nsummary: 5\narea: [\"cli\", \"moon\"]\ntags: \"x\"\nrelated: [\"nope\"]\n"},
				code:  "SCHEMA_INVALID", subject: "scratch:notes/plan", problem: []string{"lost", "moon", "nope"},
				fix: []string{"ask the user to correct created, changed, aliases, tags in", "with git", "then run kb checkout scratch:notes/plan, then ",
					"run kb meta set scratch:notes/plan status <value>", "run kb meta set scratch:notes/plan summary <value>",
					"run kb meta remove scratch:notes/plan area <value>", "run kb meta remove scratch:notes/plan related <value>",
					"run kb order scratch:notes/plan --last, then run kb checkin <path>"},
			},
			"list item that no command can name": {
				files: map[string]string{rowPath(t, idA): "order: \"a0\"\ntags: [5]\n"},
				code:  "SCHEMA_INVALID", subject: "scratch:notes/plan", fix: []string{"correct tags in", "with git"}, absent: []string{"kb "},
			},
			"no row": {
				files: map[string]string{docC: "x"},
				code:  CheckRowMissing, subject: "scratch:notes/third", fix: []string{"run kb order scratch:notes/third --last, which writes its row"},
			},
			"equal order keys": {
				files: map[string]string{docC: "x", rowPath(t, idC): row("a0")},
				code:  CheckEqualOrderKeys, subject: "scratch:notes", problem: []string{"a0", "scratch:notes/plan", "scratch:notes/third"},
				fix: []string{"order one of the documents again: run kb order --after scratch:notes/plan scratch:notes/third"},
			},
			"dangling relation": {
				files: map[string]string{rowPath(t, idA): "order: \"a0\"\nrelated: [\"" + idC + "\", \"" + idC + "\", \"" + idB + "\"]\n"},
				code:  CheckDanglingRelation, subject: "scratch:notes/plan", problem: []string{"related names " + idC},
				fix: []string{"still exists somewhere else", "run kb store register <repo>", "run kb meta remove scratch:notes/plan related " + idC},
			},
			"path that holds a line break": {
				files: map[string]string{"\"notes/a\\nb.txt\"": "x"},
				code:  CheckOwnerlessFile, subject: `scratch:"notes/a\nb.txt"`,
			},
		} {
			t.Run(name, func(t *testing.T) {
				s, st := b.doctorStore(t, docformat.PolicyExclusive)
				if name == "path that holds a line break" {
					commitTo(t, hostDir(t, s, st), map[string]string{`"scratch/notes/a\nb.txt"`: "x"})
				} else {
					commitDocs(t, s, st, tc.files)
				}
				h := doctorOf(t, s)
				wantHealth(t, h, true)
				r := resultOf(t, h, tc.code)
				if r.Level != LevelWarning || r.Subject != tc.subject {
					t.Errorf("result = %+v, want subject %s", r, tc.subject)
				}
				wantHolds(t, "problem", r.Problem, tc.problem...)
				wantHolds(t, "fix", r.Fix, tc.fix...)
				for _, part := range tc.absent {
					if strings.Contains(r.Fix, part) {
						t.Errorf("fix = %q, want no %q", r.Fix, part)
					}
				}
				if extra := codes(h.Results()); name != "bad directory" && extra != tc.code {
					t.Errorf("codes = %s, want only %s", extra, tc.code)
				}
			})
		}
	})
}

// commitMode commits an entry of the mode at p, relative to scratch/. ref is the
// target of a symlink, or the commit of a submodule.
func commitMode(t *testing.T, s *Stores, st Store, mode, p, ref string) {
	t.Helper()
	dir := hostDir(t, s, st)
	change := fmt.Sprintf("M %s %s scratch/%s\n", mode, ref, p)
	if mode == "120000" {
		change = fmt.Sprintf("M %s inline scratch/%s\ndata %d\n%s\n", mode, p, len(ref), ref)
	}
	gittest.RunInput(t, dir, "commit refs/heads/main\ncommitter Web Editor <web@example.com> 1800000000 +1000\n"+
		"data 1\nx\nfrom refs/heads/main^0\n"+change, "fast-import", "--quiet")
	followAsSync(t, s, st, gittest.Run(t, dir, "rev-parse", "main"))
}

func TestDoctorOfEntriesThatAreNotRegularFiles(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		link := "notes/" + idC + "-link.md"
		commitMode(t, s, st, "120000", link, "elsewhere.md")
		h := doctorOf(t, s)
		wantCodes(t, h, CheckNotRegularFile)
		wantHealth(t, h, true)
		r := resultOf(t, h, CheckNotRegularFile)
		if r.Level != LevelWarning || r.Subject != "scratch:"+link {
			t.Errorf("result = %+v", r)
		}
		wantHolds(t, "problem", r.Problem, "symlink", "ignored")
		wantHolds(t, "fix", r.Fix, "ask the user", "regular file", "git")

		commitMode(t, s, st, "160000", link, strings.Repeat("1", 40))
		h = doctorOf(t, s)
		wantCodes(t, h, CheckNotRegularFile)
		wantHolds(t, "problem", resultOf(t, h, CheckNotRegularFile).Problem, "submodule")
	})
}

func TestDoctorOfAConfigThatIsASymlink(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	commitMode(t, s, st, "120000", docformat.ConfigFile, "elsewhere.cue")
	wantCodes(t, doctorOf(t, s), "STORE_CONFIG_MISSING", CheckNotRegularFile)
}

func TestDoctorOfSymlinksInDotDirectories(t *testing.T) {
	t.Parallel()
	for link, want := range map[string][]string{
		".tools/link":                    nil,
		"notes/.tools/link":              nil,
		rowPath(t, idC):                  {CheckNotRegularFile},
		path.Dir(rowPath(t, idC)):        {CheckNotRegularFile},
		docformat.MetaDir + "/elsewhere": {CheckNotRegularFile},
	} {
		t.Run(link, func(t *testing.T) {
			s, st := doctorStore(t, docformat.PolicyExclusive)
			commitMode(t, s, st, "120000", link, "elsewhere")
			h := doctorOf(t, s)
			wantCodes(t, h, want...)
			if len(want) > 0 {
				if r := resultOf(t, h, CheckNotRegularFile); r.Subject != "scratch:"+link {
					t.Errorf("subject = %q, want %q", r.Subject, "scratch:"+link)
				}
			}
		})
	}
}

// Removing the files of a document that is only misnamed would lose them.
func TestDoctorOfFilesWhoseDocumentIsMisnamed(t *testing.T) {
	t.Parallel()
	files := map[string]string{"notes/" + idC + "-att-x.png": "x", rowPath(t, idC): "order: \"a5\"\n"}
	for name, tc := range map[string]struct {
		file, code string
		commit     func(s *Stores, st Store, file string)
	}{
		"bad name": {"notes/" + idC + "-Bad Name.md", "INVALID_FILENAME", func(s *Stores, st Store, file string) {
			commitDocs(t, s, st, map[string]string{file: "x"})
		}},
		"extension in another case": {"notes/" + idC + "-plan.MD", "INVALID_FILENAME", func(s *Stores, st Store, file string) {
			commitDocs(t, s, st, map[string]string{file: "x"})
		}},
		"no extension": {"notes/" + idC + "-plan", "INVALID_FILENAME", func(s *Stores, st Store, file string) {
			commitDocs(t, s, st, map[string]string{file: "x"})
		}},
		"symlink": {"notes/" + idC + "-link.md", CheckNotRegularFile, func(s *Stores, st Store, file string) {
			commitMode(t, s, st, "120000", file, "elsewhere.md")
		}},
		"symlink with no extension": {"notes/" + idC + "-plan", CheckNotRegularFile, func(s *Stores, st Store, file string) {
			commitMode(t, s, st, "120000", file, "elsewhere.md")
		}},
		"symlink with a bad name": {"notes/" + idC + "-Bad Name.md", CheckNotRegularFile, func(s *Stores, st Store, file string) {
			commitMode(t, s, st, "120000", file, "elsewhere.md")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, st := doctorStore(t, docformat.PolicyExclusive)
			commitDocs(t, s, st, files)
			tc.commit(s, st, tc.file)
			h := doctorOf(t, s)
			wantCodes(t, h, CheckOwnerlessFile, CheckOwnerlessRow, tc.code)
			for _, code := range []string{CheckOwnerlessFile, CheckOwnerlessRow} {
				r := resultOf(t, h, code)
				wantHolds(t, "fix", r.Fix, "correct scratch:"+tc.file+" first")
				if strings.Contains(r.Fix, "remove") {
					t.Errorf("fix = %q, want no removal", r.Fix)
				}
			}
		})
	}
}

func TestDoctorOfAnUnregisteredStore(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	file := s.layout.registryFile()
	backup, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, file, "nonsense {")
	wantCodes(t, doctorOf(t, s), "CONFIG_INVALID")

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, s.layout)
	h := doctorOf(t, s)
	wantCodes(t, h, CheckUnregisteredStore)
	wantHealth(t, h, true)
	wantUnchanged(t, s, before)
	r := resultOf(t, h, CheckUnregisteredStore)
	if r.Level != LevelWarning || r.Subject != "" {
		t.Errorf("result = %+v", r)
	}
	wantHolds(t, "problem", r.Problem, s.layout.repoDir(st.repoKey), "may be the only copy of a local store")
	wantHolds(t, "fix", r.Fix, "run the checks again", "ask the user to restore", file, "run kb store register <repo>", "keep the directory")
	if strings.Contains(r.Fix, "delete") {
		t.Errorf("fix = %q, want no delete", r.Fix)
	}

	writeFile(t, file, string(backup))
	wantCodes(t, doctorOf(t, s))
	body(t, s, "plan")
}

func TestDoctorOfARepositoryDirectoryWithAnotherName(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	dir := s.layout.repoDir(st.repoKey)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	h := doctorOf(t, s)
	wantCodes(t, h, "STORE_UNREADABLE", CheckUnregisteredStore)
	wantHolds(t, "problem", resultOf(t, h, CheckUnregisteredStore).Problem, dir+".old")
}

func TestDoctorOfAnUnregisteredStoreBehindASymlink(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	dir, elsewhere := s.layout.repoDir(st.repoKey), filepath.Join(t.TempDir(), "repo")
	if err := errors.Join(os.Rename(dir, elsewhere), os.Symlink(elsewhere, dir)); err != nil {
		t.Fatal(err)
	}
	wantCodes(t, doctorOf(t, s))
	if err := os.Remove(s.layout.registryFile()); err != nil {
		t.Fatal(err)
	}
	wantCodes(t, doctorOf(t, s), CheckUnregisteredStore)
}

// The registry changes once the run has read it and is reading a store.
func TestDoctorReadsTheRegistryAgainForTheRepositories(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(other *Stores)
		want   []string
	}{
		"a store is created": {func(other *Stores) { initStore(t, other, "late", "") }, nil},
		"it is damaged": {func(other *Stores) {
			writeFile(t, other.layout.registryFile(), "nonsense {")
		}, []string{CheckIncomplete}},
	} {
		t.Run(name, func(t *testing.T) {
			other, _ := doctorStore(t, docformat.PolicyExclusive)
			var once sync.Once
			s := (&backend{}).open(t, other.layout, other.settings, func(e githost.Event) {
				if e.Name == "git ls-tree" {
					once.Do(func() { tc.change(other) })
				}
			})
			h := doctorOf(t, s)
			wantCodes(t, h, tc.want...)
			if len(h.Stores) != 1 {
				t.Errorf("stores = %+v, want only the one registered when the run started", h.Stores)
			}
		})
	}
}

func TestDoctorReportsEachOfThreeWarnings(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{
			"loose.md": "x", "pic.png": "x", "notes/" + idC + "-third.md": "x", rowPath(t, idC): "order: \"a0\"\n",
		})
		h := doctorOf(t, s)
		wantCodes(t, h, "UNREGISTERED", CheckOwnerlessFile, CheckEqualOrderKeys)
		wantHealth(t, h, true)
	})
}

func TestDoctorNameSharedWithAnUnregisteredDocument(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{"notes/plan.md": "x"})
	h := doctorOf(t, s)
	wantCodes(t, h, "NAME_TAKEN", "UNREGISTERED")
	wantHolds(t, "fix", resultOf(t, h, "NAME_TAKEN").Fix, "run kb move "+idA+" <new address>", "ask the user to rename plan.md", "with git")
	// The address names both, so no command can check out the one.
	wantHolds(t, "fix", resultOf(t, h, "UNREGISTERED").Fix, "ask the user to rename it with git", "kb checkout <new address>")
}

// A fix names what a command would be refused for, and the command then works.
func TestDoctorFixesOfARefusedWrite(t *testing.T) {
	t.Parallel()
	equal := func(t *testing.T, s *Stores, st Store) {
		commitDocs(t, s, st, map[string]string{rowPath(t, idB): "order: \"a0\"\n"})
	}
	t.Run("read-only machine", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		equal(t, s, st)
		readOnlyHere(t, s)
		wantInOrder(t, resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix, "run kb config set stores.scratch.readonly false, then run the checks again", "then run kb order")
	})
	t.Run("readonly policy", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyReadonly)
		equal(t, s, st)
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix, "ask the user to change the store's policy", ", then run kb order")
	})
	t.Run("another bad field", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{rowPath(t, idB): "order: \"a0\"\nstatus: \"lost\"\n"})
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix, "correct the rest of its metadata", ", then run kb order")
	})
	t.Run("invalid config", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		equal(t, s, st)
		commitDocs(t, s, st, map[string]string{"config.cue": declared + "later: 1\n"})
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix, "correct the store's config.cue", ", then run kb order")
	})
	t.Run("shared id and address", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"a/" + idC + "-x.md": "x", "b/" + idC + "-x.md": "x", "a/dddddddddd-x.md": "x", "b/eeeeeeeeee-x.md": "x"})
		h := doctorOf(t, s)
		i := slices.IndexFunc(h.Stores[0].Results, func(r CheckResult) bool { return r.Code == CheckRowMissing })
		wantHolds(t, "fix", h.Stores[0].Results[i].Fix, "settle the documents that share its id", "run kb order "+idC)
		wantHolds(t, "fix", resultOf(t, h, CheckDuplicateID).Fix, "ask the user to remove the file with git")
	})
}

// Following the fixes leaves nothing to find.
func TestDoctorFixesWork(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{
		"loose.md": "x", "notes/" + idC + "-third.md": "x", rowPath(t, idB): "order: \"a0\"\n",
		"copies/" + idB + "-other.md": "x", rowPath(t, idA): "order: \"a0\"\narea: [\"cli\", \"moon\"]\nstatus: \"lost\"\nrelated: [\"dddddddddd\"]\n",
	})
	wantCodes(t, doctorOf(t, s), "UNREGISTERED", CheckRowMissing, CheckEqualOrderKeys, CheckDuplicateID, "SCHEMA_INVALID", CheckDanglingRelation)
	ctx := t.Context()
	do := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	in := func(text string) Input { return Input{Text: text} }
	do(s.Delete(ctx, in("scratch:copies/other")))
	checkIn(t, s, checkOut(t, s, "scratch:loose").Path)
	do(s.Order(ctx, in("scratch:notes/third"), Place{Rank: RankLast}))
	do(s.Order(ctx, in("scratch:notes/other"), Place{Rank: RankLast}))
	co := checkOut(t, s, "scratch:notes/plan")
	do(s.MetaSet(ctx, in("scratch:notes/plan"), "status", "draft"))
	do(s.MetaRemove(ctx, in("scratch:notes/plan"), "area", "moon"))
	checkIn(t, s, co.Path)
	do(s.MetaRemove(ctx, in("scratch:notes/plan"), "related", "dddddddddd"))
	wantCodes(t, doctorOf(t, s))
}

func TestDoctorConfig(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		config, code, fix, readOnlyFix string
		// judged reports that the kind can be read, and so the documents judged.
		judged bool
	}{
		"missing": {gone, "STORE_CONFIG_MISSING", "ask the user to restore", "ask the user to restore", false},
		"no kind": {"name: 5\n", "STORE_CONFIG_INVALID", "run kb store config checkout scratch", "run kb store config checkout scratch", false},
		"invalid": {declared + "name: 5\n", "STORE_CONFIG_INVALID", "run kb store config checkout scratch", "readonly false, then run the checks again and settle what stops a write, which they do not look for while the store is read-only here, then run kb store config checkout scratch", true},
	} {
		t.Run(name, func(t *testing.T) {
			s, st := doctorStore(t, docformat.PolicyExclusive)
			// The schema and the relation cannot be judged. Built-in fields can.
			commitDocs(t, s, st, map[string]string{
				"config.cue": tc.config, "pic.png": "x", rowPath(t, idB): "order: \"!\"\n",
				rowPath(t, idA): "order: \"a0\"\nstatus: \"lost\"\nrelated: [\"" + idC + "\"]\n",
			})
			h := doctorOf(t, s)
			if tc.judged {
				wantCodes(t, h, tc.code, CheckOwnerlessFile, "SCHEMA_INVALID")
			} else {
				wantCodes(t, h, tc.code)
			}
			wantHealth(t, h, false)
			r := resultOf(t, h, tc.code)
			wantHolds(t, "fix", r.Fix, tc.fix)
			if r.Level != LevelError || r.Subject != "scratch" {
				t.Errorf("result = %+v", r)
			}
			readOnlyHere(t, s)
			h = doctorOf(t, s)
			wantHealth(t, h, true)
			r = resultOf(t, h, tc.code)
			wantHolds(t, "fix", r.Fix, tc.readOnlyFix)
		})
	}
}

func TestDoctorAcrossStores(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	far := initStore(t, s, "far", "")
	commitDocs(t, s, st, map[string]string{rowPath(t, idA): "order: \"a0\"\nrelated: [\"" + idC + "\"]\n", "copies/" + idB + "-other.md": "x"})
	commitDocs(t, s, far, map[string]string{idC + "-x.md": "x", rowPath(t, idC): "order: \"a0\"\n", idB + "-y.md": "x", rowPath(t, idB): "order: \"a1\"\n"})
	h := doctorOf(t, s)
	wantCodes(t, h, CheckInterruptedMove)
	if len(h.Machine) != 1 {
		t.Errorf("the move is not among the machine's results: %+v", h)
	}
	r := resultOf(t, h, CheckInterruptedMove)
	wantHolds(t, "problem", r.Problem, idB, "far:y", "scratch:copies/other", "scratch:notes/other")
	wantHolds(t, "fix", r.Fix, "ask the user which copy to keep", "kb delete far:y --force", "kb delete scratch:notes/other --force")

	// An invalid config does not hide the ids a store holds.
	commitDocs(t, s, far, map[string]string{"config.cue": declared + "later: 1\n"})
	wantCodes(t, doctorOf(t, s), CheckInterruptedMove, "STORE_CONFIG_INVALID")
	// Without a kind they are not known, and none is said to be absent.
	commitDocs(t, s, far, map[string]string{"config.cue": gone})
	wantCodes(t, doctorOf(t, s), CheckDuplicateID, CheckIncomplete, "STORE_CONFIG_MISSING")

	hide(t, s, far)
	before := snapshot(t, s.layout)
	h = doctorOf(t, s)
	wantCodes(t, h, "STORE_UNREADABLE", CheckIncomplete, CheckDuplicateID)
	wantHealth(t, h, false)
	r = resultOf(t, h, CheckIncomplete)
	wantHolds(t, "problem", r.Problem, "far")
	if strings.Contains(r.Fix, "remove") || r.Subject != "" {
		t.Errorf("result = %+v", r)
	}
	if r := resultOf(t, h, "STORE_UNREADABLE"); r.Subject != "far" || r.Level != LevelError {
		t.Errorf("result = %+v", r)
	}
	wantUnchanged(t, s, before)
}

func TestDoctorFindsALostBlob(t *testing.T) {
	t.Parallel()
	for _, file := range []string{planFile, rowPath(t, idA)} {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		loseObject(t, s.layout.repoDir(st.repoKey), "main:scratch/"+file)
		h := doctorOf(t, s)
		wantCodes(t, h, "STORE_UNREADABLE")
		wantHolds(t, "fix", resultOf(t, h, "STORE_UNREADABLE").Fix, s.layout.repoDir(st.repoKey))
	}
}

// withoutGit returns s as it is on a machine with no git.
func withoutGit(t *testing.T, s *Stores) *Stores {
	t.Helper()
	out, err := New(Options{Kind: testKind, Layout: s.layout, Settings: s.settings, Host: "laptop", PID: 42, Now: s.now})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDoctorWithoutGit(t *testing.T) {
	t.Parallel()
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	initStore(t, s, "far", "")
	checkOut(t, s, "plan")
	bare := withoutGit(t, s)
	h := doctorOf(t, bare)
	wantCodes(t, h, "GIT_UNAVAILABLE")
	wantHealth(t, h, false)
	bare.settings.Identity = gitcli.Identity{}
	wantCodes(t, doctorOf(t, bare), "GIT_UNAVAILABLE")

	bare.settings.LockAgeWarning = new(time.Hour)
	bare.now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	wantCodes(t, doctorOf(t, bare), "GIT_UNAVAILABLE", CheckOldCheckout)
}

func TestDoctorIdentity(t *testing.T) {
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	far := initStore(t, s, "far", "")
	s.settings.Identity = gitcli.Identity{}
	saveSettings(t, s, "far", func(set *StoreSettings) { set.Identity = testIdentity })
	h := doctorOf(t, s)
	wantCodes(t, h, "CONFIG_INVALID")
	wantHealth(t, h, false)
	r := resultOf(t, h, "CONFIG_INVALID")
	wantHolds(t, "fix", r.Fix, "kb config set author.name <name>", "stores.scratch.author")
	if r.Subject != "scratch" {
		t.Errorf("subject = %q", r.Subject)
	}
	readOnlyHere(t, s)
	if _, err := s.Forget(t.Context(), far.Name); err != nil {
		t.Fatal(err)
	}
	wantCodes(t, doctorOf(t, s))
	if _, err := s.Forget(t.Context(), "scratch"); err != nil {
		t.Fatal(err)
	}
	h = doctorOf(t, s)
	wantHealth(t, h, false)
	r = resultOf(t, h, "CONFIG_INVALID")
	wantHolds(t, "fix", r.Fix, "kb config set author.email <email>")
	if strings.Contains(r.Fix, "stores.") || r.Subject != "" {
		t.Errorf("result = %+v", r)
	}

	config := writeTemp(t, "[user\n")
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	broken := openStores(t, s.layout, Settings{})
	wantHolds(t, "problem", resultOf(t, doctorOf(t, broken), CheckIncomplete).Problem, "the commit identity")
}

func TestDoctorStateVersion(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	writeFile(t, s.layout.registryFile(), "not cue {")
	hide(t, s, st)
	for content, want := range map[string]string{strconv.Itoa(s.supportedVersion() + 1): "UPGRADE_REQUIRED", "x": "CONFIG_INVALID"} {
		writeFile(t, s.layout.versionFile(), content)
		h := doctorOf(t, s)
		wantCodes(t, h, want)
		wantHealth(t, h, false)
		wantCodes(t, doctorOf(t, withoutGit(t, s)), want, "GIT_UNAVAILABLE")
	}
	chmod(t, s.layout.versionFile(), 0)
	h := doctorOf(t, s)
	wantCodes(t, h, "CONFIG_INVALID")
	wantHolds(t, "fix", h.Machine[0].Fix, "make the file at "+s.layout.versionFile()+" readable")
}

func TestDoctorOlderStateIsNoFinding(t *testing.T) {
	t.Parallel()
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	s.migrations = append(s.migrations, func(context.Context, Layout) error { return errors.New("doctor migrated the state") })
	before := snapshot(t, s.layout)
	wantCodes(t, doctorOf(t, s))
	wantUnchanged(t, s, before)
}

func TestDoctorRegistry(t *testing.T) {
	t.Parallel()
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	corruptIndex(t, s, 0)
	writeFile(t, s.layout.registryFile(), "stores: 5\n")
	s.settings.Identity = gitcli.Identity{}
	h := doctorOf(t, s)
	wantCodes(t, h, "CONFIG_INVALID", CheckIndexCorrupt)
	wantHealth(t, h, false)

	chmod(t, s.layout.registryFile(), 0)
	h = doctorOf(t, s)
	wantCodes(t, h, "CONFIG_INVALID", CheckIndexCorrupt)
	wantHealth(t, h, false)
	wantHolds(t, "fix", resultOf(t, h, "CONFIG_INVALID").Fix, "make the file at "+s.layout.registryFile()+" readable")
}

func TestDoctorIndex(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*testing.T, *Stores){
		"not a database":      func(t *testing.T, s *Stores) { corruptIndex(t, s, 0) },
		"found by the check":  func(t *testing.T, s *Stores) { sqlExec(t, s, `DELETE FROM fts_data WHERE id > 10`) },
		"damaged after start": func(t *testing.T, s *Stores) { corruptIndex(t, s, 4096) },
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := doctorStore(t, docformat.PolicyExclusive)
			change(t, s)
			before := snapshot(t, s.layout)
			h := doctorOf(t, s)
			wantCodes(t, h, CheckIndexCorrupt)
			wantHealth(t, h, true)
			wantUnchanged(t, s, before)
			if r := resultOf(t, h, CheckIndexCorrupt); r.Fix != "run kb reindex" {
				t.Errorf("fix = %q", r.Fix)
			}
			if _, err := s.Reindex(t.Context()); err != nil {
				t.Fatal(err)
			}
			wantCodes(t, doctorOf(t, s))
		})
	}
	t.Run("newer", func(t *testing.T) {
		s, _ := doctorStore(t, docformat.PolicyExclusive)
		sqlExec(t, s, `PRAGMA user_version=99`)
		h := doctorOf(t, s)
		wantCodes(t, h, "UPGRADE_REQUIRED")
		wantHealth(t, h, false)
	})
	t.Run("missing and empty", func(t *testing.T) {
		s, _ := doctorStore(t, docformat.PolicyExclusive)
		if err := os.Remove(s.layout.indexFile()); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			before := snapshot(t, s.layout)
			wantCodes(t, doctorOf(t, s))
			wantUnchanged(t, s, before)
			writeFile(t, s.layout.indexFile(), "")
		}
	})
	t.Run("failures", func(t *testing.T) {
		s, _ := doctorStore(t, docformat.PolicyExclusive)
		for code, err := range map[string]error{
			CheckIndexFilesystem: fmt.Errorf("docindex: %w: NFS", docindex.ErrFilesystem), CheckIncomplete: errors.New("database is locked"),
		} {
			s.checkIndex = func(context.Context, string) error { return err }
			h := doctorOf(t, s)
			wantCodes(t, h, code)
			wantHealth(t, h, code == CheckIncomplete)
		}
	})
}

func TestDoctorStatePaths(t *testing.T) {
	t.Parallel()
	l := func(s *Stores) Layout { return s.layout }
	for name, tc := range map[string]struct {
		// change returns the path that is to be reported, or none.
		change func(t *testing.T, s *Stores, st Store) string
		agent  bool
	}{
		"layout lock": {change: func(t *testing.T, s *Stores, _ Store) string {
			chmod(t, l(s).layoutLock(), 0o400)
			return l(s).layoutLock()
		}},
		"store lock": {change: func(t *testing.T, s *Stores, st Store) string {
			chmod(t, l(s).repoLock(st.repoKey), 0o400)
			return l(s).repoLock(st.repoKey)
		}},
		"index": {change: func(t *testing.T, s *Stores, _ Store) string {
			chmod(t, l(s).indexFile(), 0o400)
			return l(s).indexFile()
		}},
		"side file": {change: func(t *testing.T, s *Stores, _ Store) string {
			p := l(s).indexFile() + "-shm"
			writeFile(t, p, "x")
			chmod(t, p, 0o400)
			return p
		}},
		"state directory": {change: func(t *testing.T, s *Stores, _ Store) string {
			chmod(t, l(s).State, 0o500)
			return l(s).State
		}},
		"locks directory with every lock": {change: func(t *testing.T, s *Stores, _ Store) string {
			chmod(t, l(s).locksDir(), 0o500)
			return ""
		}},
		"locks directory without a lock": {change: func(t *testing.T, s *Stores, st Store) string {
			if err := os.Remove(l(s).repoLock(st.repoKey)); err != nil {
				t.Fatal(err)
			}
			chmod(t, l(s).locksDir(), 0o500)
			return l(s).locksDir()
		}},
		"lock of a forgotten store": {change: func(t *testing.T, s *Stores, _ Store) string {
			other := initStore(t, s, "other", "")
			body(t, s, "plan")
			if _, err := s.Forget(t.Context(), "other"); err != nil {
				t.Fatal(err)
			}
			chmod(t, l(s).repoLock(other.repoKey), 0o400)
			return ""
		}},
		"checkouts": {agent: true, change: func(t *testing.T, s *Stores, _ Store) string {
			checkOut(t, s, "plan")
			chmod(t, l(s).copiesRoot(), 0o500)
			return l(s).copiesRoot()
		}},
		"agent root that does not exist": {agent: true, change: func(t *testing.T, s *Stores, _ Store) string {
			parent := filepath.Dir(l(s).AgentRoot)
			chmod(t, parent, 0o500)
			return parent
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, st := doctorStore(t, docformat.PolicyExclusive)
			want := tc.change(t, s, st)
			before := snapshot(t, s.layout)
			h := doctorOf(t, s)
			wantUnchanged(t, s, before)
			if want == "" {
				wantCodes(t, h)
				return
			}
			code := CodeStateUnwritable.String()
			if tc.agent {
				code = CodeAgentRootUnwritable.String()
			}
			wantCodes(t, h, code)
			wantHealth(t, h, false)
			r := resultOf(t, h, code)
			wantHolds(t, "problem", r.Problem, want+",")
			mend := "make " + want + " writable"
			if name == "agent root that does not exist" {
				mend = "create " + l(s).AgentRoot + ", writable"
			}
			wantHolds(t, "fix", r.Fix, mend, "sandbox")
		})
	}
}

// wantInOrder asserts that fix holds each part, after the one before it.
func wantInOrder(t *testing.T, fix string, parts ...string) {
	t.Helper()
	rest := fix
	for _, part := range parts {
		_, after, found := strings.Cut(rest, part)
		if !found {
			t.Errorf("fix = %q, want %q, in order", fix, parts)
			return
		}
		rest = after
	}
}

// storeDirs is the directories of a store that a check judges, by what they are.
// Each that a command has not made yet is made.
func storeDirs(t *testing.T, s *Stores, st Store) map[string]string {
	t.Helper()
	l := s.layout
	dirs := map[string]string{
		"objects": filepath.Join(l.repoDir(st.repoKey), "objects"), "refs": filepath.Join(l.repoDir(st.repoKey), "refs"),
		"locks":   filepath.Join(l.repoDir(st.repoKey), "refs", "locks", st.Name),
		"records": l.recordsDir(st.Key), "claims": l.claimsDir(st.Key),
		"staged rebase": l.stagedDir(st.Key, "x"), "scratch": filepath.Join(l.scratchDir(st.Key), "x"),
		"checkouts": filepath.Join(l.copiesRoot(), st.Key), "checkout": filepath.Join(l.copiesRoot(), st.Key, idA, "x"),
		"config checkout": filepath.Join(l.copiesRoot(), st.Key, configSubject, "x"),
		"reads":           filepath.Join(l.readsDir(st.Key), idA),
	}
	loose, err := filepath.Glob(filepath.Join(dirs["objects"], "[0-9a-f][0-9a-f]"))
	if err != nil || len(loose) == 0 {
		t.Fatalf("loose objects: %v, %v", loose, err)
	}
	dirs["fan-out"] = loose[0]
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dirs
}

func TestDoctorStoreDirectories(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	dirs := storeDirs(t, s, st)
	wantCodes(t, doctorOf(t, s))
	agent := map[string]bool{"checkouts": true, "checkout": true, "config checkout": true, "reads": true}
	for _, name := range sortedKeys(dirs) {
		t.Run(name, func(t *testing.T) {
			dir := dirs[name]
			chmod(t, dir, 0o500)
			setReadOnly(t, s, "scratch", false)
			before := snapshot(t, s.layout)
			h := doctorOf(t, s)
			wantUnchanged(t, s, before)
			code := CheckStoreUnwritable
			if agent[name] {
				code = CodeAgentRootUnwritable.String()
			}
			wantCodes(t, h, code)
			wantHealth(t, h, false)
			r := resultOf(t, h, code)
			wantHolds(t, "problem", r.Problem, dir+",")
			wantHolds(t, "fix", r.Fix, "make "+dir+" writable", "sandbox")
			if r.Subject != "scratch" || len(h.Machine) != 0 {
				t.Errorf("health = %+v", h)
			}

			// A store that is only read here still needs where reads are copied to.
			readOnlyHere(t, s)
			if name == "reads" {
				wantCodes(t, doctorOf(t, s), code)
			} else {
				wantCodes(t, doctorOf(t, s))
			}
		})
	}
}

func TestDoctorDirectoryOfSeveralStores(t *testing.T) {
	t.Parallel()
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	initStore(t, s, "other", "")
	body(t, s, "plan")
	shared := filepath.Join(s.layout.State, "stores")
	if err := os.RemoveAll(shared); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	chmod(t, shared, 0o500)
	h := doctorOf(t, s)
	wantCodes(t, h, CheckStoreUnwritable)
	if len(h.Machine) != 1 || h.Machine[0].Subject != "" {
		t.Errorf("machine = %+v", h.Machine)
	}
	wantHolds(t, "fix", h.Machine[0].Fix, "make "+shared+" writable")
}

func TestDoctorDirectoryThatCannotBeListed(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	dir := filepath.Dir(storeDirs(t, s, st)["reads"])
	chmod(t, dir, 0o300)
	h := doctorOf(t, s)
	wantCodes(t, h, CheckIncomplete)
	r := resultOf(t, h, CheckIncomplete)
	wantHolds(t, "problem", r.Problem, dir, "permission denied")
	if r.Subject != "scratch" || strings.Contains(r.Fix, "writable") {
		t.Errorf("result = %+v", r)
	}

	// One that cannot be written either is only that.
	chmod(t, dir, 0o100)
	wantCodes(t, doctorOf(t, s), CodeAgentRootUnwritable.String())
}

func TestDoctorMissingRepositoryIsNotUnwritable(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	if err := os.RemoveAll(s.layout.repoDir(st.repoKey)); err != nil {
		t.Fatal(err)
	}
	chmod(t, s.layout.reposDir(), 0o500)
	wantCodes(t, doctorOf(t, s), "STORE_UNREADABLE")
	// What the repository is not needed for is still judged.
	storeClaims := s.layout.claimsDir(st.Key)
	if err := os.MkdirAll(storeClaims, 0o700); err != nil {
		t.Fatal(err)
	}
	chmod(t, storeClaims, 0o500)
	wantCodes(t, doctorOf(t, s), "STORE_UNREADABLE", CheckStoreUnwritable)
}

// aged is a store read two days on, with a warning after one.
func aged(t *testing.T, policy docformat.Policy) (*Stores, Store) {
	t.Helper()
	return (&backend{}).aged(t, policy)
}

func (b *backend) aged(t *testing.T, policy docformat.Policy) (*Stores, Store) {
	t.Helper()
	s, st := b.doctorStore(t, policy)
	s.settings.LockAgeWarning = new(24 * time.Hour)
	return s, st
}

func later(s *Stores) { s.now = func() time.Time { return time.Now().Add(48 * time.Hour) } }

func TestDoctorOldLocks(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.aged(t, docformat.PolicyExclusive)
		lockElsewhere(t, s, st, idA)
		dir := hostDir(t, s, st)
		seconds, err := strconv.ParseInt(gittest.Run(t, dir, "log", "-1", "--format=%ct", lockRef(st, idA)), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		// A hosted lock's age is read by the host's clock.
		after := func(d time.Duration) {
			s.now = func() time.Time { return time.Unix(seconds, 0).Add(d) }
			if b.host != nil {
				b.host.repo(st.Repo.Owner).SetClock(s.now)
			}
		}
		after(24 * time.Hour)
		wantCodes(t, doctorOf(t, s))
		after(48 * time.Hour)
		h := doctorOf(t, s)
		wantCodes(t, h, CheckOldLock)
		wantHealth(t, h, true)
		r := resultOf(t, h, CheckOldLock)
		wantHolds(t, "problem", r.Problem, "Bob", "desktop", "2d")
		wantHolds(t, "fix", r.Fix, "report it to the user", "only the user decides whether to force-release")
		if r.Subject != "scratch:notes/plan" || strings.Contains(r.Problem, "no document") {
			t.Errorf("result = %+v", r)
		}

		forceRelease(t, s, st, idA)
		lockElsewhere(t, s, st, idC)
		r = resultOf(t, doctorOf(t, s), CheckOldLock)
		wantHolds(t, "problem", r.Problem, "names no document")
		wantHolds(t, "fix", r.Fix, "run kb lock release "+idC+" --force")
		if r.Subject != "scratch:"+idC {
			t.Errorf("subject = %q", r.Subject)
		}
		forceRelease(t, s, st, idC)

		commit := gittest.RunInput(t, dir, "garbage", "commit-tree", gittest.RunInput(t, dir, "", "mktree"))
		gittest.Run(t, dir, "update-ref", lockRef(st, idA), commit)
		wantHolds(t, "problem", resultOf(t, doctorOf(t, s), CheckOldLock).Problem, "not valid JSON")

		s.settings.LockAgeWarning = new(time.Duration(0))
		wantCodes(t, doctorOf(t, s))
	})
}

func TestDoctorOldCheckouts(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			s, _ := b.aged(t, policy)
			co := checkOut(t, s, "plan")
			later(s)
			h := doctorOf(t, s)
			wantCodes(t, h, CheckOldCheckout)
			r := resultOf(t, h, CheckOldCheckout)
			wantHolds(t, "problem", r.Problem, co.Path, "2d")
			wantHolds(t, "fix", r.Fix, "only the user decides", "run kb checkin "+co.Path, "run kb discard "+co.Path)
			if held := strings.Contains(r.Problem, "Ann Author on laptop"); held != (policy == docformat.PolicyExclusive) || r.Subject != "scratch:notes/plan" {
				t.Errorf("%s: result = %+v", policy, r)
			}
			s.settings.LockAgeWarning = new(time.Duration(0))
			wantCodes(t, doctorOf(t, s))
		}
	})
}

func TestDoctorDefaultLockAge(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		lockElsewhere(t, s, st, idB)
		seconds, err := strconv.ParseInt(gittest.Run(t, hostDir(t, s, st), "log", "-1", "--format=%ct", lockRef(st, idB)), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		locked := time.Unix(seconds, 0)
		at := func(d time.Duration) {
			s.now = func() time.Time { return locked.Add(d) }
			if b.host != nil {
				b.host.repo(st.Repo.Owner).SetClock(s.now)
			}
		}
		at(0)
		checkOut(t, s, "plan")
		at(DefaultLockAgeWarning - time.Hour)
		wantCodes(t, doctorOf(t, s))
		at(DefaultLockAgeWarning + time.Hour)
		wantCodes(t, doctorOf(t, s), CheckOldLock, CheckOldCheckout)
		s.settings.LockAgeWarning = new(48 * time.Hour)
		wantCodes(t, doctorOf(t, s))
		at(49 * time.Hour)
		wantCodes(t, doctorOf(t, s), CheckOldLock, CheckOldCheckout)
		s.settings.LockAgeWarning = new(time.Duration(0))
		wantCodes(t, doctorOf(t, s))
	})
}

func TestDoctorOldConfigCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _ := b.aged(t, docformat.PolicyReadonly)
		co, err := s.CheckoutConfig(t.Context(), "scratch")
		if err != nil {
			t.Fatal(err)
		}
		later(s)
		r := resultOf(t, doctorOf(t, s), CheckOldCheckout)
		wantHolds(t, "problem", r.Problem, co.Path)
		if r.Subject != "scratch:config.cue" || strings.Contains(r.Fix, "policy") {
			t.Errorf("result = %+v", r)
		}
	})
}

func TestDoctorStaleCheckouts(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.aged(t, docformat.PolicyExclusive)
		s.settings.LockAgeWarning = new(time.Duration(0))
		co := checkOut(t, s, "plan")
		forceRelease(t, s, st, idA)
		r := resultOf(t, doctorOf(t, s), CheckStaleCheckout)
		wantHolds(t, "problem", r.Problem, co.Path)
		wantHolds(t, "fix", r.Fix, "run kb diff "+co.Path, "run kb get scratch:notes/plan", "run kb checkout scratch:notes/plan", "then run kb discard "+co.Path)

		// Another holder's old lock is a result of its own.
		s.settings.LockAgeWarning = new(time.Hour)
		lockElsewhere(t, s, st, idA)
		later(s)
		wantCodes(t, doctorOf(t, s), CheckStaleCheckout, CheckOldLock)

		// What the host would say of the lock is not known.
		s.hook(hooks{readLock: func() error { return errors.New("unreachable") }})
		wantCodes(t, doctorOf(t, s), CheckOldCheckout, CheckIncomplete)
	})
}

func TestDoctorStaleNewDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.aged(t, docformat.PolicyExclusive)
		co, err := s.Create(t.Context(), "scratch:notes/fresh")
		if err != nil {
			t.Fatal(err)
		}
		later(s)
		// Its lock names no document, but the checkout holds it.
		wantCodes(t, doctorOf(t, s), CheckOldCheckout)
		forceRelease(t, s, st, co.ID)
		r := resultOf(t, doctorOf(t, s), CheckStaleCheckout)
		wantHolds(t, "fix", r.Fix, "create the document again with that text", "then run kb discard")
		if r.Subject != "scratch:"+co.ID || strings.Contains(r.Fix, "kb get") {
			t.Errorf("result = %+v", r)
		}
	})
}

func TestDoctorUnfinishedCheckouts(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.aged(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		recs, err := s.records(st.Key)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.save(&checkout{st: st, rec: recs[0], dir: filepath.Dir(co.Path)}, func(r *record) { r.Base, r.BaseDir = "", "" }); err != nil {
			t.Fatal(err)
		}
		later(s)
		for _, code := range []string{CheckOldCheckout, CheckStaleCheckout} {
			h := doctorOf(t, s)
			wantCodes(t, h, code)
			r := resultOf(t, h, code)
			wantHolds(t, "problem", r.Problem, filepath.Dir(co.Path), "not whole")
			wantHolds(t, "fix", r.Fix, "run kb discard "+filepath.Dir(co.Path))
			for _, other := range []string{"checkin", "diff", "kb checkout", "check it in"} {
				if strings.Contains(r.Fix, other) {
					t.Errorf("fix = %q, want only discard", r.Fix)
				}
			}
			forceRelease(t, s, st, idA)
		}
	})
}

// An enclosing repository answers for a store whose own is gone, and has none of
// its locks. The checkout's edit must not be given up for that.
func TestDoctorDoesNotAskAnotherRepositoryForLocks(t *testing.T) {
	t.Parallel()
	s, st := aged(t, docformat.PolicyExclusive)
	checkOut(t, s, "plan")
	later(s)
	hide(t, s, st)
	if err := os.Mkdir(s.layout.repoDir(st.repoKey), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, s.layout.Data, "init", "--quiet")
	gittest.Run(t, s.layout.Data, "-c", "user.name=a", "-c", "user.email=b@example.com", "commit", "--quiet", "--allow-empty", "-m", "x")
	wantCodes(t, doctorOf(t, s), "STORE_UNREADABLE", CheckOldCheckout)
}

func TestDoctorBadRecordHidesNoOther(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.aged(t, docformat.PolicyExclusive)
		checkOut(t, s, "plan")
		later(s)
		writeFile(t, s.layout.recordFile(st.Key, idB+"-abcd"), "{")
		h := doctorOf(t, s)
		wantCodes(t, h, CheckIncomplete, CheckOldCheckout)
		wantHolds(t, "problem", resultOf(t, h, CheckIncomplete).Problem, idB+"-abcd")
	})
}

func TestDoctorLeavesOutAStoreForgottenMeanwhile(t *testing.T) {
	t.Parallel()
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	initStore(t, s, "zeta", "")
	done := false
	racing := openTraced(t, s.layout, s.settings, func(githost.Event) {
		if !done {
			done = true
			if _, err := s.Forget(t.Context(), "zeta"); err != nil {
				t.Error(err)
			}
		}
	})
	h := doctorOf(t, racing)
	if done {
		wantCodes(t, h)
	}
	if !done || len(h.Stores) != 1 || h.Stores[0].Store.Name != "scratch" {
		t.Errorf("forgot %v, stores = %+v", done, h.Stores)
	}
}

func TestDoctorEndsWithItsContext(t *testing.T) {
	t.Parallel()
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	ctx, cancel := context.WithCancel(t.Context())
	racing := openTraced(t, s.layout, s.settings, func(githost.Event) { cancel() })
	for _, st := range []*Stores{racing, s} {
		h, err := st.Doctor(ctx)
		if !errors.Is(err, context.Canceled) || len(h.Results()) > 0 || fault.Payload(err).Code == "UNHEALTHY" {
			t.Errorf("Doctor = %+v, %v", h, err)
		}
	}
}

// A tool with few commands gets fixes that name none.
func TestDoctorWithNoVocabulary(t *testing.T) {
	t.Parallel()
	s, st := aged(t, docformat.PolicyExclusive)
	s.settings.Vocabulary = Vocabulary{}
	checkOut(t, s, "plan")
	lockElsewhere(t, s, st, idC)
	later(s)
	corruptIndex(t, s, 0)
	commitDocs(t, s, st, map[string]string{"loose.md": "x", rowPath(t, idB): "order: \"a0\"\nstatus: \"lost\"\nrelated: [\"" + idC + "\"]\n"})
	for _, r := range doctorOf(t, s).Results() {
		if strings.Contains(r.Fix, "run  ") || strings.Contains(r.Fix, "kb ") {
			t.Errorf("fix = %q", r.Fix)
		}
	}
}

// takeClaim gives a checkout's claim to another checkout of the store.
func takeClaim(t *testing.T, s *Stores, st Store, claim string, by Checkout) {
	t.Helper()
	writeFile(t, s.layout.claimFile(st.Key, claim), by.ID+"-"+by.Ckid+"\n")
}

func TestDoctorCheckoutsThatLostTheirClaim(t *testing.T) {
	t.Parallel()
	s, st := aged(t, docformat.PolicyOptimistic)
	plan, other := checkOut(t, s, "plan"), checkOut(t, s, "other")
	takeClaim(t, s, st, idA, other)
	for _, stores := range []*Stores{s, withoutGit(t, s)} {
		r := resultOf(t, doctorOf(t, stores), CheckStaleCheckout)
		wantHolds(t, "fix", r.Fix, "run kb diff "+plan.Path, "run kb get scratch:notes/plan")
	}
	if _, err := s.Discard(t.Context(), plan.Path); err != nil {
		t.Fatal(err)
	}

	config, err := s.CheckoutConfig(t.Context(), "scratch")
	if err != nil {
		t.Fatal(err)
	}
	takeClaim(t, s, st, configClaim, other)
	r := resultOf(t, doctorOf(t, s), CheckStaleCheckout)
	wantHolds(t, "fix", r.Fix, "run kb diff "+config.Path, "run kb store config checkout scratch", "then run kb discard "+config.Path)

	// A claim that cannot be read leaves the checkout live.
	if err := os.Remove(s.layout.claimFile(st.Key, configClaim)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.layout.claimFile(st.Key, configClaim), 0o700); err != nil {
		t.Fatal(err)
	}
	wantCodes(t, doctorOf(t, s), CheckIncomplete)
}

func TestDoctorStaleUnregisteredCheckout(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{"loose.md": "x"})
	forceRelease(t, s, st, checkOut(t, s, "scratch:loose").ID)
	r := resultOf(t, doctorOf(t, s), CheckStaleCheckout)
	wantHolds(t, "fix", r.Fix, "run kb get scratch:loose", "run kb checkout scratch:loose")
}

// Committed text that would break a result's line, or reorder it, is quoted, and
// no command names a document by it.
func TestDoctorQuotesCommittedText(t *testing.T) {
	t.Parallel()
	const loose = "notes/a\u202eb.md"
	quoted := `"notes/a\u202eb.md"`

	t.Run("lock holder", func(t *testing.T) {
		s, st := aged(t, docformat.PolicyExclusive)
		dir := s.layout.repoDir(st.repoKey)
		hold := func(holder, host string) {
			message, err := json.Marshal(map[string]any{"v": 1, "kind": "checkout", "holder": holder, "host": host, "pid": 7})
			if err != nil {
				t.Fatal(err)
			}
			commit := gittest.RunInput(t, dir, string(message), "commit-tree", gittest.RunInput(t, dir, "", "mktree"))
			gittest.Run(t, dir, "update-ref", lockRef(st, idA), commit)
		}
		later(s)
		hold("Bob\nx\u2028y", "desk\u202etop")
		wantHolds(t, "problem", resultOf(t, doctorOf(t, s), CheckOldLock).Problem, `held by "Bob\nx\u2028y" on "desk\u202etop"`)
		hold("Zoë דוד", "büro")
		wantHolds(t, "problem", resultOf(t, doctorOf(t, s), CheckOldLock).Problem, "held by Zoë דוד on büro")
	})
	t.Run("lock ref", func(t *testing.T) {
		s, st := aged(t, docformat.PolicyExclusive)
		lockElsewhere(t, s, st, "a\u202eb")
		later(s)
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckOldLock).Fix, `refs/locks/scratch/"a\u202eb" `)
	})
	t.Run("accepted value", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{
			"config.cue":    configWith("scratch", docformat.PolicyExclusive, `status: {type: "enum", values: ["x\ny", "ok"]}`),
			rowPath(t, idA): "order: \"a0\"\nstatus: \"lost\"\n",
		})
		wantHolds(t, "problem", resultOf(t, doctorOf(t, s), "SCHEMA_INVALID").Problem, `want one of "x\ny", ok`)
	})
	t.Run("registered document", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"no\u202etes/" + idC + "-third.md": "x"})
		h := doctorOf(t, s)
		wantCodes(t, h, CheckBadDirectoryName, CheckRowMissing)
		r := resultOf(t, h, CheckRowMissing)
		if r.Subject != `scratch:"no\u202etes/`+idC+`-third.md"` {
			t.Errorf("subject = %s", r.Subject)
		}
		wantHolds(t, "fix", r.Fix, "run kb order "+idC)
		if _, err := s.Order(t.Context(), Input{Text: idC}, Place{Rank: RankLast}); err != nil {
			t.Fatal(err)
		}
		wantCodes(t, doctorOf(t, s), CheckBadDirectoryName)
	})
	t.Run("unregistered document", func(t *testing.T) {
		s, st := aged(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{loose: "x"})
		r := resultOf(t, doctorOf(t, s), "UNREGISTERED")
		if r.Subject != "scratch:"+quoted {
			t.Errorf("subject = %s", r.Subject)
		}
		wantHolds(t, "fix", r.Fix, "ask the user to rename it with git", "then run kb checkout <new address>")

		co := checkOut(t, s, "scratch:"+strings.TrimSuffix(loose, ".md"))
		dir := filepath.Dir(co.Path)
		later(s)
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckOldCheckout).Fix, "run kb checkin "+dir, "run kb discard "+dir)
		if _, err := s.Discard(t.Context(), dir); err != nil {
			t.Error(err)
		}
	})
	t.Run("stale checkout", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyOptimistic)
		commitDocs(t, s, st, map[string]string{loose: "x"})
		input := "scratch:" + strings.TrimSuffix(loose, ".md")
		co := checkOut(t, s, input)
		takeClaim(t, s, st, pathClaim(loose), checkOut(t, s, "other"))
		dir := filepath.Dir(co.Path)
		const again = "then run kb checkout <new address>"
		stale := func(s *Stores) string {
			t.Helper()
			fix := resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
			wantHolds(t, "fix", fix, "run kb diff "+dir, "run kb discard "+dir)
			for _, bad := range []string{"kb get", "kb checkout scratch", "kb checkout " + co.ID} {
				if strings.Contains(fix, bad) {
					t.Errorf("fix = %q, want no %q", fix, bad)
				}
			}
			return fix
		}
		for _, stores := range []*Stores{s, withoutGit(t, s)} {
			wantHolds(t, "fix", stale(stores), "ask the user to rename scratch:"+quoted+" with git", again)
		}

		// The edit goes to another checkout of the document, whatever its name.
		if err := os.Remove(s.layout.claimFile(st.Key, pathClaim(loose))); err != nil {
			t.Fatal(err)
		}
		next := checkOut(t, s, input)
		fix := stale(s)
		wantHolds(t, "fix", fix, "apply the edit to that copy, then run kb checkin "+filepath.Dir(next.Path))
		if strings.Contains(fix, "rename") {
			t.Errorf("fix = %q, want no rename", fix)
		}
		unfinish(t, s, st, next)
		wantHolds(t, "fix", stale(s), "if this session holds it, run kb discard "+filepath.Dir(next.Path)+", then ask the user to rename", again)
	})
}

func TestDoctorOfAHostedStore(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	s.settings.Vocabulary = kbVocabulary
	s.settings.LockAgeWarning = new(24 * time.Hour)
	st := b.init(t, s, "web", "")
	commitDocs(t, s, st, map[string]string{"pic.png": "x"})
	lockElsewhere(t, s, st, idA)
	later(s)
	h := doctorOf(t, s)
	// The stray file is on the host, and so is the lock.
	wantCodes(t, h, CheckOwnerlessFile, CheckOldLock)
}

func TestDoctorOfADamagedSyncRecord(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	st := b.init(t, s, "web", "")
	file := s.layout.syncFile(st.repoKey)
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := doctorOf(t, s)
	wantCodes(t, h, "CONFIG_INVALID")
	r := resultOf(t, h, "CONFIG_INVALID")
	if r.Level != LevelError || r.Subject != st.AddressName {
		t.Errorf("result = %+v, want an error of store %s", r, st.AddressName)
	}
	wantHolds(t, "problem", r.Problem, file)
	wantHolds(t, "fix", r.Fix, "delete "+file)
}

func TestDoctorLockThatNoCommandCanName(t *testing.T) {
	t.Parallel()
	s, st := aged(t, docformat.PolicyExclusive)
	lockElsewhere(t, s, st, "odd")
	later(s)
	r := resultOf(t, doctorOf(t, s), CheckOldLock)
	wantHolds(t, "fix", r.Fix, "deleting the ref refs/locks/scratch/odd with git")
	if strings.Contains(r.Fix, "kb ") {
		t.Errorf("fix = %q", r.Fix)
	}
}

func TestDoctorSeveralEqualOrderKeys(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{
		"notes/" + idC + "-third.md": "x", rowPath(t, idC): "order: \"a0\"\n", rowPath(t, idB): "order: \"a0\"\n",
	})
	fix := resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix
	wantHolds(t, "fix", fix, "order these documents again, one at a time", "for scratch:notes/other, run kb order --after scratch:notes/plan scratch:notes/other",
		"for scratch:notes/third, run kb order --after scratch:notes/other scratch:notes/third")
	if strings.Contains(fix, "for scratch:notes/plan") {
		t.Errorf("fix = %q, want the first document kept", fix)
	}
}

// Running the order commands of the fixes as printed clears the results, and
// keeps the documents in the order they were listed in.
func TestDoctorOrderFixesClear(t *testing.T) {
	t.Parallel()
	order := regexp.MustCompile(`kb order (?:--after ([\w:/-]+) ([\w:/-]+)|([\w:/-]+) --last)`)
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, tc := range map[string]struct {
			keys     map[string]string
			commands int
		}{
			"two equal keys":   {map[string]string{"a": "a0", "b": "a0", "c": "a1"}, 1},
			"three equal keys": {map[string]string{"a": "a0", "b": "a0", "c": "a0", "d": "a1"}, 2},
			"no valid keys":    {map[string]string{"a": "", "b": "!", "c": "", "d": "a0"}, 3},
		} {
			t.Run(name, func(t *testing.T) {
				s, _, _ := b.orderStore(t, tc.keys)
				before := listed(t, s)
				commands := 0
				for _, r := range doctorOf(t, s).Results() {
					for _, m := range order.FindAllStringSubmatch(r.Fix, -1) {
						commands++
						doc, place := m[3], Place{Rank: RankLast}
						if m[1] != "" {
							doc, place = m[2], Place{Rank: RankAfter, Target: Input{Text: m[1]}}
						}
						if _, err := s.Order(t.Context(), Input{Text: doc}, place); err != nil {
							t.Fatalf("%s: %v", m[0], err)
						}
					}
				}
				if commands != tc.commands {
					t.Errorf("%d commands, want %d", commands, tc.commands)
				}
				wantCodes(t, doctorOf(t, s))
				if after := listed(t, s); !slices.Equal(after, before) {
					t.Errorf("listed = %v, want %v", after, before)
				}
			})
		}
	})
}

func TestDoctorOrderFixesWithoutAPosition(t *testing.T) {
	t.Parallel()
	s, _, _ := (&backend{}).orderStore(t, map[string]string{"a": "a0", "b": "a0", "c": "", "d": "!"})
	s.settings.Vocabulary.OrderLast, s.settings.Vocabulary.OrderAfter = gitlock.Template{}, gitlock.Template{}
	h := doctorOf(t, s)
	wantHolds(t, "fix", resultOf(t, h, CheckEqualOrderKeys).Fix, "list scratch:notes/b just after scratch:notes/a")
	for _, code := range []string{CheckRowMissing, CodeSchemaInvalid.String(), CheckEqualOrderKeys} {
		fix := resultOf(t, h, code).Fix
		if code != CheckEqualOrderKeys {
			wantHolds(t, "fix", fix, "list the document last in its directory")
		}
		if strings.Contains(fix, "kb ") {
			t.Errorf("fix = %q, want no command", fix)
		}
	}
}

func TestDoctorEqualOrderKeysAfterASharedID(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{
		"notes/" + idA + "-other.md": "x", "notes/plan.md": "x", rowPath(t, idB): "order: \"a0\"\n",
	})
	wantInOrder(t, resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix,
		"settle the documents that share the id "+idA, "run kb order --after "+idA+" "+idB)
}

func TestDoctorQuotesCommittedNames(t *testing.T) {
	t.Parallel()
	for dir, want := range map[string]string{
		"Bad Dir":              "'s:Bad Dir/e'",
		"Bad $(touch pwned);x": "'s:Bad $(touch pwned);x/e'",
		"it's":                 `'s:it'\''s/e'`,
		"<value>":              "'s:<value>/e'",
	} {
		t.Run(dir, func(t *testing.T) {
			b := &backend{}
			s := b.stores(t)
			s.settings.Vocabulary = kbVocabulary
			st := b.init(t, s, "s", "")
			commitDocs(t, s, st, map[string]string{dir + "/" + idA + "-e.md": "x"})
			fix := resultOf(t, doctorOf(t, s), CheckRowMissing).Fix
			if fix != "run kb order "+want+" --last, which writes its row" {
				t.Errorf("fix = %q", fix)
			}
		})
	}
}

func TestDoctorUnregisteredNameFixWorks(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{"My File.md": "x"})
	co := checkOut(t, s, "scratch:My File")
	if err := os.Rename(co.Path, filepath.Join(filepath.Dir(co.Path), co.ID+"-my-file.md")); err != nil {
		t.Fatal(err)
	}
	checkIn(t, s, filepath.Dir(co.Path))
	wantCodes(t, doctorOf(t, s))
}

// unfinish makes the store's only checkout one that never finished starting.
func unfinish(t *testing.T, s *Stores, st Store, co Checkout) {
	t.Helper()
	recs, err := s.records(st.Key)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(recs, func(r record) bool { return r.Ckid == co.Ckid })
	if err := s.save(&checkout{st: st, rec: recs[i], dir: filepath.Dir(co.Path)}, func(r *record) { r.Base, r.BaseDir = "", "" }); err != nil {
		t.Fatal(err)
	}
}

// A live checkout refuses a second one, a move, and a delete, and takes a row
// command without committing it.
func TestDoctorFixesWithACheckout(t *testing.T) {
	t.Parallel()
	const condition, otherwise = ": if this session holds it, ", "; otherwise report it to the user"
	noFix := func(t *testing.T, fix, part string) {
		t.Helper()
		if strings.Contains(fix, part) {
			t.Errorf("fix = %q, want no %q", fix, part)
		}
	}
	badStatus := map[string]string{rowPath(t, idA): "order: \"a0\"\nstatus: \"lost\"\n"}
	t.Run("bad field", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, badStatus)
		co := checkOut(t, s, "plan")
		fix := resultOf(t, doctorOf(t, s), "SCHEMA_INVALID").Fix
		wantHolds(t, "fix", fix, "scratch:notes/plan has a checkout at "+co.Path+condition+"set or unset status",
			"then run kb checkin "+co.Path+otherwise)
		noFix(t, fix, "kb checkout")
		if _, err := s.MetaSet(t.Context(), Input{Text: "scratch:notes/plan"}, "status", "draft"); err != nil {
			t.Fatal(err)
		}
		checkIn(t, s, co.Path)
		wantCodes(t, doctorOf(t, s))
	})
	t.Run("equal order keys", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{rowPath(t, idB): "order: \"a0\"\n"})
		co := checkOut(t, s, "other")
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix,
			condition+"run kb order --after scratch:notes/plan scratch:notes/other, then run kb checkin "+co.Path+otherwise)
	})
	t.Run("duplicate id", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"copies/" + idB + "-other.md": "x"})
		co := checkOut(t, s, "scratch:notes/other")
		finish := condition + "run kb checkin " + co.Path + " or run kb discard " + co.Path + ", then run kb delete "
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckDuplicateID).Fix,
			finish+"scratch:notes/other --force", finish+"scratch:copies/other --force")
	})
	t.Run("shared name", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"notes/" + idC + "-plan.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
		co := checkOut(t, s, idA)
		fix := resultOf(t, doctorOf(t, s), "NAME_TAKEN").Fix
		wantHolds(t, "fix", fix, "run kb move "+idA+" <new address>", "run kb move "+idC+" <new address>",
			"copy the files out of "+filepath.Dir(co.Path), "run kb discard "+co.Path,
			"a checkout of the one that keeps the name is left")
		noFix(t, fix, "run kb checkin "+co.Path)
	})
	t.Run("unregistered", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"loose.md": "x"})
		co := checkOut(t, s, "scratch:loose")
		fix := resultOf(t, doctorOf(t, s), "UNREGISTERED").Fix
		wantHolds(t, "fix", fix, co.Path+condition+"run kb checkin "+co.Path)
		noFix(t, fix, "kb checkout")
		checkIn(t, s, co.Path)
		wantCodes(t, doctorOf(t, s))
	})
	t.Run("unfinished", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, badStatus)
		co := checkOut(t, s, "plan")
		unfinish(t, s, st, co)
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), "SCHEMA_INVALID").Fix,
			condition+"run kb discard "+filepath.Dir(co.Path)+", then run kb checkout scratch:notes/plan")
	})
	t.Run("invalid config", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"config.cue": "name: 5\n"})
		co, err := s.CheckoutConfig(t.Context(), "scratch")
		if err != nil {
			t.Fatal(err)
		}
		fix := resultOf(t, doctorOf(t, s), "STORE_CONFIG_INVALID").Fix
		wantHolds(t, "fix", fix, co.Path+condition+"correct that copy, then run kb checkin "+co.Path+otherwise)
		noFix(t, fix, "config checkout")
		readOnlyHere(t, s)
		wantInOrder(t, resultOf(t, doctorOf(t, s), "STORE_CONFIG_INVALID").Fix, "readonly false, then run the checks again", "then scratch:config.cue has a checkout")
	})
	t.Run("stale with no successor", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, badStatus)
		checkOut(t, s, "plan")
		forceRelease(t, s, st, idA)
		fix := resultOf(t, doctorOf(t, s), "SCHEMA_INVALID").Fix
		wantHolds(t, "fix", fix, "run kb checkout scratch:notes/plan")
		noFix(t, fix, "has a checkout")
	})
	t.Run("stale with a successor", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		old := checkOut(t, s, "plan")
		forceRelease(t, s, st, idA)
		co := checkOut(t, s, "plan")
		fix := resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
		wantHolds(t, "fix", fix, co.Path+condition+"apply the edit to that copy, then run kb checkin "+co.Path+", then run kb discard "+old.Path+otherwise)
		noFix(t, fix, "kb checkout")
	})
	t.Run("stale config with a successor", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		old, err := s.CheckoutConfig(t.Context(), "scratch")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(s.layout.claimFile(st.Key, configClaim)); err != nil {
			t.Fatal(err)
		}
		co, err := s.CheckoutConfig(t.Context(), "scratch")
		if err != nil {
			t.Fatal(err)
		}
		fix := resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
		wantHolds(t, "fix", fix, co.Path+condition+"apply the edit to that copy", "run kb discard "+old.Path)
		noFix(t, fix, "config checkout")
	})
}

// The shared-name and shared-order fixes name a command for every document but
// one, and never a check-in that the shared name would refuse.
func TestDoctorSharedNameAndOrderFixes(t *testing.T) {
	t.Parallel()
	no := func(t *testing.T, fix, part string) {
		t.Helper()
		if strings.Contains(fix, part) {
			t.Errorf("fix = %q, want no %q", fix, part)
		}
	}
	t.Run("three order keys", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{
			"notes/" + idC + "-third.md": "x", rowPath(t, idC): "order: \"a0\"\n",
			rowPath(t, idB): "order: \"a0\"\n",
		})
		for _, id := range []string{idB, idC} {
			if _, err := s.Order(t.Context(), Input{Text: id}, Place{Rank: RankLast}); err != nil {
				t.Fatal(err)
			}
		}
		wantCodes(t, doctorOf(t, s))
		if got, want := field(t, s, st, idA, "order"), "a0"; got != want {
			t.Errorf("plan order = %s, want %s", got, want)
		}
		if field(t, s, st, idB, "order") >= field(t, s, st, idC, "order") {
			t.Errorf("other %s, third %s, want other before third", field(t, s, st, idB, "order"), field(t, s, st, idC, "order"))
		}
	})
	t.Run("order keys in checkouts", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{
			"notes/" + idC + "-third.md": "x", rowPath(t, idC): "order: \"a0\"\n",
			rowPath(t, idB): "order: \"a0\"\n",
		})
		other := checkOut(t, s, "other")
		third := checkOut(t, s, "third")
		fix := resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix
		wantHolds(t, "fix", fix, "run kb checkin "+other.Path, "run kb checkin "+third.Path)
		for _, co := range []Checkout{other, third} {
			if _, err := s.Order(t.Context(), Input{Text: co.ID}, Place{Rank: RankLast}); err != nil {
				t.Fatal(err)
			}
			checkIn(t, s, co.Path)
		}
		wantCodes(t, doctorOf(t, s))
	})
	t.Run("order while the name is shared", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"notes/" + idC + "-plan.md": "x", rowPath(t, idC): "order: \"a0\"\n"})
		co := checkOut(t, s, idA)
		fix := resultOf(t, doctorOf(t, s), CheckEqualOrderKeys).Fix
		name := resultOf(t, doctorOf(t, s), "NAME_TAKEN").Fix
		if strings.Index(fix, settleName) > strings.Index(fix, "kb order") {
			t.Errorf("fix = %q, want the name settled before the order", fix)
		}
		if err := os.WriteFile(co.Path, []byte("plan\nedited\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Checkin(t.Context(), co.Path); err == nil || fault.Payload(err).Code != "NAME_TAKEN" {
			t.Fatalf("checkin = %v, want NAME_TAKEN", err)
		}
		if _, err := s.Move(t.Context(), Input{Text: idC}, "scratch:notes/other-plan", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Order(t.Context(), Input{Text: idA}, Place{Rank: RankLast}); err != nil {
			t.Fatal(err)
		}
		checkIn(t, s, co.Path)
		wantCodes(t, doctorOf(t, s))
		_ = name
	})
	t.Run("bad status shares a name", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{
			"notes/" + idC + "-plan.md": "x", rowPath(t, idC): "order: \"a5\"\n",
			rowPath(t, idA): "order: \"a0\"\nstatus: \"lost\"\n",
		})
		fix := resultOf(t, doctorOf(t, s), "SCHEMA_INVALID").Fix
		if strings.Index(fix, settleName) > strings.Index(fix, "kb checkout") {
			t.Errorf("fix = %q, want the name settled before the checkout", fix)
		}
		co := checkOut(t, s, idA)
		fix = resultOf(t, doctorOf(t, s), "SCHEMA_INVALID").Fix
		if strings.Index(fix, settleName) > strings.Index(fix, "kb meta set") {
			t.Errorf("fix = %q, want the name settled before the command", fix)
		}
		_ = co
	})
	t.Run("bad order key does not settle a name", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{
			"notes/" + idC + "-plan.md": "x", rowPath(t, idC): "order: \"a5\"\n",
			rowPath(t, idA): "order: \"!\"\n",
		})
		fix := resultOf(t, doctorOf(t, s), "SCHEMA_INVALID").Fix
		no(t, fix, settleName)
	})
	t.Run("read-only machine", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"notes/" + idC + "-plan.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
		readOnlyHere(t, s)
		fix := resultOf(t, doctorOf(t, s), "NAME_TAKEN").Fix
		if strings.Index(fix, "readonly false") > strings.Index(fix, "kb move") {
			t.Errorf("fix = %q, want the read-only step before the move", fix)
		}
	})
	t.Run("bad directory", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{
			"Bad Dir/" + idC + "-one.md": "x", rowPath(t, idC): "order: \"a2\"\n",
			"Bad Dir/one.md": "x",
		})
		co := checkOut(t, s, idC)
		fix := resultOf(t, doctorOf(t, s), "NAME_TAKEN").Fix
		discard := strings.Index(fix, "kb discard")
		rename := strings.Index(fix, "rename the directory")
		move := strings.Index(fix, "kb move")
		if discard < 0 || rename < 0 || move < 0 || discard >= rename || rename >= move {
			t.Errorf("fix = %q, want discard, then the directory rename, then the move", fix)
		}
		_ = co
	})
	t.Run("stale staged status", func(t *testing.T) {
		s, st := aged(t, docformat.PolicyOptimistic)
		plan := checkOut(t, s, "plan")
		if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
		other := checkOut(t, s, "other")
		takeClaim(t, s, st, idA, other)
		commitDocs(t, s, st, map[string]string{rowPath(t, idA): "order: \"a0\"\nsummary: \"after\"\n"})
		fix := resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
		wantHolds(t, "fix", fix, "status is \"accepted\"")
		no(t, fix, "summary")
		_ = plan
	})
	t.Run("stale staged order", func(t *testing.T) {
		s, st := aged(t, docformat.PolicyOptimistic)
		checkOut(t, s, "plan")
		if _, err := s.Order(t.Context(), Input{Text: idA}, Place{Rank: RankLast}); err != nil {
			t.Fatal(err)
		}
		recs, err := s.records(st.Key)
		if err != nil {
			t.Fatal(err)
		}
		other := checkOut(t, s, "other")
		takeClaim(t, s, st, idA, other)
		fix := resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
		wantHolds(t, "fix", fix, "its place in the directory was changed", "and order it again, then run kb checkin")
		for _, rec := range recs {
			if rec.ID == idA && rec.StagedRow != "" {
				row, err := docformat.DecodeRow([]byte(rec.StagedRow))
				if err != nil {
					t.Fatal(err)
				}
				key, _ := row[docformat.FieldOrder].Text()
				no(t, fix, "\""+key+"\"")
			}
		}
	})
	t.Run("unregistered staged status and alias", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"notes/extra.md": "x"})
		checkOut(t, s, "scratch:notes/extra")
		if _, err := s.MetaSet(t.Context(), Input{Text: "scratch:notes/extra"}, "status", "draft"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddAliases(t.Context(), Input{Text: "scratch:notes/extra"}, "TKT-1"); err != nil {
			t.Fatal(err)
		}
		commitDocs(t, s, st, map[string]string{"notes/" + idC + "-extra.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
		fix := resultOf(t, doctorOf(t, s), "NAME_TAKEN").Fix
		wantHolds(t, "fix", fix, "status is \"draft\"", "the aliases \"TKT-1\" were added", "report the aliases to the user")
		no(t, fix, "created")
		no(t, fix, "changed")
		no(t, fix, "order it again")
	})
	t.Run("old checkout of a new document", func(t *testing.T) {
		s, _ := aged(t, docformat.PolicyExclusive)
		co, err := s.Create(t.Context(), "scratch:notes/fresh")
		if err != nil {
			t.Fatal(err)
		}
		later(s)
		fix := resultOf(t, doctorOf(t, s), CheckOldCheckout).Fix
		no(t, fix, "rename the file in the checkout")
		if err := os.Rename(co.Path, filepath.Join(filepath.Dir(co.Path), co.ID+"-plan.md")); err != nil {
			t.Fatal(err)
		}
		fix = resultOf(t, doctorOf(t, s), CheckOldCheckout).Fix
		wantHolds(t, "fix", fix, "rename the file in the checkout to "+co.ID+"-<new name>.md")
		if err := os.Rename(filepath.Join(filepath.Dir(co.Path), co.ID+"-plan.md"), filepath.Join(filepath.Dir(co.Path), co.ID+"-fresh.md")); err != nil {
			t.Fatal(err)
		}
		fix = resultOf(t, doctorOf(t, s), CheckOldCheckout).Fix
		no(t, fix, "rename the file in the checkout")
		checkIn(t, s, filepath.Dir(co.Path))
	})
	t.Run("old checkout named only by an unregistered file", func(t *testing.T) {
		s, st := aged(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"notes/other.md": "x"})
		co, err := s.Create(t.Context(), "scratch:notes/fresh")
		if err != nil {
			t.Fatal(err)
		}
		later(s)
		if err := os.Rename(co.Path, filepath.Join(filepath.Dir(co.Path), co.ID+"-other.md")); err != nil {
			t.Fatal(err)
		}
		fix := resultOf(t, doctorOf(t, s), CheckOldCheckout).Fix
		wantHolds(t, "fix", fix, "rename the file in the checkout to "+co.ID+"-<new name>.md")
	})
	t.Run("old checkout shares a name", func(t *testing.T) {
		s, st := aged(t, docformat.PolicyExclusive)
		checkOut(t, s, "plan")
		commitDocs(t, s, st, map[string]string{"notes/" + idC + "-plan.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
		later(s)
		fix := resultOf(t, doctorOf(t, s), CheckOldCheckout).Fix
		if strings.Index(fix, settleName) > strings.Index(fix, "kb checkin") {
			t.Errorf("fix = %q, want the name settled before the check-in", fix)
		}
	})
}

func TestDoctorAliases(t *testing.T) {
	t.Parallel()
	row := func(order string, aliases ...string) string {
		quoted := make([]string, len(aliases))
		for i, a := range aliases {
			quoted[i] = strconv.Quote(a)
		}
		return "order: \"" + order + "\"\naliases: [" + strings.Join(quoted, ", ") + "]\n"
	}
	docC := "notes/" + idC + "-third.md"
	resolve := func(t *testing.T, s *Stores, text string) (Resolution, error) {
		t.Helper()
		return s.Resolve(t.Context(), Input{Text: text}, AcceptExact)
	}
	t.Run("shared in a store", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{rowPath(t, idA): row("a0", "TKT-1"), rowPath(t, idB): row("a1", "TKT-1", "TKT-1")})
		_, err := resolve(t, s, "TKT-1")
		wantCode(t, err, "AMBIGUOUS", 2)
		h := doctorOf(t, s)
		wantCodes(t, h, CheckDuplicateAlias)
		wantHealth(t, h, true)
		r := resultOf(t, h, CheckDuplicateAlias)
		if r.Subject != "scratch:TKT-1" || len(h.Machine) != 0 {
			t.Errorf("result = %+v", r)
		}
		wantHolds(t, "problem", r.Problem, "ambiguous", "scratch:notes/plan", "scratch:notes/other")
		wantHolds(t, "fix", r.Fix, "ask the user which document keeps it", "scratch/"+rowPath(t, idA), "scratch/"+rowPath(t, idB), "with git")
		commitDocs(t, s, st, map[string]string{rowPath(t, idB): row("a1")})
		if res, err := resolve(t, s, "TKT-1"); err != nil || res.Document.ID != idA {
			t.Errorf("Resolve = %+v, %v", res, err)
		}
		wantCodes(t, doctorOf(t, s))
	})
	t.Run("shared by two stores", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		far := initStore(t, s, "far", "")
		commitDocs(t, s, st, map[string]string{rowPath(t, idA): row("a0", "TKT-1")})
		commitDocs(t, s, far, map[string]string{idC + "-x.md": "x", rowPath(t, idC): row("a0", "TKT-1")})
		h := doctorOf(t, s)
		wantCodes(t, h, CheckDuplicateAlias)
		if len(h.Machine) != 1 || h.Machine[0].Subject != "" {
			t.Fatalf("health = %+v", h)
		}
		wantHolds(t, "fix", h.Machine[0].Fix, "far:x in ", "scratch:notes/plan in ", s.layout.repoDir(far.repoKey), s.layout.repoDir(st.repoKey))
	})
	for name, holders := range map[string][]string{
		"an id held by one":            {idA},
		"an id held by two":            {idA, idC},
		"an id held by its owner also": {idA, idB},
	} {
		t.Run(name, func(t *testing.T) {
			s, st := doctorStore(t, docformat.PolicyExclusive)
			files := map[string]string{docC: "x", rowPath(t, idC): row("a5")}
			orders := map[string]string{idA: "a0", idB: "a1", idC: "a5"}
			for _, id := range holders {
				files[rowPath(t, id)] = row(orders[id], idB)
			}
			commitDocs(t, s, st, files)
			r := resultOf(t, doctorOf(t, s), CheckDuplicateAlias)
			wantHolds(t, "problem", r.Problem, "is the id of scratch:notes/other")
			wantHolds(t, "fix", r.Fix, "leaving the document whose id it is", "scratch/"+rowPath(t, idA))
			if strings.Contains(r.Problem, "ambiguous") || strings.Contains(r.Fix, rowPath(t, idB)) || r.Subject != "scratch:"+idB {
				t.Errorf("result = %+v", r)
			}
			for _, id := range holders {
				if id != idB {
					files[rowPath(t, id)] = row(orders[id])
				}
			}
			commitDocs(t, s, st, files)
			wantCodes(t, doctorOf(t, s))
		})
	}
	t.Run("nothing to report", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{
			rowPath(t, idA): row("a0", idA, "TKT-1", "TKT-1", "", "scratch:x"), rowPath(t, idB): row("a1", "", "scratch:x"),
		})
		wantCodes(t, doctorOf(t, s))
		far := initStore(t, s, "far", "")
		commitDocs(t, s, far, map[string]string{idA + "-plan.md": "x", rowPath(t, idA): row("a0", "TKT-1")})
		wantCodes(t, doctorOf(t, s), CheckInterruptedMove)
	})
	t.Run("an alias that holds a line break", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{rowPath(t, idA): row("a0", "a\nb"), rowPath(t, idB): row("a1", "a\nb")})
		h := doctorOf(t, s)
		i := slices.IndexFunc(h.Results(), func(r CheckResult) bool { return r.Code == CheckDuplicateAlias })
		if i < 0 {
			t.Fatalf("health = %+v", h)
		}
		wantHolds(t, "problem", h.Results()[i].Problem, `"a\nb"`)
	})
}

// The checkout of the document that keeps a shared name is discarded ahead of a
// directory rename, so the fix restores it without a move.
func TestDoctorBadDirectoryKeeperIsRestored(t *testing.T) {
	t.Parallel()
	registered := "Bad Dir/" + idC + "-one.md"
	for name, keeper := range map[string]string{"registered": idC, "unregistered": ""} {
		t.Run(name, func(t *testing.T) {
			s, st := doctorStore(t, docformat.PolicyExclusive)
			var co Checkout
			if keeper != "" {
				commitDocs(t, s, st, map[string]string{registered: "x", rowPath(t, idC): "order: \"a2\"\n", "Bad Dir/one.md": "y"})
				co = checkOut(t, s, idC)
				if _, err := s.MetaSet(t.Context(), Input{Text: idC}, "status", "accepted"); err != nil {
					t.Fatal(err)
				}
			} else {
				// Its address is its own only before the name is shared.
				commitDocs(t, s, st, map[string]string{"Bad Dir/one.md": "y"})
				co = checkOut(t, s, "scratch:Bad Dir/one")
				commitDocs(t, s, st, map[string]string{registered: "x", rowPath(t, idC): "order: \"a2\"\n"})
			}
			again, base := idC, idC+"-one.md"
			if keeper == "" {
				again, base = "<new address>", "one.md"
			}
			fix := resultOf(t, doctorOf(t, s), "NAME_TAKEN").Fix
			restore := "for " + base + ", run kb checkout " + again + ", then apply the saved edit"
			wantHolds(t, "fix", fix, "that of the one that keeps the name too; "+restore)
			if strings.Index(fix, restore) < strings.Index(fix, "rename the directory") {
				t.Errorf("fix = %q, want the restore after the directory rename", fix)
			}
			if keeper != "" {
				get := strings.Index(fix, "kb meta get "+idC)
				if get < 0 || get > strings.Index(fix, "kb discard") {
					t.Errorf("fix = %q, want meta get before the discard", fix)
				}
			}

			if _, err := s.Discard(t.Context(), co.Path); err != nil {
				t.Fatal(err)
			}
			moved := map[string]string{registered: gone, "Bad Dir/one.md": gone, "good/" + idC + "-one.md": "x", "good/one.md": "y"}
			commitDocs(t, s, st, moved)
			if keeper != "" {
				// The other one is renamed, and the keeper is checked out by id.
				commitDocs(t, s, st, map[string]string{"good/one.md": gone, "good/two.md": "y"})
			} else {
				if _, err := s.Move(t.Context(), Input{Text: idC}, "scratch:good/two", nil); err != nil {
					t.Fatal(err)
				}
				again = "scratch:good/one"
			}
			co = checkOut(t, s, again)
			if err := os.WriteFile(co.Path, []byte("saved edit\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if keeper != "" {
				if _, err := s.MetaSet(t.Context(), Input{Text: idC}, "status", "accepted"); err != nil {
					t.Fatal(err)
				}
			}
			checkIn(t, s, co.Path)
			if keeper != "" {
				if got := field(t, s, st, idC, "status"); got != "accepted" {
					t.Errorf("status = %q, want the saved value", got)
				}
			}
			for _, r := range doctorOf(t, s).Results() {
				if r.Code == "NAME_TAKEN" || r.Code == CheckBadDirectoryName || r.Code == CheckStaleCheckout {
					t.Errorf("result left = %+v", r)
				}
			}
		})
	}
}

// Staged metadata that cannot be compared with its base is kept, so no fix says
// to discard its checkout.
func TestDoctorKeepsAnUnreadableStagedRow(t *testing.T) {
	t.Parallel()
	kept := func(t *testing.T, fix string) {
		t.Helper()
		wantHolds(t, "fix", fix, "could not be read, so keep it")
		if strings.Contains(fix, "kb discard") {
			t.Errorf("fix = %q, want no discard", fix)
		}
	}
	t.Run("stale checkout without git", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyOptimistic)
		checkOut(t, s, "plan")
		if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
		takeClaim(t, s, st, idA, checkOut(t, s, "other"))
		kept(t, resultOf(t, doctorOf(t, withoutGit(t, s)), CheckStaleCheckout).Fix)
	})
	t.Run("unregistered checkout in a shared name", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"loose.md": "x"})
		co := checkOut(t, s, "scratch:loose")
		if _, err := s.MetaSet(t.Context(), Input{Text: "scratch:loose"}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
		commitDocs(t, s, st, map[string]string{idC + "-loose.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
		recs, err := s.records(st.Key)
		if err != nil {
			t.Fatal(err)
		}
		// An object id that names nothing.
		base := strings.Repeat("1", 40)
		if err := s.save(&checkout{st: st, rec: recs[0], dir: filepath.Dir(co.Path)}, func(r *record) { r.RowBase = base }); err != nil {
			t.Fatal(err)
		}
		h := doctorOf(t, s)
		kept(t, resultOf(t, h, "NAME_TAKEN").Fix)
		kept(t, resultOf(t, h, "UNREGISTERED").Fix)
	})
}

// A stale checkout's list field is listed by the items it added and removed, so
// that setting them again leaves the others as the head has them.
func TestDoctorListsChangedItems(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyOptimistic)
	checkOut(t, s, "plan")
	if _, err := s.MetaAdd(t.Context(), Input{Text: idA}, "tags", "z"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MetaRemove(t.Context(), Input{Text: idA}, "tags", "y"); err != nil {
		t.Fatal(err)
	}
	takeClaim(t, s, st, idA, checkOut(t, s, "other"))
	fix := resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
	wantHolds(t, "fix", fix, `tags gains "z" and loses "y"`)
	if strings.Contains(fix, `"x"`) {
		t.Errorf("fix = %q, want no unchanged item", fix)
	}
}

// Two copies of an id, one of them checked out under a name that another
// document has: neither a check-in nor the name can be settled first.
func TestDoctorDuplicateCopyWithACheckoutInASharedName(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	commitDocs(t, s, st, map[string]string{rowPath(t, idB): "order: \"a1\"\n"})
	co := checkOut(t, s, "other")
	if _, err := s.MetaSet(t.Context(), Input{Text: idB}, "status", "accepted"); err != nil {
		t.Fatal(err)
	}
	commitDocs(t, s, st, map[string]string{
		"copies/" + idB + "-other.md": "x",
		"notes/" + idC + "-other.md":  "x", rowPath(t, idC): "order: \"a5\"\n",
	})
	fix := resultOf(t, doctorOf(t, s), CheckDuplicateID).Fix
	wantInOrder(t, fix, `note the metadata that the checkout staged: status is "accepted"`, "kb discard", "kb delete scratch:copies/other",
		"kb checkout "+idB, "apply the saved edit and metadata to the new copy", "kb checkin <path>")
	for _, part := range []string{"kb checkin " + co.Path, "meta get", settleName + ", then run kb discard"} {
		if strings.Contains(fix, part) {
			t.Errorf("fix = %q, want no %q", fix, part)
		}
	}

	ctx := t.Context()
	if _, err := s.Discard(ctx, co.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, Input{Text: "scratch:copies/other"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Move(ctx, Input{Text: idC}, "scratch:notes/another", nil); err != nil {
		t.Fatal(err)
	}
	co = checkOut(t, s, idB)
	if _, err := s.MetaSet(ctx, Input{Text: idB}, "status", "accepted"); err != nil {
		t.Fatal(err)
	}
	checkIn(t, s, co.Path)
	if got := field(t, s, st, idB, "status"); got != "accepted" {
		t.Errorf("status = %q, want the saved value", got)
	}
	wantCodes(t, doctorOf(t, s))
}

// A discard drops what a checkout staged. The fix notes it while the checkout
// exists, and sets it on the copy that is checked in, so following it commits it.
func TestDoctorKeepsStagedMetadata(t *testing.T) {
	t.Parallel()
	const noted = `note the metadata that the checkout staged: status is "accepted"`
	stage := func(t *testing.T, s *Stores, doc string) {
		t.Helper()
		if _, err := s.MetaSet(t.Context(), Input{Text: doc}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
	}
	discard := func(t *testing.T, s *Stores, co Checkout) {
		t.Helper()
		if _, err := s.Discard(t.Context(), co.Path); err != nil {
			t.Fatal(err)
		}
	}
	committed := func(t *testing.T, s *Stores, st Store, id string) {
		t.Helper()
		if got := field(t, s, st, id, "status"); got != "accepted" {
			t.Errorf("status = %q, want the staged value", got)
		}
		wantCodes(t, doctorOf(t, s))
	}

	t.Run("registered document in a shared name", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		stage(t, s, idA)
		commitDocs(t, s, st, map[string]string{"notes/" + idC + "-plan.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
		wantInOrder(t, resultOf(t, doctorOf(t, s), "NAME_TAKEN").Fix, "run kb meta get "+idA+" and note what it shows as staged", "kb discard "+co.Path,
			"kb move "+idA, "kb checkout "+idA, "apply the saved edit and metadata to the new copy", "kb checkin <path>")

		discard(t, s, co)
		if _, err := s.Move(t.Context(), Input{Text: idA}, "scratch:notes/moved", nil); err != nil {
			t.Fatal(err)
		}
		co = checkOut(t, s, idA)
		stage(t, s, idA)
		checkIn(t, s, co.Path)
		committed(t, s, st, idA)
	})
	t.Run("unregistered document with no address of its own", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"loose.md": "x"})
		co := checkOut(t, s, "scratch:loose")
		stage(t, s, "scratch:loose")
		commitDocs(t, s, st, map[string]string{idC + "-loose.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
		h := doctorOf(t, s)
		wantInOrder(t, resultOf(t, h, "UNREGISTERED").Fix, noted, "kb discard "+co.Path, "rename it with git", "kb checkout <new address>",
			"apply the saved edit and metadata to the new copy", "kb checkin <path>")
		wantInOrder(t, resultOf(t, h, "NAME_TAKEN").Fix, noted, "kb discard "+co.Path, "rename loose.md with git", "kb checkout <new address>",
			"apply the saved edit and metadata to the new copy", "kb checkin <path>")

		discard(t, s, co)
		commitDocs(t, s, st, map[string]string{"loose.md": gone, "renamed.md": "x"})
		co = checkOut(t, s, "scratch:renamed")
		stage(t, s, "scratch:renamed")
		committed(t, s, st, checkIn(t, s, co.Path).ID)
	})
	t.Run("stale checkout", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyOptimistic)
		old := checkOut(t, s, "plan")
		stage(t, s, idA)
		other := checkOut(t, s, "other")
		takeClaim(t, s, st, idA, other)
		fix := resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
		wantInOrder(t, fix, "kb diff "+old.Path, noted, "if the edit is not needed, run kb discard "+old.Path+"; if it is, ",
			"kb checkout scratch:notes/plan", "apply the edit and metadata to the new copy", "kb checkin <path>", "kb discard "+old.Path)

		// With another checkout of the document, the edit goes to that one.
		if err := os.Remove(s.layout.claimFile(st.Key, idA)); err != nil {
			t.Fatal(err)
		}
		next := checkOut(t, s, "plan")
		fix = resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix
		wantInOrder(t, fix, "kb diff "+old.Path, noted, "if the edit is not needed, run kb discard "+old.Path+"; if it is, ",
			"apply the edit and metadata to that copy", "kb checkin "+next.Path, "kb discard "+old.Path)

		stage(t, s, idA)
		checkIn(t, s, next.Path)
		discard(t, s, old)
		discard(t, s, other)
		committed(t, s, st, idA)
	})
	t.Run("stale checkout of a document that is gone", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyOptimistic)
		old := checkOut(t, s, "plan")
		stage(t, s, idA)
		takeClaim(t, s, st, idA, checkOut(t, s, "other"))
		commitDocs(t, s, st, map[string]string{planFile: gone, rowPath(t, idA): gone})
		wantInOrder(t, resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix, noted, "create the document again with that text and the noted metadata",
			"kb discard "+old.Path)
	})
	t.Run("stale new document that never finished starting", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyOptimistic)
		co, err := s.Create(t.Context(), "scratch:notes/fresh", FieldValue{Field: "status", Value: "accepted"})
		if err != nil {
			t.Fatal(err)
		}
		recs, err := s.records(st.Key)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.save(&checkout{st: st, rec: recs[0], dir: filepath.Dir(co.Path)}, func(r *record) { r.Base, r.BaseDir, r.RowBase, r.RowBaseDir = "", "", "", "" }); err != nil {
			t.Fatal(err)
		}
		takeClaim(t, s, st, co.ID, checkOut(t, s, "other"))
		wantInOrder(t, resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix, noted, "report it to the user", "kb discard "+filepath.Dir(co.Path))
	})
	t.Run("live checkout whose staged row cannot be read", func(t *testing.T) {
		s, st := doctorStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		stage(t, s, idA)
		commitDocs(t, s, st, map[string]string{"notes/" + idC + "-plan.md": "x", rowPath(t, idC): "order: \"a5\"\n"})
		recs, err := s.records(st.Key)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.save(&checkout{st: st, rec: recs[0], dir: filepath.Dir(co.Path)}, func(r *record) { r.RowBase = strings.Repeat("1", 40) }); err != nil {
			t.Fatal(err)
		}
		fix := resultOf(t, doctorOf(t, s), "NAME_TAKEN").Fix
		wantHolds(t, "fix", fix, "could not be read, so keep it")
		if strings.Contains(fix, "kb discard") || strings.Contains(fix, "meta get") {
			t.Errorf("fix = %q, want no discard and no meta get", fix)
		}
	})
}
