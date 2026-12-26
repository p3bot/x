package docstore

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitlock"
)

func TestLocks(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		if all, err := s.ListLocks(t.Context(), "scratch"); err != nil || len(all.Locks) != 0 || all.Notices != nil {
			t.Errorf("locks = %v, %v", all, err)
		}
		if got, err := s.GetLock(t.Context(), Input{Text: "pla"}); err != nil || got.Lock != nil || !got.ByFragment || got.ID != idA {
			t.Errorf("lock = %+v, %v", got, err)
		}
		b.init(t, s, "empty", "")
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine\n")
		lockElsewhere(t, s, st, idC)

		list, err := s.ListLocks(t.Context(), "scratch")
		all := list.Locks
		if err != nil || len(all) != 2 {
			t.Fatalf("locks = %v, %v", all, err)
		}
		if !slices.IsSortedFunc(all, func(a, b Lock) int { return a.Start.Compare(b.Start) }) {
			t.Errorf("locks are not oldest first: %+v", all)
		}
		for _, l := range all {
			address, holder := "scratch:notes/plan", "Ann Author"
			if l.ID == idC {
				address, holder = "", "Bob"
			}
			if got := l.Address.String(); (address == "" && l.Address.Store() != "") || (address != "" && got != address) || l.Holder != holder ||
				l.Kind != gitlock.KindCheckout || l.Token == "" || l.Start.IsZero() || l.Limit != 0 || l.Store != st {
				t.Errorf("lock = %+v", l)
			}
		}
		got, err := s.GetLock(t.Context(), Input{Text: "pla"})
		if err != nil || got.Lock == nil || got.Lock.Host != "laptop" || got.Lock.PID != 42 || !got.ByFragment || got.ID != idA || got.Address.String() != "scratch:notes/plan" {
			t.Errorf("lock = %+v, %v", got, err)
		}
		if got, err := s.GetLock(t.Context(), Input{Text: idC}); err != nil || got.Lock == nil || got.Lock.Holder != "Bob" || got.Store != st || got.ID != idC || got.Address.Store() != "" {
			t.Errorf("lock = %+v, %v", got, err)
		}

		_, err = s.ForceRelease(t.Context(), Input{Text: "pla"})
		wantCode(t, err, "NOT_FOUND", 3)
		_, err = s.ForceRelease(t.Context(), Input{Text: "zzzzzzzzz2"})
		wantCode(t, err, "NOT_FOUND", 3)
		s.settings.Stores = map[string]StoreSettings{"scratch": {ReadOnly: true}}
		for _, doc := range []string{idA, idC} {
			_, err = s.ForceRelease(t.Context(), Input{Text: doc})
			wantCode(t, err, "READONLY", 4)
		}
		s.settings.Stores = nil

		s.hook(hooks{readLock: func() error { return errors.New("unreachable") }})
		_, err = s.ForceRelease(t.Context(), Input{Text: idC})
		wantCode(t, err, "UPSTREAM_ERROR", 75)
		s.unhook()

		// It is allowed under every policy.
		commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", docformat.PolicyReadonly, testFields)})
		for doc, holder := range map[string]string{"scratch:notes/plan": "Ann Author", idC: "Bob"} {
			out, err := s.ForceRelease(t.Context(), Input{Text: doc})
			if err != nil || out.Lock == nil || out.Lock.Holder != holder || out.ID != out.Lock.ID || out.Cost.HostWrites != 1 {
				t.Errorf("release of %s = %+v, %v", doc, out, err)
			}
		}
		if left := locksOf(t, s, st); len(left) > 0 {
			t.Errorf("locks = %v", left)
		}
		if out, err := s.ForceRelease(t.Context(), Input{Text: idA}); err != nil || out.Lock != nil || out.ID != idA {
			t.Errorf("release of no lock = %+v, %v", out, err)
		}
		commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", docformat.PolicyExclusive, testFields)})
		if p, _ := refuseCheckin(t, s, st, co.Path, "FENCED", 5, "checkout"); !strings.Contains(p.Fix, "kb get") {
			t.Errorf("fix = %q", p.Fix)
		}
	})
}

func TestLockOfAnUnregisteredDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"loose.md": "x"})
		if got, err := s.GetLock(t.Context(), Input{Text: "scratch:loose"}); err != nil || got.Lock != nil || got.ID != "" {
			t.Errorf("lock = %+v, %v", got, err)
		}
		co := checkOut(t, s, "scratch:loose")
		if got, err := s.GetLock(t.Context(), Input{Text: "scratch:loose"}); err != nil || got.Lock == nil || got.Lock.ID != co.ID || got.ID != co.ID {
			t.Errorf("lock = %+v, %v", got, err)
		}
		if out, err := s.ForceRelease(t.Context(), Input{Text: "scratch:loose"}); err != nil || out.Lock == nil || out.ID != co.ID {
			t.Errorf("release = %+v, %v", out, err)
		}
		if got, err := s.GetLock(t.Context(), Input{Text: "scratch:loose"}); err != nil || got.Lock != nil || got.ID != co.ID {
			t.Errorf("lock = %+v, %v, want the reserved id with no lock", got, err)
		}
	})
}

func TestLockOfADocumentWithNoAddress(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"odd\tdir/" + idC + "-odd.md": "x"})
		if got, err := s.GetLock(t.Context(), Input{Text: idC}); err != nil || got.Lock != nil || got.ID != idC || got.Address != (docaddress.Address{}) {
			t.Errorf("lock = %+v, %v", got, err)
		}
		made, err := s.Create(t.Context(), "scratch:draft")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetLock(t.Context(), Input{Text: made.ID}); err != nil || got.Lock == nil || got.ID != made.ID || got.Address != (docaddress.Address{}) {
			t.Errorf("lock of a new document = %+v, %v", got, err)
		}
	})
}
