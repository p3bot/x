package docstore

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
)

// rowConflicting is a checkout with a staged status. Its next checkin rebases the
// body onto a head that gave status the value theirs.
func (b *backend) rowConflicting(t *testing.T, theirs string) (*Stores, Store, Checkout) {
	t.Helper()
	s, st := b.metaStore(t, docformat.PolicyExclusive)
	co := checkOut(t, s, "plan")
	write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
	commitDocs(t, s, st, map[string]string{planFile: "theirs\n", rowPath(t, idA): strings.Replace(planRow, "draft", theirs, 1)})
	return s, st, co
}

func wantStatusConflict(t *testing.T, r *Rebase) {
	t.Helper()
	if r == nil || len(r.RowConflicts) != 1 || r.RowConflicts[0].Field != "status" {
		t.Errorf("rebase = %+v, want a conflict in status", r)
	}
}

// restrict gives dir a mode that makes writes under it fail, until the returned
// function or the test's end.
func restrict(t *testing.T, dir string, mode os.FileMode) (restore func()) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a directory mode that stops a write")
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	restore = func() { _ = os.Chmod(dir, 0o700) }
	t.Cleanup(restore)
	return restore
}

// recordDirs returns the directory of the store's checkout records, and the one
// that holds the pending rebase of its only checkout.
func recordDirs(t *testing.T, s *Stores, st Store) (records, staged string) {
	t.Helper()
	recs, err := s.records(st.Key)
	if err != nil || len(recs) != 1 {
		t.Fatalf("records = %v, %v", recs, err)
	}
	return filepath.Dir(s.layout.recordFile(st.Key, recs[0].name())), s.layout.stagedDir(st.Key, recs[0].name())
}

// Finishing an interrupted rebase moves the staged row past its conflict, so the
// command that does it is the only one that can report it.
func TestFinishedRebaseIsReported(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, finish := range map[string]func(*testing.T, *Stores, string) (*Rebase, error){
			"diff": func(t *testing.T, s *Stores, p string) (*Rebase, error) {
				out, err := s.Diff(t.Context(), p)
				return out.Rebase, err
			},
			"attach": func(t *testing.T, s *Stores, p string) (*Rebase, error) {
				out, err := s.Attach(t.Context(), p, writeTemp(t, "x"), "x.png")
				return out.Rebase, err
			},
		} {
			t.Run(name, func(t *testing.T) {
				for n := 1; ; n++ {
					s, _, co := b.rowConflicting(t, "dropped")
					if !dieInRebase(t, s, n, co.Path) {
						if n == 1 {
							t.Fatal("no rebase ran")
						}
						return
					}
					got, err := finish(t, s, co.Path)
					if err != nil {
						t.Fatalf("step %d: %v", n, err)
					}
					wantStatusConflict(t, got)
					if got, err = finish(t, s, co.Path); err != nil || got != nil {
						t.Errorf("step %d: again = %+v, %v", n, got, err)
					}
				}
			})
		}
	})
}

func TestAttachRefusedAfterARebaseReportsIt(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _, co := b.rowConflicting(t, "dropped")
		writeFile(t, filepath.Join(filepath.Dir(co.Path), idA+"-att-x.png"), "held")
		if !dieInRebase(t, s, 1, co.Path) {
			t.Fatal("no rebase ran")
		}
		out, err := s.Attach(t.Context(), co.Path, writeTemp(t, "other"), "x.png")
		wantCode(t, err, "NAME_TAKEN", 5)
		wantStatusConflict(t, out.Rebase)
		if v, _, ok := fault.Result(err); !ok || v.(Attached) != out {
			t.Errorf("result = %+v, %v", v, ok)
		}
	})
}

func TestDiffAfterARebaseThatClearedTheStagedRow(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _, co := b.rowConflicting(t, "accepted")
		if !dieInRebase(t, s, 1, co.Path) {
			t.Fatal("no rebase ran")
		}
		if d, err := s.Diff(t.Context(), co.Path); err != nil || d.Staged || !d.Unchanged || d.Rebase == nil || len(d.Rebase.RowConflicts) != 0 {
			t.Errorf("diff = %+v, %v", d, err)
		}
	})
}

// A failure after the record moved must not hide the conflict that it moved past.
func TestRowConflictSurvivesALaterFailure(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for failure, tc := range map[string]struct {
			mode       os.FileMode
			ofRecords  bool
			notDurable bool
		}{
			"cleanup":             {mode: 0o500},
			"sync of the records": {mode: 0o300, ofRecords: true, notDurable: true},
		} {
			for command, interrupted := range map[string]bool{"checkin": false, "checkin that finishes": true, "diff": true} {
				t.Run(failure+" "+command, func(t *testing.T) {
					s, st, co := b.rowConflicting(t, "dropped")
					dir, staged := recordDirs(t, s, st)
					if !tc.ofRecords {
						dir = staged
					}
					if interrupted && !dieInRebase(t, s, 1, co.Path) {
						t.Fatal("no rebase ran")
					}
					s.rebaseStep = func() { restrict(t, dir, tc.mode) }
					var got *Rebase
					var err error
					if command == "diff" {
						var out Diff
						out, err = s.Diff(t.Context(), co.Path)
						got = out.Rebase
						if v, _, ok := fault.Result(err); !ok || v.(Diff).Rebase != got {
							t.Errorf("result = %+v, %v", v, ok)
						}
					} else {
						var out CheckedIn
						out, err = s.Checkin(t.Context(), co.Path)
						got = out.Rebase
						if p := wantCode(t, err, "REBASED", 5); detail(p, "status") != `head "dropped", staged "accepted"` {
							t.Errorf("details = %v", p.Details)
						}
						if v, _, ok := fault.Result(err); !ok || v.(CheckedIn).Rebase != got {
							t.Errorf("result = %+v, %v", v, ok)
						}
					}
					wantStatusConflict(t, got)
					if !errors.Is(err, os.ErrPermission) || errors.Is(err, atomicfile.ErrNotDurable) != tc.notDurable {
						t.Errorf("error = %v", err)
					}
				})
			}
		}
	})
}

