package docstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
)

func TestUnwritableAgentRoot(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{"notes/" + idA + "-att-x.png": "png"})
		copies, reads := s.layout.copiesRoot(), s.layout.readsRoot()
		for _, dir := range []string{copies, reads} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		for name, tc := range map[string]struct {
			dir string
			run func() error
		}{
			"checkout":   {copies, func() error { _, err := s.Checkout(t.Context(), Input{Text: idA}); return err }},
			"create":     {copies, func() error { _, err := s.Create(t.Context(), "scratch:notes/new"); return err }},
			"attachment": {reads, func() error { _, err := s.GetAttachment(t.Context(), Input{Text: idA}, "x.png"); return err }},
		} {
			restore := restrict(t, tc.dir, 0o500)
			p := wantCode(t, tc.run(), "AGENT_ROOT_UNWRITABLE", 78)
			if want := resultOf(t, doctorOf(t, s), "AGENT_ROOT_UNWRITABLE"); p.Fix != want.Fix || !strings.Contains(p.Fix, tc.dir) {
				t.Errorf("%s: fix = %q, doctor's is %q", name, p.Fix, want.Fix)
			}
			wantNothingLeft(t, s, st)
			restore()
			if err := tc.run(); err != nil {
				t.Errorf("%s once writable: %v", name, err)
			}
			list, err := s.ListCheckouts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, co := range list {
				if _, err := s.Discard(t.Context(), co.Path); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

func TestUnwritableCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _ := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		dir := filepath.Dir(co.Path)
		source := filepath.Join(t.TempDir(), "x.png")
		writeFile(t, source, "png")
		attach := func() error { _, err := s.Attach(t.Context(), co.Path, source, ""); return err }
		discard := func() error { _, err := s.Discard(t.Context(), co.Path); return err }

		restore := restrict(t, dir, 0o500)
		for name, run := range map[string]func() error{"attach": attach, "discard": discard} {
			// Another agent root would not hold this checkout.
			if p := wantCode(t, run(), "AGENT_ROOT_UNWRITABLE", 78); !strings.Contains(p.Fix, "make "+dir+" writable") || strings.Contains(p.Fix, "another agent root") {
				t.Errorf("%s: fix = %q", name, p.Fix)
			}
		}
		restore()
		restore = restrict(t, filepath.Dir(dir), 0o500)
		if p := wantCode(t, discard(), "AGENT_ROOT_UNWRITABLE", 78); !strings.Contains(p.Fix, "make "+filepath.Dir(dir)+" writable") {
			t.Errorf("parent: fix = %q", p.Fix)
		}
		restore()
		if err := discard(); err != nil {
			t.Error(err)
		}
	})
}

func TestUnwritableCheckoutAtARebase(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyOptimistic)
		co := checkOut(t, s, idA)
		writeFile(t, co.Path, "mine\n")
		commitDocs(t, s, st, map[string]string{planFile: "theirs\n"})
		dir := filepath.Dir(co.Path)
		restore := restrict(t, dir, 0o500)
		_, err := s.Checkin(t.Context(), co.Path)
		if p := wantCode(t, err, "AGENT_ROOT_UNWRITABLE", 78); !strings.Contains(p.Fix, "make "+dir+" writable") {
			t.Errorf("fix = %q", p.Fix)
		}
		restore()
		_, err = s.Checkin(t.Context(), co.Path)
		wantCode(t, err, "CONFLICTED", 5)
	})
}

