package docaddress_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docaddress"
)

func reasonOf(t *testing.T, err error) docaddress.Reason {
	t.Helper()
	if err == nil {
		return 0
	}
	ne, ok := errors.AsType[*docaddress.NameError](err)
	if !ok {
		t.Fatalf("error %v (%T) is not a *NameError", err, err)
	}
	return ne.Reason
}

func TestCheckName(t *testing.T) {
	tests := []struct {
		name string
		want docaddress.Reason
	}{
		{"golang", 0},
		{"a", 0},
		{"0", 0},
		{"store-design-2", 0},
		{strings.Repeat("a", docaddress.NameMax), 0},
		{"attachment", 0},
		{"att", 0},
		{"", docaddress.ReasonEmpty},
		{strings.Repeat("a", docaddress.NameMax+1), docaddress.ReasonTooLong},
		{"att-x", docaddress.ReasonReservedPrefix},
		{"att-", docaddress.ReasonGrammar},
		{"-a", docaddress.ReasonGrammar},
		{"a-", docaddress.ReasonGrammar},
		{"a--b", docaddress.ReasonGrammar},
		{"Golang", docaddress.ReasonGrammar},
		{"go_lang", docaddress.ReasonGrammar},
		{"go.md", docaddress.ReasonGrammar},
		{"a b", docaddress.ReasonGrammar},
		{"é", docaddress.ReasonGrammar},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := docaddress.CheckName(tt.name)
			if got := reasonOf(t, err); got != tt.want {
				t.Fatalf("CheckName(%q) reason = %v (%v), want %v", tt.name, got, err, tt.want)
			}
			if err != nil {
				if ne, _ := errors.AsType[*docaddress.NameError](err); ne.Name != tt.name {
					t.Errorf("NameError.Name = %q, want %q", ne.Name, tt.name)
				}
			}
		})
	}
}

func TestCheckStoreName(t *testing.T) {
	tests := []struct {
		name string
		want docaddress.Reason
	}{
		{"p3bot", 0},
		{"p3bot-prompts", 0},
		{"att-store", 0},
		{strings.Repeat("a", docaddress.StoreNameMax), 0},
		{strings.Repeat("a", docaddress.StoreNameMax+1), docaddress.ReasonTooLong},
		{"", docaddress.ReasonEmpty},
		{"P3bot", docaddress.ReasonGrammar},
		{"p3bot@v1", docaddress.ReasonGrammar},
		{"p3bot:x", docaddress.ReasonGrammar},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := docaddress.CheckStoreName(tt.name)
			if got := reasonOf(t, err); got != tt.want {
				t.Fatalf("CheckStoreName(%q) reason = %v (%v), want %v", tt.name, got, err, tt.want)
			}
		})
	}
}

func TestAttachmentName(t *testing.T) {
	tests := []struct {
		filename string
		want     string
		reason   docaddress.Reason
	}{
		{filename: "archive.tar.gz", want: "archive-tar.gz"},
		{filename: "_README.txt", want: "readme.txt"},
		{filename: "Lock Sequence.SVG", want: "lock-sequence.svg"},
		{filename: "checkin--flow__v2.png", want: "checkin-flow-v2.png"},
		{filename: "café menu.pdf", want: "caf-menu.pdf"},
		{filename: "Éclair.png", want: "clair.png"},
		{filename: "İstanbul.png", want: "stanbul.png"},
		{filename: "\u212Aelvin.png", want: "elvin.png"},
		{filename: "a.\u212A", reason: docaddress.ReasonBadExtension},
		{filename: "notes.md", want: "notes.md"},
		{filename: "a." + strings.Repeat("x", docaddress.ExtensionMax), want: "a." + strings.Repeat("x", docaddress.ExtensionMax)},
		{filename: strings.Repeat("a", docaddress.NameMax) + ".png", want: strings.Repeat("a", docaddress.NameMax) + ".png"},
		{
			filename: strings.Repeat("a", docaddress.NameMax) + "." + strings.Repeat("x", docaddress.ExtensionMax),
			want:     strings.Repeat("a", docaddress.NameMax) + "." + strings.Repeat("x", docaddress.ExtensionMax),
		},
		{filename: "README", reason: docaddress.ReasonNoExtension},
		{filename: "trailing.", reason: docaddress.ReasonNoExtension},
		{filename: "", reason: docaddress.ReasonNoExtension},
		{filename: "a." + strings.Repeat("x", docaddress.ExtensionMax+1), reason: docaddress.ReasonBadExtension},
		{filename: "a.tar-gz", reason: docaddress.ReasonBadExtension},
		{filename: "a.pdé", reason: docaddress.ReasonBadExtension},
		{filename: ".bashrc", reason: docaddress.ReasonEmpty},
		{filename: "__.txt", reason: docaddress.ReasonEmpty},
		{filename: strings.Repeat("a", docaddress.NameMax+1) + ".png", reason: docaddress.ReasonTooLong},
		{filename: "att-x.png", reason: docaddress.ReasonReservedPrefix},
		{filename: "ATT_x.png", reason: docaddress.ReasonReservedPrefix},
	}
	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			got, err := docaddress.AttachmentName(tt.filename)
			if r := reasonOf(t, err); r != tt.reason {
				t.Fatalf("AttachmentName(%q) reason = %v (%v), want %v", tt.filename, r, err, tt.reason)
			}
			if got != tt.want {
				t.Fatalf("AttachmentName(%q) = %q, want %q", tt.filename, got, tt.want)
			}
			if err == nil && len(got) > docaddress.AttachmentNameMax {
				t.Errorf("len(AttachmentName) = %d, longer than AttachmentNameMax %d", len(got), docaddress.AttachmentNameMax)
			}
			if err != nil {
				if ne, _ := errors.AsType[*docaddress.NameError](err); ne.Name != tt.filename {
					t.Errorf("NameError.Name = %q, want the source file name %q", ne.Name, tt.filename)
				}
			}
		})
	}
}