func TestRowConflictInAnUnsyncedRecord(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
		setRow(t, s, st, strings.Replace(planRow, "draft", "dropped", 1))
		dir, _ := recordDirs(t, s, st)
		restore := restrict(t, dir, 0o300)
		_, err := s.Checkin(t.Context(), co.Path)
		if p := wantCode(t, err, "ROW_CONFLICT", 5); detail(p, "fields") != "status" || !errors.Is(err, atomicfile.ErrNotDurable) {
			t.Errorf("details = %v, error = %v", p.Details, err)
		}
		restore()
		checkIn(t, s, co.Path)
		if got := field(t, s, st, idA, "status"); got != "accepted" {
			t.Errorf("status = %s", got)
		}
	})
}

// What is staged during a checkin can conflict with what the checkin merged.
func TestStagingDuringCheckinOverAnotherWriter(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, unsynced := range map[string]bool{"kept": false, "kept by a record that is not synced": true} {
			t.Run(name, func(t *testing.T) {
				s, st := b.metaStore(t, docformat.PolicyExclusive)
				co := checkOut(t, s, "plan")
				write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
				setRow(t, s, st, strings.Replace(planRow, "old", "theirs", 1))
				dir, _ := recordDirs(t, s, st)
				restore := func() {}
				meanwhile(s, func() {
					if _, err := s.set(t, idA, "summary", "mine")(); err != nil {
						t.Error(err)
					}
					if unsynced {
						restore = restrict(t, dir, 0o300)
					}
				})
				out, err := s.Checkin(t.Context(), co.Path)
				p := wantCode(t, err, "CONFLICT", 5)
				if out.Commit == "" || detail(p, "fields") != "summary" || detail(p, "summary") != `head "theirs", staged "mine"` || detail(p, "kept") != "checkout, staged row" {
					t.Errorf("checkin = %+v, details %v", out, p.Details)
				}
				if !strings.Contains(p.Fix, "kb meta get") || !strings.Contains(p.Fix, "kb checkin") {
					t.Errorf("fix = %q", p.Fix)
				}
				if errors.Is(err, atomicfile.ErrNotDurable) != unsynced {
					t.Errorf("error = %v", err)
				}
				restore()
				checkIn(t, s, co.Path)
				if got := fields(t, s, st, idA); got["summary"] != `"mine"` || got["status"] != `"accepted"` {
					t.Errorf("row = %v", got)
				}
			})
		}
	})
}

// A rebase renames the document's file, so its new path must be in the result of
// the attach that finished it, whether or not the attach then succeeds.
func TestAttachReportsTheCheckoutARebaseRenamed(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, tc := range map[string]struct {
			attachment, code string
		}{
			"attached": {attachment: "y.txt"},
			"refused":  {attachment: "x.txt", code: "NAME_TAKEN"},
		} {
			t.Run(name, func(t *testing.T) {
				s, _, co := rebasing(t, b)
				if !dieInRebase(t, s, 1, co.Path) {
					t.Fatal("no rebase ran")
				}
				out, err := s.Attach(t.Context(), co.Path, writeTemp(t, "other"), tc.attachment)
				if tc.code != "" {
					wantCode(t, err, tc.code, 5)
					if v, _, ok := fault.Result(err); !ok || v.(Attached) != out {
						t.Errorf("result = %+v, %v", v, ok)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				want := filepath.Join(filepath.Dir(co.Path), idA+"-renamed.md")
				if got := out.Checkout; got.Path != want || got.ID != idA || got.Ckid != co.Ckid || got.Address.Path() != "renamed" {
					t.Errorf("checkout = %+v, want the file %s", got, want)
				}
				if out.Rebase == nil || !out.Rebase.Renamed {
					t.Errorf("rebase = %+v, want a rename", out.Rebase)
				}
			})
		}
	})
}

// A failure of the machine has no code of its own, and must still say what is left.
func TestUncodedFailureSaysWhatItKept(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, run := range map[string]func(*Stores, string) error{
			"checkin": func(s *Stores, p string) error { _, err := s.Checkin(t.Context(), p); return err },
			"discard": func(s *Stores, p string) error { _, err := s.Discard(t.Context(), p); return err },
		} {
			t.Run(name, func(t *testing.T) {
				s, st, co := b.rowConflicting(t, "draft")
				dir, mode, kept := filepath.Dir(co.Path), os.FileMode(0), "checkout, staged row, lock"
				if name == "discard" {
					// Its lock is settled before the record's directory refuses the removal.
					dir, _ = recordDirs(t, s, st)
					mode, kept = 0o500, "checkout, staged row"
				}
				restore := restrict(t, dir, mode)
				err := run(s, co.Path)
				restore()
				if p := wantCode(t, err, "UNKNOWN", 1); detail(p, "kept") != kept {
					t.Errorf("kept %q, want %q: %v", detail(p, "kept"), kept, err)
				}
				if !errors.Is(err, os.ErrPermission) {
					t.Errorf("error = %v, want the cause kept", err)
				}
			})
		}
	})
}
