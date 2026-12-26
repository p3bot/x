package docstore

import (
	"errors"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

func (s *Stores) alias(t *testing.T, doc string, aliases ...string) func() (Written, error) {
	return func() (Written, error) { return s.AddAliases(t.Context(), Input{Text: doc}, aliases...) }
}

func TestAliasThatNamesAnotherDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		far := b.init(t, s, "far", "")
		commitDocs(t, s, far, map[string]string{idC + "-away.md": "away", rowPath(t, idC): "aliases: [\"far-1\"]\n"})
		fresh, err := s.Create(t.Context(), "scratch:notes/new")
		if err != nil {
			t.Fatal(err)
		}
		noTransactions(t, s)
		for alias, other := range map[string]string{idB: "scratch:notes/other", idC: "far:away", "far-1": "far:away", fresh.ID: fresh.ID} {
			_, err := s.alias(t, idA, "free-1", alias)()
			if p := wantCode(t, err, "CONFLICT", 5); !strings.Contains(p.Message, other) || !strings.Contains(p.Message, alias) {
				t.Errorf("%s: message = %q", alias, p.Message)
			}
		}
		s.unhook()
		write(t, s, st, WriteCommitted, s.alias(t, idA, "free-1", "free-2"))
		write(t, s, st, WriteUnchanged, s.alias(t, idA, "free-1"))
		if got := metaGet(t, s, "free-2").Address.String(); got != "scratch:notes/plan" {
			t.Errorf("free-2 names %s", got)
		}

		// One that another writer gave to a second document stays a no-op.
		commitDocs(t, s, far, map[string]string{rowPath(t, idC): "aliases: [\"free-1\"]\n"})
		write(t, s, st, WriteUnchanged, s.alias(t, idA, "free-1"))
		// The document's own alias at the head is not another's, though its checkout
		// does not have it yet.
		checkOut(t, s, "scratch:notes/plan")
		setRow(t, s, st, planRow+"aliases: [\"later-1\"]\n")
		write(t, s, st, WriteStaged, s.alias(t, idA, "later-1"))
	})
}

func TestAliasStagedForAnotherDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "other")
		write(t, s, st, WriteStaged, s.alias(t, idB, "abc-1"))
		write(t, s, st, WriteUnchanged, s.alias(t, idB, "abc-1"))
		noTransactions(t, s)
		_, err := s.alias(t, idA, "abc-1")()
		p := wantCode(t, err, "CONFLICT", 5)
		if !strings.Contains(p.Message, "scratch:notes/other") || detail(p, "checkout_path") != co.Path ||
			!strings.Contains(p.Fix, "kb checkin "+co.Path) || !strings.Contains(p.Fix, "kb discard "+co.Path) {
			t.Errorf("payload = %+v", p)
		}
		s.hook(hooks{readLock: func() error { return errors.New("unreachable") }})
		_, err = s.alias(t, idA, "abc-1")()
		wantCode(t, err, "UPSTREAM_ERROR", 75)
		s.unhook()

		// A checkout that lost its lock can never commit what it staged.
		if _, err := s.ForceRelease(t.Context(), Input{Text: idB}); err != nil {
			t.Fatal(err)
		}
		write(t, s, st, WriteCommitted, s.alias(t, idA, "abc-1"))
	})
}

// A staged row repeats the aliases of the row it was made from.
func TestAliasThatACheckoutOnlyCopied(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{rowPath(t, idB): "order: \"a1\"\naliases: [\"abc-1\"]\n"})
		checkOut(t, s, "other")
		write(t, s, st, WriteStaged, s.set(t, idB, "status", "accepted"))
		commitDocs(t, s, st, map[string]string{rowPath(t, idB): "order: \"a1\"\n"})
		write(t, s, st, WriteCommitted, s.alias(t, idA, "abc-1"))
	})
}

func TestAliasBesideABrokenStore(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		far := b.init(t, s, "far", "")
		head := headOf(t, s, st)
		hide(t, s, far)
		if _, err := s.alias(t, "scratch:notes/plan", "abc-1")(); err == nil || !strings.Contains(err.Error(), "store far") || headOf(t, s, st) != head {
			t.Errorf("error = %v", err)
		}
	})
}
