package docformat_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
)

func TestDocumentFilename(t *testing.T) {
	got, err := docformat.DocumentFilename("sv9qk2m7xp", "store")
	if err != nil || got != "sv9qk2m7xp-store.md" {
		t.Fatalf("DocumentFilename = %q, %v; want sv9qk2m7xp-store.md", got, err)
	}
	if _, err := docformat.DocumentFilename("SV9QK2M7XP", "store"); !errors.Is(err, docformat.ErrInvalidID) {
		t.Errorf("bad id: err = %v, want ErrInvalidID", err)
	}
	for _, name := range []string{"", "Store", "att-store", "my store"} {
		_, err := docformat.DocumentFilename("sv9qk2m7xp", name)
		if _, ok := errors.AsType[*docaddress.NameError](err); !ok {
			t.Errorf("DocumentFilename(name %q) err = %v, want a *NameError", name, err)
		}
	}
}

func TestAttachmentFilename(t *testing.T) {
	got, err := docformat.AttachmentFilename("sv9qk2m7xp", "checkin-flow.png")
	if err != nil || got != "sv9qk2m7xp-att-checkin-flow.png" {
		t.Fatalf("AttachmentFilename = %q, %v; want sv9qk2m7xp-att-checkin-flow.png", got, err)
	}
	if _, err := docformat.AttachmentFilename("sv9qk2m7x", "a.png"); !errors.Is(err, docformat.ErrInvalidID) {
		t.Errorf("bad id: err = %v, want ErrInvalidID", err)
	}
	for _, name := range []string{"diagram", "Diagram.png", "diagram.PNG", "att-x.png", "a.tar-gz"} {
		_, err := docformat.AttachmentFilename("sv9qk2m7xp", name)
		if _, ok := errors.AsType[*docaddress.NameError](err); !ok {
			t.Errorf("AttachmentFilename(name %q) err = %v, want a *NameError", name, err)
		}
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		path string
		want docformat.Classification
	}{
		{"config.cue", docformat.Classification{Class: docformat.ClassNotContent}},
		{".meta/64/sv9qk2m7xp.cue", docformat.Classification{Class: docformat.ClassNotContent}},
		{"notes/.drafts/sv9qk2m7xp-store.md", docformat.Classification{Class: docformat.ClassNotContent}},
		{
			"notes/./sv9qk2m7xp-store.md",
			docformat.Classification{Class: docformat.ClassDocument, ID: "sv9qk2m7xp", Name: "store", BadSegments: []string{"."}},
		},
		{
			"notes/../sv9qk2m7xp-store.md",
			docformat.Classification{Class: docformat.ClassDocument, ID: "sv9qk2m7xp", Name: "store", BadSegments: []string{".."}},
		},
		{
			"../sv9qk2m7xp-store.md",
			docformat.Classification{Class: docformat.ClassDocument, ID: "sv9qk2m7xp", Name: "store", BadSegments: []string{".."}},
		},
		{"sv9qk2m7xp-store.md", docformat.Classification{Class: docformat.ClassDocument, ID: "sv9qk2m7xp", Name: "store"}},
		{"designs/sv9qk2m7xp-store.md", docformat.Classification{Class: docformat.ClassDocument, ID: "sv9qk2m7xp", Name: "store"}},
		{
			"My Notes/sv9qk2m7xp-store.md",
			docformat.Classification{Class: docformat.ClassDocument, ID: "sv9qk2m7xp", Name: "store", BadSegments: []string{"My Notes"}},
		},
		{
			"A/ok/B_c/sv9qk2m7xp-store.md",
			docformat.Classification{Class: docformat.ClassDocument, ID: "sv9qk2m7xp", Name: "store", BadSegments: []string{"A", "B_c"}},
		},
		{"designs/sv9qk2m7xp-att-checkin-flow.png", docformat.Classification{Class: docformat.ClassAttachment, ID: "sv9qk2m7xp", Name: "checkin-flow.png"}},
		{"sv9qk2m7xp-att-notes.md", docformat.Classification{Class: docformat.ClassAttachment, ID: "sv9qk2m7xp", Name: "notes.md"}},
		{"sv9qk2m7xp-diagram.png", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp", Suggestion: "sv9qk2m7xp-att-diagram.png"}},
		{"sv9qk2m7xp-Diagram.PNG", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp", Suggestion: "sv9qk2m7xp-att-diagram.png"}},
		{"sv9qk2m7xp-att-Diagram.PNG", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp", Suggestion: "sv9qk2m7xp-att-diagram.png"}},
		{"sv9qk2m7xp-archive.tar.gz", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp", Suggestion: "sv9qk2m7xp-att-archive-tar.gz"}},
		{"sv9qk2m7xp-My Design.md", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp"}},
		{"sv9qk2m7xp-My-Doc.MD", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp"}},
		{"sv9qk2m7xp-att-notes.MD", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp", Suggestion: "sv9qk2m7xp-att-notes.md"}},
		{"sv9qk2m7xp-att-notes", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp"}},
		{"sv9qk2m7xp-.md", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp"}},
		{"sv9qk2m7xp-att-x.png.md", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp"}},
		{"sv9qk2m7xp-", docformat.Classification{Class: docformat.ClassInvalid, ID: "sv9qk2m7xp"}},
		{"notes.md", docformat.Classification{Class: docformat.ClassUnregistered}},
		{"Bad Dir/notes.md", docformat.Classification{Class: docformat.ClassUnregistered, BadSegments: []string{"Bad Dir"}}},
		{"sv9qk2m7xp.md", docformat.Classification{Class: docformat.ClassUnregistered}},
		{"SV9QK2M7XP-store.md", docformat.Classification{Class: docformat.ClassUnregistered}},
		{"sv9qk2m7xpx-store.md", docformat.Classification{Class: docformat.ClassUnregistered}},
		{"diagram.png", docformat.Classification{Class: docformat.ClassOwnerless}},
		{"notes/config.cue", docformat.Classification{Class: docformat.ClassOwnerless}},
		{".gitkeep", docformat.Classification{Class: docformat.ClassOwnerless}},
		{"README", docformat.Classification{Class: docformat.ClassOwnerless}},
		{"notes.MD", docformat.Classification{Class: docformat.ClassOwnerless}},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := docformat.Classify(tt.path)
			if got.Class != tt.want.Class || got.ID != tt.want.ID || got.Name != tt.want.Name ||
				got.Suggestion != tt.want.Suggestion || !slices.Equal(got.BadSegments, tt.want.BadSegments) {
				t.Fatalf("Classify(%q) = %+v, want %+v", tt.path, got, tt.want)
			}
		})
	}
}

func TestClassifyRoundTrip(t *testing.T) {
	doc, _ := docformat.DocumentFilename("hm4tq8wz3k", "cli")
	if c := docformat.Classify("designs/" + doc); c.Class != docformat.ClassDocument || c.ID != "hm4tq8wz3k" || c.Name != "cli" {
		t.Errorf("Classify(%q) = %+v", doc, c)
	}
	att, _ := docformat.AttachmentFilename("hm4tq8wz3k", "notes.md")
	if c := docformat.Classify(att); c.Class != docformat.ClassAttachment || c.ID != "hm4tq8wz3k" || c.Name != "notes.md" {
		t.Errorf("Classify(%q) = %+v", att, c)
	}
}

func TestClassString(t *testing.T) {
	for c := docformat.ClassNotContent; c <= docformat.ClassOwnerless; c++ {
		if s := c.String(); s == "" || strings.HasPrefix(s, "Class(") {
			t.Errorf("Class %d has no name: %q", int(c), s)
		}
	}
	if s := docformat.Class(0).String(); s != "Class(0)" {
		t.Errorf("Class(0).String() = %q", s)
	}
}

func FuzzClassify(f *testing.F) {
	for _, s := range []string{
		"sv9qk2m7xp-store.md", "sv9qk2m7xp-att-x.png", "sv9qk2m7xp-Diagram.PNG", "a/b/notes.md",
		"x.png", "config.cue", ".meta/aa/sv9qk2m7xp.cue", "My Notes/sv9qk2m7xp-att-", "",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		c := docformat.Classify(p)
		base := p[strings.LastIndexByte(p, '/')+1:]
		switch c.Class {
		case docformat.ClassDocument:
			if got, err := docformat.DocumentFilename(c.ID, c.Name); err != nil || got != base {
				t.Fatalf("document %q rebuilds as %q, %v", p, got, err)
			}
		case docformat.ClassAttachment:
			if got, err := docformat.AttachmentFilename(c.ID, c.Name); err != nil || got != base {
				t.Fatalf("attachment %q rebuilds as %q, %v", p, got, err)
			}
		case docformat.ClassInvalid:
			if !docaddress.IsID(c.ID) || !strings.HasPrefix(base, c.ID+"-") {
				t.Fatalf("invalid %q has id %q", p, c.ID)
			}
			if c.Suggestion != "" {
				if s := docformat.Classify(c.Suggestion); s.Class != docformat.ClassAttachment || s.ID != c.ID {
					t.Fatalf("suggestion %q for %q classifies as %+v", c.Suggestion, p, s)
				}
			}
		case docformat.ClassNotContent, docformat.ClassUnregistered, docformat.ClassOwnerless:
			if c.ID != "" || c.Name != "" || c.Suggestion != "" {
				t.Fatalf("%q classified %v carries %+v", p, c.Class, c)
			}
		default:
			t.Fatalf("Classify(%q) class %v", p, c.Class)
		}
		for _, s := range c.BadSegments {
			if docaddress.CheckName(s) == nil {
				t.Fatalf("Classify(%q) reports valid segment %q", p, s)
			}
		}
	})
}
