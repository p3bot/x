package docstore

import (
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

const strayRow = "order: \"a0\"\ngone: \"old\"\ngone_list: [\"a\", \"b\"]\nnested: {a: 1}\ntitle: \"stray\"\nempty: []\n"

func TestUnsetUndeclared(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		setRow(t, s, st, strayRow)
		doc := Input{Text: idA}
		unset := func(field string) func() (Written, error) {
			return func() (Written, error) { return s.MetaUnset(t.Context(), doc, field) }
		}
		var fixes []string
		for _, r := range doctorOf(t, s).Results() {
			if r.Code != CheckUndeclaredField || r.Level != LevelWarning || r.Subject != "scratch:notes/plan" {
				t.Errorf("result = %+v", r)
			}
			fixes = append(fixes, r.Fix)
		}
		want := "run kb meta unset scratch:notes/plan gone|run kb meta unset scratch:notes/plan gone_list|" +
			"run kb meta unset scratch:notes/plan nested|run kb meta unset scratch:notes/plan title"
		if got := strings.Join(fixes, "|"); got != want {
			t.Errorf("fixes = %s", got)
		}
		for _, field := range []string{"none", "empty", "order", "created"} {
			_, err := s.MetaUnset(t.Context(), doc, field)
			wantCode(t, err, "INVALID_ARGUMENT", 2)
		}
		_, err := s.MetaSet(t.Context(), doc, "gone", "x")
		wantCode(t, err, "INVALID_ARGUMENT", 2)
		_, err = s.MetaRemove(t.Context(), doc, "gone_list", "a")
		wantCode(t, err, "INVALID_ARGUMENT", 2)

		write(t, s, st, WriteCommitted, unset("gone"))
		write(t, s, st, WriteCommitted, unset("nested"))
		_, err = s.MetaUnset(t.Context(), doc, "gone")
		wantCode(t, err, "INVALID_ARGUMENT", 2)

		co := checkOut(t, s, idA)
		write(t, s, st, WriteStaged, unset("gone_list"))
		for _, r := range doctorOf(t, s).Results() {
			// What is staged already would be refused as a field no longer held.
			if staged := strings.Contains(r.Problem, "gone_list"); staged == strings.Contains(r.Fix, "kb meta unset") || !strings.Contains(r.Fix, "kb checkin ") {
				t.Errorf("result = %+v", r)
			}
		}
		write(t, s, st, WriteStaged, unset("title"))
		checkIn(t, s, co.Path)
		wantCodes(t, doctorOf(t, s))
	})
}

func TestUndeclaredBesideOtherFaults(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		setRow(t, s, st, "order: \"a0\"\nstatus: \"bogus\"\ngone: \"old\"\n")
		h := doctorOf(t, s)
		wantCodes(t, h, "SCHEMA_INVALID", CheckUndeclaredField)
		wantHolds(t, "fix", resultOf(t, h, CheckUndeclaredField).Fix, "correct the rest of its metadata, as its own result says, then run kb meta unset")

		commitDocs(t, s, st, map[string]string{"config.cue": "broken"})
		for _, r := range doctorOf(t, s).Results() {
			if r.Code == CheckUndeclaredField {
				t.Errorf("judged with no schema: %+v", r)
			}
		}
	})
}

func TestRemovedFieldsCanBeCleared(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		config, err := s.CheckoutConfig(t.Context(), "scratch")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, config.Path, declared+"name: \"scratch\"\nfields: attachment: type: \"text\"\n")
		_, err = s.Checkin(t.Context(), config.Path)
		if p := wantCode(t, err, "CONFIG_REJECTED", 2); !strings.Contains(p.Message, "fields.attachment: a reserved name") {
			t.Errorf("message = %q", p.Message)
		}
		writeFile(t, config.Path, declared+"name: \"scratch\"\nfields: {}\n")
		checkIn(t, s, config.Path)
		wantCodes(t, doctorOf(t, s), CheckUndeclaredField, CheckUndeclaredField, CheckUndeclaredField)
		for _, field := range []string{"status", "summary", "tags"} {
			write(t, s, st, WriteCommitted, func() (Written, error) { return s.MetaUnset(t.Context(), Input{Text: idA}, field) })
		}
		wantCodes(t, doctorOf(t, s))
	})
}
