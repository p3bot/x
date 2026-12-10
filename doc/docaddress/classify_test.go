package docaddress_test

import (
	"fmt"
	"testing"

	"github.com/p3bot/x/doc/docaddress"
)

func TestIsID(t *testing.T) {
	tests := []struct {
		s    string
		id   bool
		ckid bool
	}{
		{s: "abcdefghjk", id: true},
		{s: "sv9qk2m7xp", id: true},
		{s: "z234567892", id: true},
		{s: "abcd", ckid: true},
		{s: "k2m7", ckid: true},
		{s: "abcdefghi1"},
		{s: "abcdefghjl"},
		{s: "abcdefghjo"},
		{s: "abcdefghj0"},
		{s: "abcdefghj1"},
		{s: "2bcdefghjk"},
		{s: "2bcd"},
		{s: "abcdefghjK"},
		{s: "Abcd"},
		{s: "abcdefghj"},
		{s: "abcdefghjkm"},
		{s: "abc"},
		{s: "abcde"},
		{s: ""},
	}
	for _, tt := range tests {
		t.Run(tt.s, func(t *testing.T) {
			if got := docaddress.IsID(tt.s); got != tt.id {
				t.Errorf("IsID(%q) = %v, want %v", tt.s, got, tt.id)
			}
			if got := docaddress.IsCkid(tt.s); got != tt.ckid {
				t.Errorf("IsCkid(%q) = %v, want %v", tt.s, got, tt.ckid)
			}
		})
	}
}

func TestIDAlphabet(t *testing.T) {
	if n := len(docaddress.IDAlphabet); n != 31 {
		t.Errorf("len(IDAlphabet) = %d, want 31", n)
	}
	if n := len(docaddress.IDLetters); n != 23 {
		t.Errorf("len(IDLetters) = %d, want 23", n)
	}
	for _, c := range "ilo01" {
		for _, s := range []string{docaddress.IDAlphabet, docaddress.IDLetters} {
			for _, a := range s {
				if a == c {
					t.Errorf("alphabet %q holds %q", s, c)
				}
			}
		}
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		arg  string
		want docaddress.Kind
	}{
		{"./notes", docaddress.KindFilesystem},
		{"../notes", docaddress.KindFilesystem},
		{"/home/grant/x", docaddress.KindFilesystem},
		{"~/x", docaddress.KindFilesystem},
		{"~", docaddress.KindFilesystem},
		{"/p3bot:x", docaddress.KindFilesystem},
		{"./abcdefghjk", docaddress.KindFilesystem},
		{".", docaddress.KindFilesystem},
		{"..", docaddress.KindFilesystem},
		{`\notes`, docaddress.KindFilesystem},
		{`.\notes`, docaddress.KindFilesystem},
		{`..\notes`, docaddress.KindFilesystem},
		{`C:\notes`, docaddress.KindFilesystem},
		{"C:/notes", docaddress.KindFilesystem},
		{`c:\x`, docaddress.KindFilesystem},
		{"c:/x", docaddress.KindFilesystem},
		{"C:notes", docaddress.KindFilesystem},
		{"C:", docaddress.KindFilesystem},
		{"p3bot:x", docaddress.KindAddress},
		{"p3bot:", docaddress.KindAddress},
		{"p3bot:a//b", docaddress.KindAddress},
		{"c:notes", docaddress.KindAddress},
		{"c:", docaddress.KindAddress},
		{":", docaddress.KindAddress},
		{"abcdefghjk:x", docaddress.KindAddress},
		{"abcdefghjk", docaddress.KindID},
		{"golang", docaddress.KindPath},
		{"roles/golang", docaddress.KindPath},
		{"abcd", docaddress.KindPath},
		{"ABCDEFGHJK", docaddress.KindPath},
		{".notes", docaddress.KindPath},
		{"", docaddress.KindPath},
	}
	for _, tt := range tests {
		t.Run(tt.arg, func(t *testing.T) {
			if got := docaddress.Classify(tt.arg); got != tt.want {
				t.Errorf("Classify(%q) = %v, want %v", tt.arg, got, tt.want)
			}
		})
	}
}

func TestEnumNames(t *testing.T) {
	tests := []struct {
		value fmt.Stringer
		want  string
	}{
		{docaddress.ReasonEmpty, "empty"},
		{docaddress.ReasonTooLong, "too-long"},
		{docaddress.ReasonReservedPrefix, "reserved-prefix"},
		{docaddress.ReasonGrammar, "grammar"},
		{docaddress.ReasonNoExtension, "no-extension"},
		{docaddress.ReasonBadExtension, "bad-extension"},
		{docaddress.Reason(0), "Reason(0)"},
		{docaddress.AddressMissingColon, "missing-colon"},
		{docaddress.AddressBadStore, "bad-store"},
		{docaddress.AddressBadRev, "bad-rev"},
		{docaddress.AddressBadPath, "bad-path"},
		{docaddress.AddressNotExact, "not-exact"},
		{docaddress.AddressReason(0), "AddressReason(0)"},
		{docaddress.KindFilesystem, "filesystem"},
		{docaddress.KindAddress, "address"},
		{docaddress.KindID, "id"},
		{docaddress.KindPath, "path"},
		{docaddress.Kind(0), "Kind(0)"},
	}
	for _, tt := range tests {
		if got := tt.value.String(); got != tt.want {
			t.Errorf("String() = %q, want %q", got, tt.want)
		}
	}
}
