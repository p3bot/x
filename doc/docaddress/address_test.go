package docaddress_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docaddress"
)

type parts struct{ store, rev, path string }

func partsOf(a docaddress.Address) parts { return parts{a.Store(), a.Rev(), a.Path()} }

func TestParseRoundTrip(t *testing.T) {
	tests := []struct {
		in   string
		want parts
	}{
		{"p3bot:", parts{store: "p3bot"}},
		{"p3bot:GO", parts{store: "p3bot", path: "GO"}},
		{"p3bot:roles/golang", parts{store: "p3bot", path: "roles/golang"}},
		{"p3bot:rol/gol", parts{store: "p3bot", path: "rol/gol"}},
		{"p3bot:a:b", parts{store: "p3bot", path: "a:b"}},
		{"p3bot:a@b", parts{store: "p3bot", path: "a@b"}},
		{"p3bot:...", parts{store: "p3bot", path: "..."}},
		{
			"p3bot-prompts@v1.2.0:roles/golang/assistant",
			parts{store: "p3bot-prompts", rev: "v1.2.0", path: "roles/golang/assistant"},
		},
		{"p3bot@v1:", parts{store: "p3bot", rev: "v1"}},
		{"p3bot@release/2026_12-A:x", parts{store: "p3bot", rev: "release/2026_12-A", path: "x"}},
		{"p3bot@a1b2c3d:x", parts{store: "p3bot", rev: "a1b2c3d", path: "x"}},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := docaddress.Parse(tt.in)
			if err != nil {
				t.Fatalf("Parse(%q) error: %v", tt.in, err)
			}
			if p := partsOf(got); p != tt.want {
				t.Fatalf("Parse(%q) = %+v, want %+v", tt.in, p, tt.want)
			}
			if s := got.String(); s != tt.in {
				t.Fatalf("String() = %q, want %q", s, tt.in)
			}
			if got.Pinned() != (tt.want.rev != "") {
				t.Fatalf("Pinned() = %v for rev %q", got.Pinned(), tt.want.rev)
			}
			built, err := docaddress.New(tt.want.store, tt.want.rev, tt.want.path)
			if err != nil {
				t.Fatalf("New(%+v) error: %v", tt.want, err)
			}
			if built != got {
				t.Fatalf("New(%+v) = %q, want it equal to Parse(%q)", tt.want, built, tt.in)
			}
		})
	}
}

func TestNewRefusesUncoded(t *testing.T) {
	tests := []struct {
		name      string
		in        parts
		reason    docaddress.AddressReason
		nameError bool
	}{
		{"empty store", parts{path: "x"}, docaddress.AddressBadStore, true},
		{"bad store", parts{store: "P3bot", path: "x"}, docaddress.AddressBadStore, true},
		{"bad rev", parts{store: "p3bot", rev: "-x", path: "y"}, docaddress.AddressBadRev, false},
		{"doubled slash", parts{store: "p3bot", path: "a//b"}, docaddress.AddressBadPath, false},
		{"dot segment", parts{store: "p3bot", path: "../x"}, docaddress.AddressBadPath, false},
		{"control byte", parts{store: "p3bot", path: "a\nb"}, docaddress.AddressBadPath, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := docaddress.New(tt.in.store, tt.in.rev, tt.in.path)
			if err == nil {
				t.Fatalf("New(%+v) = %q, want an error", tt.in, a)
			}
			if a != (docaddress.Address{}) {
				t.Errorf("New(%+v) returned %q with its error, want the zero Address", tt.in, a)
			}
			ae, ok := errors.AsType[*docaddress.AddressError](err)
			if !ok || ae.Reason != tt.reason {
				t.Fatalf("New(%+v) error %v, want an *AddressError with reason %v", tt.in, err, tt.reason)
			}
			if code := fault.Payload(err).Code; code != fault.CodeUnknown.String() {
				t.Errorf("New(%+v) error code = %s, want none (UNKNOWN)", tt.in, code)
			}
			if _, ok := errors.AsType[*docaddress.NameError](err); ok != tt.nameError {
				t.Errorf("New(%+v) wraps a NameError = %v, want %v", tt.in, ok, tt.nameError)
			}
		})
	}
}

func TestZeroAddress(t *testing.T) {
	var zero docaddress.Address
	if s := zero.String(); s != "" {
		t.Errorf("zero String() = %q, want empty", s)
	}
	if _, err := docaddress.Parse(zero.String()); err == nil {
		t.Error("Parse of the zero Address's text succeeded, want it refused")
	}
}

