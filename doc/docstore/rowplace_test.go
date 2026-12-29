package docstore

import (
	"os"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/internal/gittest"
)

// oldRow is where v0.17.0 and earlier kept the row of idA.
const oldRow = ".meta/58/" + idA + ".cue"

// misplaceRow moves the row of idA to oldRow, and placeRow moves it back, as the
// user does with git.
func misplaceRow(t *testing.T, s *Stores, st Store) {
	t.Helper()
	commitDocs(t, s, st, map[string]string{oldRow: committed(t, s, st, rowPath(t, idA)), rowPath(t, idA): gone})
}

func placeRow(t *testing.T, s *Stores, st Store) {
	t.Helper()
	commitDocs(t, s, st, map[string]string{rowPath(t, idA): committed(t, s, st, oldRow), oldRow: gone})
}

func hostHeadOf(t *testing.T, s *Stores, st Store) string {
	t.Helper()
	return gittest.Run(t, hostDir(t, s, st), "rev-parse", "HEAD")
}

func wantMisplaced(t *testing.T, what string, err error) fault.ErrorPayload {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error", what)
	}
	p := wantCode(t, err, "SCHEMA_INVALID", 5)
	wantHolds(t, what+" problem", p.Message, ".docstore/"+oldRow)
	wantInOrder(t, p.Fix, "ask the user to move .docstore/"+oldRow+" to .docstore/"+rowPath(t, idA), "then ")
	return p
}

// metadataWrites is each write of the metadata of idA. The removals would find
// nothing to change in a row that is read as empty.
func metadataWrites(t *testing.T, s *Stores) map[string]func() error {
	in := Input{Text: idA}
	return map[string]func() error{
		"set":    func() error { _, err := s.MetaSet(t.Context(), in, "status", "accepted"); return err },
		"unset":  func() error { _, err := s.MetaUnset(t.Context(), in, "summary"); return err },
		"remove": func() error { _, err := s.MetaRemove(t.Context(), in, "tags", "x"); return err },
		"order":  func() error { _, err := s.Order(t.Context(), in, Place{Rank: RankLast}); return err },
	}
}

func TestAMisplacedRowIsNotReadAsNoMetadata(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		misplaceRow(t, s, st)
		head := hostHeadOf(t, s, st)
		_, err := s.MetaGet(t.Context(), Input{Text: idA})
		p := wantMisplaced(t, "meta get", err)
		if synced := strings.Contains(p.Fix, "sync"); synced != st.hosted() {
			t.Errorf("fix = %q", p.Fix)
		}
		for name, write := range metadataWrites(t, s) {
			wantMisplaced(t, name, write())
		}
		_, err = s.Move(t.Context(), Input{Text: idA}, "scratch:ideas/plan", nil)
		wantMisplaced(t, "move", err)
		if now := hostHeadOf(t, s, st); now != head {
			t.Errorf("a refused write moved the head from %s to %s", head, now)
		}

		page, err := s.Search(t.Context(), SearchRequest{Terms: "plan"})
		if err != nil || page.Total != 1 {
			t.Errorf("search = %+v, %v; want the document", page, err)
		}
		if got := body(t, s, idA); got != "plan\n" {
			t.Errorf("body = %q", got)
		}
		if _, err := s.Move(t.Context(), Input{Text: idA}, "scratch:notes/renamed", nil); err != nil {
			t.Errorf("a rename, which has no use of the row: %v", err)
		}

		placeRow(t, s, st)
		if got := metaGet(t, s, idA).Document.Row; got["summary"].String() == "" {
			t.Errorf("row = %v", got)
		}
		for name, write := range metadataWrites(t, s) {
			if err := write(); err != nil {
				t.Errorf("%s after the move: %v", name, err)
			}
		}
	})
}

func TestAMisplacedRowStopsWhatACheckoutStages(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		misplaceRow(t, s, st)
		co := checkOut(t, s, "plan")
		for name, write := range metadataWrites(t, s) {
			wantMisplaced(t, "staged "+name, write())
		}

		// The base of this checkout stays the commit with the misplaced row, so only
		// a field that the row does not hold merges without a conflict.
		placeRow(t, s, st)
		if _, err := s.MetaAdd(t.Context(), Input{Text: idA}, "area", "cli"); err != nil {
			t.Fatal(err)
		}
		misplaceRow(t, s, st)
		_, err := s.Checkin(t.Context(), co.Path)
		wantMisplaced(t, "checkin", err)
		if !exists(t, co.Path) {
			t.Fatal("the refused checkin ended the checkout")
		}
		placeRow(t, s, st)
		checkIn(t, s, co.Path)
		row := committed(t, s, st, rowPath(t, idA))
		wantHolds(t, "row", row, `"cli"`, `"draft"`, `"old"`, `"x"`, createdAt)
	})
}

