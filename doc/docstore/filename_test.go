package docstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

// Each advised rename is made, and must lead to a checkin that succeeds.
func TestMisnamedDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"loose.md": "loose\n"})
		start := map[string]func() Checkout{
			"new": func() Checkout {
				co, err := s.Create(t.Context(), "scratch:notes/fresh")
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, co.Path, "fresh\n")
				return co
			},
			"committed":    func() Checkout { return checkOut(t, s, idA) },
			"unregistered": func() Checkout { return checkOut(t, s, "scratch:loose") },
		}
		for _, tc := range []struct{ kind, file, want string }{
			{"new", "<id>-My_Notes.md", "<id>-my-notes.md"},
			{"new", "<id>-Big Notes.MD", "<id>-big-notes.md"},
			{"new", "other_notes.md", "<id>-other-notes.md"},
			{"committed", "<id>-My_Notes.md", idA + "-plan.md"},
			{"committed", "<id>-plan.MD", idA + "-plan.md"},
			{"committed", "my-notes.md", idA + "-plan.md"},
			{"committed", idB + "-plan.md", idA + "-plan.md"},
			{"unregistered", "Loose_Notes.md", "<id>-loose-notes.md"},
		} {
			co := start[tc.kind]()
			dir := filepath.Dir(co.Path)
			name := func(form string) string { return filepath.Join(dir, strings.ReplaceAll(form, "<id>", co.ID)) }
			if err := os.Rename(co.Path, name(tc.file)); err != nil {
				t.Fatal(err)
			}
			_, err := s.Checkin(t.Context(), dir)
			if p := wantCode(t, err, "INVALID_FILENAME", 2); detail(p, "filename") != filepath.Base(name(tc.want)) {
				t.Errorf("%s %s: details = %v, want %s", tc.kind, tc.file, p.Details, tc.want)
			}
			if err := os.Rename(name(tc.file), name(tc.want)); err != nil {
				t.Fatal(err)
			}
			checkIn(t, s, dir)
		}
	})
}

// With several files that can be the document, none is taken as it.
func TestSeveralMisnamedDocuments(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"loose.md": "loose\n"})
		for _, tc := range []struct {
			kind     string
			start    func() (Checkout, error)
			expected string
			final    string
		}{
			{"committed", func() (Checkout, error) { return s.Checkout(t.Context(), Input{Text: idA}) }, "<id>-plan.md", "<id>-plan.md"},
			{"new", func() (Checkout, error) { return s.Create(t.Context(), "scratch:notes/fresh") }, "<id>-<name>.md", "<id>-fresh.md"},
			{"unregistered", func() (Checkout, error) { return s.Checkout(t.Context(), Input{Text: "scratch:loose"}) }, "<id>-<name>.md", "<id>-loose.md"},
		} {
			co, err := tc.start()
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(co.Path)
			named := func(form string) string { return strings.ReplaceAll(form, "<id>", co.ID) }
			if err := os.Remove(co.Path); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "the_plan.md"), "text\n")
			writeFile(t, filepath.Join(dir, "a_note.md"), "note\n")
			// Neither of these can be the document.
			writeFile(t, filepath.Join(dir, named("<id>-att-kept.md")), "kept\n")
			writeFile(t, filepath.Join(dir, named("<id>-att-data.txt")), "data\n")

			_, err = s.Checkin(t.Context(), dir)
			p := wantCode(t, err, "INVALID_FILENAME", 2)
			if got := detail(p, "filename"); got != named(tc.expected) {
				t.Errorf("%s: filename = %q, want %q", tc.kind, got, named(tc.expected))
			}
			if !strings.HasSuffix(p.Message, "can be its document: a_note.md, the_plan.md") {
				t.Errorf("%s: message = %q", tc.kind, p.Message)
			}
			wantHolds(t, tc.kind+" fix", p.Fix, "rename the one that is the document to "+named(tc.expected), named("<id>-att-<name>.md"))

			// Once the document has its name, the other is told to be an attachment.
			if err := os.Rename(filepath.Join(dir, "the_plan.md"), filepath.Join(dir, named(tc.final))); err != nil {
				t.Fatal(err)
			}
			_, err = s.Checkin(t.Context(), dir)
			if p := wantCode(t, err, "INVALID_FILENAME", 2); detail(p, "filename") != named("<id>-att-a-note.md") {
				t.Errorf("%s: details = %v", tc.kind, p.Details)
			}
			if err := os.Rename(filepath.Join(dir, "a_note.md"), filepath.Join(dir, named("<id>-att-a-note.md"))); err != nil {
				t.Fatal(err)
			}
			out := checkIn(t, s, dir)
			if len(out.Added) != 3 {
				t.Errorf("%s: added = %v", tc.kind, out.Added)
			}
		}
	})
}

// While the document is in the checkout, no other file is told to take its name.
func TestStrayMarkdownBesideTheDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _ := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, idA)
		dir := filepath.Dir(co.Path)
		for file, want := range map[string]string{
			idA + "-My_Notes.md":     idA + "-att-my-notes.md",
			idA + "-other.md":        idA + "-att-other.md",
			idA + "-att-My_Notes.md": idA + "-att-my-notes.md",
			"Loose.md":               idA + "-att-loose.md",
		} {
			stray, renamed := filepath.Join(dir, file), filepath.Join(dir, want)
			writeFile(t, stray, "stray")
			_, err := s.Checkin(t.Context(), co.Path)
			if p := wantCode(t, err, "INVALID_FILENAME", 2); detail(p, "filename") != want {
				t.Errorf("%s: details = %v, want %s", file, p.Details, want)
			}
			if err := os.Rename(stray, renamed); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Diff(t.Context(), co.Path); err != nil {
				t.Errorf("%s renamed as told: %v", file, err)
			}
			if err := os.Remove(renamed); err != nil {
				t.Fatal(err)
			}
		}
	})
}