func TestCheckAttachmentName(t *testing.T) {
	tests := []struct {
		name string
		want docaddress.Reason
	}{
		{"diagram.png", 0},
		{"archive-tar.gz", 0},
		{"notes.md", 0},
		{"a." + strings.Repeat("x", docaddress.ExtensionMax), 0},
		{"diagram", docaddress.ReasonNoExtension},
		{"diagram.", docaddress.ReasonNoExtension},
		{"", docaddress.ReasonNoExtension},
		{"diagram.PNG", docaddress.ReasonBadExtension},
		{"a." + strings.Repeat("x", docaddress.ExtensionMax+1), docaddress.ReasonBadExtension},
		{"archive.tar.gz", docaddress.ReasonGrammar},
		{"Diagram.png", docaddress.ReasonGrammar},
		{".png", docaddress.ReasonEmpty},
		{"att-x.png", docaddress.ReasonReservedPrefix},
		{strings.Repeat("a", docaddress.NameMax+1) + ".png", docaddress.ReasonTooLong},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := docaddress.CheckAttachmentName(tt.name)
			if got := reasonOf(t, err); got != tt.want {
				t.Fatalf("CheckAttachmentName(%q) reason = %v (%v), want %v", tt.name, got, err, tt.want)
			}
			if err != nil {
				if ne, _ := errors.AsType[*docaddress.NameError](err); ne.Name != tt.name {
					t.Errorf("NameError.Name = %q, want %q", ne.Name, tt.name)
				}
			}
		})
	}
}

func FuzzAttachmentName(f *testing.F) {
	for _, s := range []string{"archive.tar.gz", "_README.txt", "att-x.png", "README", "a.b.c", "..", "Ünïcode.TXT"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, filename string) {
		got, err := docaddress.AttachmentName(filename)
		if err != nil {
			if _, ok := errors.AsType[*docaddress.NameError](err); !ok {
				t.Fatalf("AttachmentName(%q) error %v is not a *NameError", filename, err)
			}
			return
		}
		stem, ext, ok := strings.Cut(got, ".")
		if !ok {
			t.Fatalf("AttachmentName(%q) = %q has no extension", filename, got)
		}
		if err := docaddress.CheckName(stem); err != nil {
			t.Fatalf("AttachmentName(%q) = %q: stem fails CheckName: %v", filename, got, err)
		}
		if err := docaddress.CheckAttachmentName(got); err != nil {
			t.Fatalf("AttachmentName(%q) = %q fails CheckAttachmentName: %v", filename, got, err)
		}
		if again, err := docaddress.AttachmentName(got); err != nil || again != got {
			t.Fatalf("AttachmentName(%q) = %q, %v; want it unchanged", got, again, err)
		}
		if ext == "" || len(ext) > docaddress.ExtensionMax || strings.ContainsFunc(ext, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < '0' || r > '9')
		}) {
			t.Fatalf("AttachmentName(%q) = %q: invalid extension", filename, got)
		}
	})
}