func TestTextEncoding(t *testing.T) {
	type doc struct {
		Address  docaddress.Address `json:"address"`
		Resolved docaddress.Address `json:"resolved"`
	}
	a, err := docaddress.Parse("p3bot-prompts@v1.2.0:roles/golang/assistant")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(doc{Address: a})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"address":"p3bot-prompts@v1.2.0:roles/golang/assistant","resolved":""}`
	if string(data) != want {
		t.Fatalf("json.Marshal = %s, want %s", data, want)
	}
	var back doc
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Address != a || back.Resolved != (docaddress.Address{}) {
		t.Fatalf("json round trip = %+v, want address %q and a zero resolved", back, a)
	}
	err = json.Unmarshal([]byte(`{"address":"p3bot:a//b"}`), &back)
	if code := fault.Payload(err).Code; code != fault.CodeInvalidArgument.String() {
		t.Fatalf("decoding a malformed address: code %s (%v), want INVALID_ARGUMENT", code, err)
	}
}

func TestParseMalformed(t *testing.T) {
	tests := []struct {
		in     string
		reason docaddress.AddressReason
	}{
		{"p3bot:a//b", docaddress.AddressBadPath},
		{"p3bot:/a", docaddress.AddressBadPath},
		{"p3bot:a/", docaddress.AddressBadPath},
		{"p3bot:../x", docaddress.AddressBadPath},
		{"p3bot:a/./b", docaddress.AddressBadPath},
		{"p3bot:a/..", docaddress.AddressBadPath},
		{"p3bot@:x", docaddress.AddressBadRev},
		{"p3bot@-x:y", docaddress.AddressBadRev},
		{"p3bot@.x:y", docaddress.AddressBadRev},
		{"p3bot@a..b:y", docaddress.AddressBadRev},
		{"p3bot@v1 0:y", docaddress.AddressBadRev},
		{"p3bot@v1@v2:y", docaddress.AddressBadRev},
		{"p3bot@v1~1:y", docaddress.AddressBadRev},
		{":x", docaddress.AddressBadStore},
		{"@v1:x", docaddress.AddressBadStore},
		{"P3bot:x", docaddress.AddressBadStore},
		{"p3_bot:x", docaddress.AddressBadStore},
		{strings.Repeat("a", docaddress.StoreNameMax+1) + ":x", docaddress.AddressBadStore},
		{"p3bot", docaddress.AddressMissingColon},
		{"", docaddress.AddressMissingColon},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			_, err := docaddress.Parse(tt.in)
			assertInvalidArgument(t, err, tt.in, tt.reason)
		})
	}
}

func TestParseControlBytes(t *testing.T) {
	tests := []struct {
		in, detail string
		reason     docaddress.AddressReason
	}{
		{"p3bot:hello\nworld", "p3bot:hello?world", docaddress.AddressBadPath},
		{"p3bot:a\x00b", "p3bot:a?b", docaddress.AddressBadPath},
		{"p3bot:a\x7fb", "p3bot:a?b", docaddress.AddressBadPath},
		{"p3bot:a\tb", "p3bot:a?b", docaddress.AddressBadPath},
		{"no-colon\nmore", "no-colon?more", docaddress.AddressMissingColon},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			a, err := docaddress.Parse(tt.in)
			if a != (docaddress.Address{}) {
				t.Fatalf("Parse(%q) = %q, want the zero Address", tt.in, a)
			}
			p := fault.Payload(err)
			if p.Code != fault.CodeInvalidArgument.String() {
				t.Fatalf("code = %s, want INVALID_ARGUMENT (%v)", p.Code, err)
			}
			if p.Fix != wantFix[tt.reason] {
				t.Errorf("fix = %q, want %q", p.Fix, wantFix[tt.reason])
			}
			if got := p.Details; len(got) != 1 || got[0][0] != "address" || got[0][1] != tt.detail {
				t.Errorf("details = %q, want address %q", got, tt.detail)
			}
			if strings.ContainsAny(tt.detail, "\n\t\x00\x7f") {
				t.Errorf("detail %q still holds a control byte", tt.detail)
			}
			ae, ok := errors.AsType[*docaddress.AddressError](err)
			if !ok || ae.Address != tt.in || ae.Reason != tt.reason {
				t.Fatalf("error %v, want *AddressError address %q reason %v", err, tt.in, tt.reason)
			}
		})
	}
	if _, err := docaddress.Parse("p3bot:hello world"); err != nil {
		t.Fatalf("Parse of a space in the path: %v, want success", err)
	}
	if _, err := docaddress.Parse("p3bot:GO"); err != nil {
		t.Fatalf("Parse of an uppercase fragment: %v, want success", err)
	}
}

func TestParseMalformedStoreWrapsCauses(t *testing.T) {
	_, err := docaddress.Parse("P3bot:x")
	ne, ok := errors.AsType[*docaddress.NameError](err)
	if !ok || ne.Name != "P3bot" || ne.Reason != docaddress.ReasonGrammar {
		t.Fatalf("Parse error %v does not wrap the store's NameError", err)
	}
	ae, ok := errors.AsType[*docaddress.AddressError](err)
	if !ok || ae.Reason != docaddress.AddressBadStore || ae.Address != "P3bot:x" {
		t.Fatalf("Parse error %v does not wrap an AddressError for the store", err)
	}
}

// wantFix is the fix text each refusal reason must carry.
var wantFix = map[docaddress.AddressReason]string{
	docaddress.AddressMissingColon: "write the address as store:path or store@rev:path",
	docaddress.AddressBadStore: "use a store name of lowercase letters and digits in hyphen-separated words, " +
		"1 to 32 characters",
	docaddress.AddressBadRev: `use a non-empty revision that does not start with "-" or ".", contains no "..", ` +
		`and uses only letters, digits, ".", "_", "/", and "-", or drop the "@"`,
	docaddress.AddressBadPath: `use an empty path or "/"-separated segments, none empty, ".", or "..", and no control characters`,
	docaddress.AddressNotExact: "name a document with a full path of lowercase, hyphen-separated names, " +
		`each 1 to 64 characters and not starting with "att-" (for example store:roles/golang)`,
}

func assertInvalidArgument(t *testing.T, err error, address string, reason docaddress.AddressReason) {
	t.Helper()
	if err == nil {
		t.Fatalf("%q: no error, want INVALID_ARGUMENT", address)
	}
	p := fault.Payload(err)
	if p.Code != fault.CodeInvalidArgument.String() {
		t.Fatalf("%q: payload code = %s, want %s (%v)", address, p.Code, fault.CodeInvalidArgument, err)
	}
	if p.Exit() != fault.ExitUsage {
		t.Errorf("%q: exit = %d, want %d", address, p.Exit(), fault.ExitUsage)
	}
	if p.Fix != wantFix[reason] {
		t.Errorf("%q: fix = %q, want %q", address, p.Fix, wantFix[reason])
	}
	if want := [][2]string{{"address", address}}; !slices.Equal(p.Details, want) {
		t.Errorf("%q: details = %q, want %q", address, p.Details, want)
	}
	if ae, ok := errors.AsType[*docaddress.AddressError](err); !ok || ae.Address != address || ae.Reason != reason {
		t.Errorf("%q: error %v does not wrap an *AddressError naming the address with reason %v", address, err, reason)
	}
}

func TestCheckExact(t *testing.T) {
	tests := []struct {
		in        string
		ok        bool
		nameError bool
	}{
		{in: "p3bot:roles/golang", ok: true},
		{in: "p3bot-prompts@v1.2.0:roles/golang/assistant", ok: true},
		{in: "p3bot:golang", ok: true},
		{in: "p3bot:GO", nameError: true},
		{in: "p3bot:roles/att-x", nameError: true},
		{in: "p3bot:roles/go_lang", nameError: true},
		{in: "p3bot:a:b", nameError: true},
		{in: "p3bot@v1:"},
		{in: "p3bot:"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			a, err := docaddress.Parse(tt.in)
			if err != nil {
				t.Fatalf("Parse(%q) error: %v", tt.in, err)
			}
			err = a.CheckExact()
			if tt.ok {
				if err != nil {
					t.Fatalf("CheckExact(%q) error: %v", tt.in, err)
				}
				return
			}
			assertInvalidArgument(t, err, tt.in, docaddress.AddressNotExact)
			if _, ok := errors.AsType[*docaddress.NameError](err); ok != tt.nameError {
				t.Errorf("CheckExact(%q) wraps a NameError = %v, want %v", tt.in, ok, tt.nameError)
			}
		})
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"p3bot:", "p3bot:GO", "p3bot-prompts@v1.2.0:roles/golang/assistant",
		"p3bot:a//b", "p3bot:/a", "p3bot:../x", "p3bot@:x", "p3bot@-x:y", "a@b@c:d:e",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		a, err := docaddress.Parse(s)
		if err != nil {
			if code := fault.Payload(err).Code; code != fault.CodeInvalidArgument.String() {
				t.Fatalf("Parse(%q) error code = %s, want INVALID_ARGUMENT", s, code)
			}
			return
		}
		if got := a.String(); got != s {
			t.Fatalf("Parse(%q).String() = %q", s, got)
		}
		if b, err := docaddress.New(a.Store(), a.Rev(), a.Path()); err != nil || b != a {
			t.Fatalf("New from Parse(%q) = %q, %v; want the same Address", s, b, err)
		}
		if docaddress.CheckStoreName(a.Store()) != nil {
			t.Fatalf("Parse(%q) accepted store %q", s, a.Store())
		}
		if a.Pinned() && (strings.HasPrefix(a.Rev(), "-") || strings.HasPrefix(a.Rev(), ".") ||
			strings.Contains(a.Rev(), "..") || strings.ContainsFunc(a.Rev(), func(r rune) bool {
			return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/-", r)
		})) {
			t.Fatalf("Parse(%q) accepted rev %q", s, a.Rev())
		}
		if strings.HasPrefix(a.Path(), "/") || strings.HasSuffix(a.Path(), "/") || strings.Contains(a.Path(), "//") {
			t.Fatalf("Parse(%q) accepted path %q", s, a.Path())
		}
		for i := 0; i < len(a.Path()); i++ {
			if c := a.Path()[i]; c < 0x20 || c == 0x7F {
				t.Fatalf("Parse(%q) accepted path %q with a control byte", s, a.Path())
			}
		}
		if a.CheckExact() == nil {
			for seg := range strings.SplitSeq(a.Path(), "/") {
				if docaddress.CheckName(seg) != nil {
					t.Fatalf("CheckExact(%q) accepted segment %q", s, seg)
				}
			}
		}
	})
}