func TestForgetThatCannotRemoveReads(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		reads := s.layout.readsDir(st.Key)
		writeFile(t, filepath.Join(reads, idA, "x.png"), "png")
		restrict(t, s.layout.readsRoot(), 0o500)
		out, err := s.Forget(t.Context(), "scratch")
		p := wantCode(t, err, "AGENT_ROOT_UNWRITABLE", 78)
		if out.Store.Key != st.Key || !strings.Contains(p.Message, "is forgotten, but not cleanly") || strings.Contains(p.Fix, "again") {
			t.Errorf("forgotten = %+v, %q, fix %q", out, p.Message, p.Fix)
		}
		makeWritable := "make " + s.layout.readsRoot() + " writable"
		del := "then delete " + reads + ", since the store is already forgotten and no command removes it"
		if !strings.Contains(p.Fix, makeWritable) || !strings.Contains(p.Fix, del) || strings.Index(p.Fix, makeWritable) > strings.Index(p.Fix, del) {
			t.Errorf("fix = %q", p.Fix)
		}
	})
}

func TestAgentErr(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	dir := filepath.Join(s.layout.AgentRoot, "checkouts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	full := &os.PathError{Op: "write", Path: dir, Err: syscall.ENOSPC}
	if err := s.agentErr(dir, full); !errors.Is(err, full) || hasCode(err, CodeAgentRootUnwritable) {
		t.Errorf("a full disk = %v", err)
	}
	// A sandbox refuses writes to a directory whose mode allows them.
	p := wantCode(t, s.agentErr(dir, &os.PathError{Op: "mkdir", Path: dir, Err: syscall.EROFS}), "AGENT_ROOT_UNWRITABLE", 78)
	if !strings.Contains(p.Fix, "make "+s.layout.AgentRoot+" writable") {
		t.Errorf("fix = %q", p.Fix)
	}
}

func TestCheckinThatCannotRemoveItsCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine\n")
		dir := filepath.Dir(co.Path)
		restore := restrict(t, dir, 0o500)
		out, err := s.Checkin(t.Context(), co.Path)
		p := wantCode(t, err, "AGENT_ROOT_UNWRITABLE", 78)
		if out.Commit != tipOf(t, s, st) || !strings.Contains(p.Message, "is checked in as "+out.Commit) {
			t.Errorf("checkin = %+v, %q", out, p.Message)
		}
		if !strings.Contains(p.Fix, "make "+dir+" writable") || !strings.Contains(p.Fix, "then run kb discard "+dir) ||
			!strings.Contains(p.Fix, "the change is saved") || strings.Contains(p.Fix, "again") {
			t.Errorf("fix = %q", p.Fix)
		}
		restore()
		if _, err := s.Discard(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
		wantNothingLeft(t, s, st)
		if got := committed(t, s, st, planFile); got != "mine" && got != "mine\n" {
			t.Errorf("committed = %q", got)
		}
	})
}

// A landed checkin whose record cannot be removed, and whose index refresh is
// refused, keeps the index failure. The record error has no code, so settling
// it first would hide STATE_UNWRITABLE.
func TestCheckinKeepsAnUnwritableIndex(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, idA)
		dir := filepath.Dir(co.Path)
		writeFile(t, co.Path, "mine\n")
		index := s.layout.indexFile()
		var restore func()
		s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			id, usage, err := call()
			if movesBranch(tx) {
				chmod(t, index, 0o400)
				restore = restrict(t, filepath.Dir(s.layout.recordFile(st.Key, co.ID+"-"+co.Ckid)), 0o500)
			}
			return id, usage, err
		}})
		out, err := s.Checkin(t.Context(), co.Path)
		p := wantCode(t, err, "STATE_UNWRITABLE", 78)
		if out.Commit == "" || !strings.Contains(p.Message, "is checked in as "+out.Commit) || !strings.Contains(p.Message, "remove checkout record") {
			t.Errorf("checkin = %+v, %q", out, p.Message)
		}
		discard := "run kb discard " + dir + ", since the change is saved"
		makeWritable := "make " + index + " writable"
		if !strings.Contains(p.Fix, makeWritable) || !strings.Contains(p.Fix, discard) || strings.Index(p.Fix, makeWritable) > strings.Index(p.Fix, discard) {
			t.Errorf("fix = %q", p.Fix)
		}
		s.unhook()
		if restore != nil {
			restore()
		}
	})
}