func TestABodyCheckinWithAMisplacedRow(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		misplaceRow(t, s, st)
		co := checkOut(t, s, "plan")
		if err := os.WriteFile(co.Path, []byte("new plan\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checkIn(t, s, co.Path)
		if got := committed(t, s, st, oldRow); !strings.Contains(got, createdAt) {
			t.Errorf("misplaced row = %q", got)
		}
	})
}

func TestDoctorMisplacedRow(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		misplaceRow(t, s, st)
		h := doctorOf(t, s)
		wantCodes(t, h, CheckMisplacedRow)
		r := resultOf(t, h, CheckMisplacedRow)
		want := ".docstore/" + rowPath(t, idA)
		if r.Subject != "scratch:"+oldRow || r.Level != LevelWarning {
			t.Errorf("result = %+v", r)
		}
		wantHolds(t, "problem", r.Problem, "scratch:notes/plan", want)
		wantHolds(t, "fix", r.Fix, "ask the user to move it to "+want+" ")

		// A row in place is the one that is read, so the other is merged into it.
		commitDocs(t, s, st, map[string]string{rowPath(t, idA): "order: \"a0\"\n"})
		h = doctorOf(t, s)
		wantCodes(t, h, CheckMisplacedRow)
		wantInOrder(t, resultOf(t, h, CheckMisplacedRow).Fix, "add to "+want, "only .docstore/"+oldRow+" has", "remove that file")
		if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
			t.Errorf("a write with a row in place: %v", err)
		}

		commitDocs(t, s, st, map[string]string{rowPath(t, idA): gone, ".meta/zz/" + idA + ".cue": planRow})
		var fixes []string
		for _, r := range doctorOf(t, s).Results() {
			fixes = append(fixes, r.Fix)
		}
		if all := strings.Join(fixes, "\n"); len(fixes) != 2 || strings.Count(all, "to move it to") != 1 || strings.Count(all, "add to "+want) != 1 {
			t.Errorf("fixes of two misplaced rows = %q", fixes)
		}

		commitDocs(t, s, st, map[string]string{".meta/zz/" + idA + ".cue": gone, planFile: gone})
		h = doctorOf(t, s)
		wantCodes(t, h, CheckOwnerlessRow)
		wantHolds(t, "problem", resultOf(t, h, CheckOwnerlessRow).Problem, oldRow)
	})
}

// The check needs only the paths of the head, so it runs where a clone lacks the
// content that the other checks read.
func TestDoctorMisplacedRowOfACloneThatLacksContent(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s := b.stores(t)
	st := b.init(t, s, "team", "")
	hostCommit(t, b, st, map[string]string{planFile: "plan\n", oldRow: planRow, "notes/" + idB + "-other.md": "x", rowPath(t, idB): "order: \"b0\"\n"})
	commit := hostHeadOf(t, s, st)
	fetchCommit(t, s, st, commit)
	followAsSync(t, s, st, commit)
	s.hook(hooks{repoInfo: func() error { return fault.CodeUpstreamError.New("the host is down", "run the command again") }})
	h := doctorOf(t, s)
	wantCodes(t, h, CheckIncomplete, CheckMisplacedRow)
	wantHolds(t, "problem", resultOf(t, h, CheckIncomplete).Problem, "the store's documents were not judged")
	lacked, err := s.repo(st).lacking(t.Context(), []treeFile{{path: oldRow, blob: b.blobs(t, s, st, oldRow)[0]}})
	if err != nil || len(lacked) != 1 {
		t.Errorf("the clone lacks %v, %v; want the misplaced row still lacked", lacked, err)
	}
}

// A fix that writes a row has the misplaced one moved first, since the store
// refuses the write until then.
func TestDoctorFixesMoveAMisplacedRowFirst(t *testing.T) {
	t.Parallel()
	s, st := doctorStore(t, docformat.PolicyExclusive)
	stale := checkOut(t, s, "plan")
	forceRelease(t, s, st, idA)
	misplaceRow(t, s, st)
	wantInOrder(t, resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix,
		"move its metadata row, as its own result says", "run kb checkout", "run kb discard "+stale.Path)
}