// A checkout that changed during its checkin, and could not be kept, is never
// told to be discarded as it is. The advice is followed, and keeps the change.
func TestCheckinThatCannotKeepALaterChange(t *testing.T) {
	t.Parallel()
	const later = "may hold a change made after the one that was saved"
	read := func(t *testing.T, file string) string {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, tc := range []struct {
			name   string
			policy docformat.Policy
			edited bool
		}{
			{"optimistic", docformat.PolicyOptimistic, true},
			{"exclusive", docformat.PolicyExclusive, true},
			{"no later edit", docformat.PolicyExclusive, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, st := b.metaStore(t, tc.policy)
				co := checkOut(t, s, idA)
				dir := filepath.Dir(co.Path)
				writeFile(t, co.Path, "mine\n")
				var restore func()
				s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
					id, usage, err := call()
					if movesBranch(tx) {
						if tc.edited {
							writeFile(t, co.Path, "later\n")
						}
						restore = restrict(t, filepath.Dir(s.layout.recordFile(st.Key, co.ID+"-"+co.Ckid)), 0o500)
					}
					return id, usage, err
				}})
				out, err := s.Checkin(t.Context(), co.Path)
				if err == nil || out.Commit != tipOf(t, s, st) {
					t.Fatalf("checkin = %+v, %v", out, err)
				}
				fix := fault.Payload(err).Fix
				s.unhook()
				restore()
				discard := "run kb discard " + dir
				if !tc.edited {
					wantHolds(t, "fix", fix, discard+", since the change is saved")
					if strings.Contains(fix, later) {
						t.Errorf("fix = %q", fix)
					}
					return
				}
				wantHolds(t, "fix", fix, later)
				if strings.Contains(fix, "the change is saved") {
					t.Errorf("fix = %q", fix)
				}
				if tc.policy == docformat.PolicyOptimistic {
					wantHolds(t, "fix", fix, "run kb checkin "+co.Path+" again")
					if strings.Contains(fix, "discard") {
						t.Errorf("fix = %q", fix)
					}
					_, err := s.Checkin(t.Context(), co.Path)
					wantCode(t, err, "CONFLICTED", 5)
					if got := read(t, co.Path); !strings.Contains(got, "later\n") {
						t.Errorf("the later edit is lost: %q", got)
					}
					return
				}
				at := -1
				for _, step := range []string{"copy out any file in " + dir, "note any metadata staged in it", discard, "run kb checkout " + idA, "run kb checkin"} {
					next := strings.Index(fix, step)
					if next <= at {
						t.Errorf("fix = %q, want %q after the step before it", fix, step)
					}
					at = next
				}
				kept := read(t, co.Path)
				if _, err := s.Discard(t.Context(), dir); err != nil {
					t.Fatal(err)
				}
				co = checkOut(t, s, idA)
				writeFile(t, co.Path, kept)
				checkIn(t, s, co.Path)
				if got := committed(t, s, st, planFile); strings.TrimSpace(got) != "later" {
					t.Errorf("committed = %q", got)
				}
			})
		}
	})
}

func TestSavedWriteIsNotRepeated(t *testing.T) {
	t.Parallel()
	_, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	s.settings.Vocabulary = kbVocabulary
	// The sync record cannot be written once the commit has landed.
	s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		id, usage, err := call()
		if movesBranch(tx) {
			restrict(t, s.layout.repoStateDir(st.repoKey), 0o500)
		}
		return id, usage, err
	}})
	out, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
	p := wantCode(t, err, "UNKNOWN", 1)
	if out.Outcome != WriteCommitted || !strings.Contains(p.Message, "is committed as "+out.Commit) {
		t.Errorf("write = %+v, %q", out, p.Message)
	}
	wantHolds(t, "fix", p.Fix, "do not run the command again", "then run kb sync team")
}
