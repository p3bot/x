package docstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/doc/docformat"
)

func onlyCheckout(t *testing.T, s *Stores) CheckoutStatus {
	t.Helper()
	list, err := s.ListCheckouts(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("ListCheckouts = %+v, %v, want one", list, err)
	}
	return list[0]
}

func TestMissingCheckouts(t *testing.T) {
	t.Parallel()
	kinds := map[string]struct {
		start   func(*testing.T, *Stores) CheckoutInfo
		subject func(CheckoutInfo) string
	}{
		"committed": {
			func(t *testing.T, s *Stores) CheckoutInfo { return checkOut(t, s, "plan").CheckoutInfo },
			func(CheckoutInfo) string { return "scratch:notes/plan" },
		},
		"new": {
			func(t *testing.T, s *Stores) CheckoutInfo {
				co, err := s.Create(t.Context(), "scratch:notes/fresh")
				if err != nil {
					t.Fatal(err)
				}
				return co.CheckoutInfo
			},
			func(co CheckoutInfo) string { return "scratch:" + co.ID },
		},
		"config": {
			func(t *testing.T, s *Stores) CheckoutInfo {
				co, err := s.CheckoutConfig(t.Context(), "scratch")
				if err != nil {
					t.Fatal(err)
				}
				return co.CheckoutInfo
			},
			func(CheckoutInfo) string { return "scratch:config.cue" },
		},
	}
	losses := map[string]func(string) error{
		"file":      os.Remove,
		"directory": func(file string) error { return os.RemoveAll(filepath.Dir(file)) },
	}
	for kind, k := range kinds {
		for loss, lose := range losses {
			t.Run(kind+" "+loss, func(t *testing.T) {
				t.Parallel()
				onEachBackend(t, func(t *testing.T, b *backend) {
					s, st := b.aged(t, docformat.PolicyExclusive)
					co := k.start(t, s)
					if onlyCheckout(t, s).Missing {
						t.Error("a whole checkout is listed as missing")
					}
					if err := lose(co.Path); err != nil {
						t.Fatal(err)
					}
					if got := onlyCheckout(t, s); !got.Missing || got.Stale || got.Unfinished || got.StaleErr != nil || got.Path != co.Path {
						t.Errorf("status = %+v, want only missing", got)
					}
					// Its age changes nothing.
					for range 2 {
						h := doctorOf(t, s)
						wantCodes(t, h, CheckMissingCheckout)
						r := resultOf(t, h, CheckMissingCheckout)
						if r.Level != LevelWarning || r.Subject != k.subject(co) {
							t.Errorf("result = %+v", r)
						}
						wantHolds(t, "problem", r.Problem, co.Path, "is gone")
						wantHolds(t, "fix", r.Fix, "if this session holds it, restore "+filepath.Base(co.Path)+", or run kb discard "+co.Path, "otherwise report it to the user")
						for _, other := range []string{"delete", "copy out", "checkin", "check it in", "metadata"} {
							if strings.Contains(r.Fix, other) {
								t.Errorf("fix = %q, want no %q", r.Fix, other)
							}
						}
						if fresh := strings.Contains(r.Problem, "never checked in"); fresh != co.New {
							t.Errorf("problem = %q", r.Problem)
						}
						if locked := strings.Contains(r.Problem, "still has its lock"); locked == co.Config {
							t.Errorf("problem = %q", r.Problem)
						}
						later(s)
					}
					if _, err := s.Discard(t.Context(), co.Path); err != nil {
						t.Fatal(err)
					}
					wantNothingLeft(t, s, st)
				})
			})
		}
	}
}

func TestMissingCheckoutWithStagedMetadata(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.aged(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(co.Path); err != nil {
			t.Fatal(err)
		}
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckMissingCheckout).Fix, "run kb discard "+co.Path+"; ending it also drops the metadata staged in it")
		forceRelease(t, s, st, idA)
		wantHolds(t, "fix", resultOf(t, doctorOf(t, s), CheckStaleCheckout).Fix, "status is \"accepted\"", "report it to the user", "run kb discard "+co.Path)
	})
}

func TestMissingStaleCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.aged(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		if err := os.Remove(co.Path); err != nil {
			t.Fatal(err)
		}
		forceRelease(t, s, st, idA)
		if got := onlyCheckout(t, s); !got.Missing || !got.Stale {
			t.Errorf("status = %+v, want missing and stale", got)
		}
		h := doctorOf(t, s)
		wantCodes(t, h, CheckStaleCheckout)
		r := resultOf(t, h, CheckStaleCheckout)
		wantHolds(t, "problem", r.Problem, "lost its lock", "its file is gone")
		wantHolds(t, "fix", r.Fix, "run kb discard "+co.Path)
		for _, other := range []string{"copy out", "kb diff", "kb checkin", "the edit"} {
			if strings.Contains(r.Fix, other) {
				t.Errorf("fix = %q, want no %q", r.Fix, other)
			}
		}
	})
}

// What is left in the directory may be the only copy, and a discard deletes it.
func TestMissingCheckoutWithFilesLeft(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for what, lose := range map[string]func(*testing.T, *Stores, CheckoutInfo) string{
			"document under another name": func(t *testing.T, _ *Stores, co CheckoutInfo) string {
				if err := os.Rename(co.Path, filepath.Join(filepath.Dir(co.Path), "plan-v2.md")); err != nil {
					t.Fatal(err)
				}
				return "plan-v2.md"
			},
			"attachment": func(t *testing.T, s *Stores, co CheckoutInfo) string {
				out, err := s.Attach(t.Context(), co.Path, writeTemp(t, "a"), "a.txt")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(co.Path); err != nil {
					t.Fatal(err)
				}
				return filepath.Base(out.Path)
			},
		} {
			t.Run(what, func(t *testing.T) {
				s, st := b.aged(t, docformat.PolicyExclusive)
				co := checkOut(t, s, "plan").CheckoutInfo
				left, dir := lose(t, s, co), filepath.Dir(co.Path)
				keep := "copy out any file in " + dir + " that is still needed, then run kb discard "
				back := "rename the document back to " + filepath.Base(co.Path) + " if it is one of the files left in " + dir

				r := resultOf(t, doctorOf(t, s), CheckMissingCheckout)
				wantHolds(t, "problem", r.Problem, "still holds "+left)
				if strings.Contains(r.Problem, "is gone") {
					t.Errorf("problem = %q", r.Problem)
				}
				wantHolds(t, "fix", r.Fix, back, keep+co.Path)
				if what == "attachment" {
					_, err := s.Checkin(t.Context(), co.Path)
					wantHolds(t, "checkin fix", wantCode(t, err, "DOCUMENT_MISSING", 2).Fix, back, keep+dir)
				}

				forceRelease(t, s, st, idA)
				r = resultOf(t, doctorOf(t, s), CheckStaleCheckout)
				wantHolds(t, "problem", r.Problem, "still holds "+left)
				wantHolds(t, "fix", r.Fix, keep+co.Path)
			})
		}
	})
}

// A renamed document, as a pending rebase leaves it, still holds the edit, which
// a discard would lose.
func TestRenamedCheckoutIsNotMissing(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, _ := b.aged(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		renamed := filepath.Join(filepath.Dir(co.Path), idA+"-renamed.md")
		if err := os.Rename(co.Path, renamed); err != nil {
			t.Fatal(err)
		}
		if got := onlyCheckout(t, s); got.Missing || got.Path != renamed {
			t.Errorf("status = %+v, want %s and not missing", got, renamed)
		}
		wantCodes(t, doctorOf(t, s))
	})
}

func TestUnreadableCheckoutIsNotMissing(t *testing.T) {
	t.Parallel()
	// Without search permission no file can be looked up, and without read
	// permission no renamed one can be found.
	for _, mode := range []os.FileMode{0o000, 0o100} {
		s, _ := aged(t, docformat.PolicyExclusive)
		co := checkOut(t, s, "plan")
		if err := os.Remove(co.Path); err != nil {
			t.Fatal(err)
		}
		chmod(t, filepath.Dir(co.Path), mode)
		if onlyCheckout(t, s).Missing {
			t.Errorf("mode %o: a checkout that cannot be read is listed as missing", mode)
		}
		wantCodes(t, doctorOf(t, s), CodeAgentRootUnwritable.String())
	}
}

func TestUnfinishedCheckoutIsNotMissing(t *testing.T) {
	t.Parallel()
	s, st := aged(t, docformat.PolicyExclusive)
	s.settings.LockAgeWarning = new(time.Hour)
	co := checkOut(t, s, "plan")
	dir := filepath.Dir(co.Path)
	recs, err := s.records(st.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.save(&checkout{st: st, rec: recs[0], dir: dir}, func(r *record) { r.Base, r.BaseDir = "", "" }); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if got := onlyCheckout(t, s); got.Missing || !got.Unfinished {
		t.Errorf("status = %+v, want only unfinished", got)
	}
	later(s)
	wantCodes(t, doctorOf(t, s), CheckOldCheckout)
}

func TestCheckoutThatEndsMeanwhileIsNotMissing(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, look := range []func(*Stores){
			func(s *Stores) {
				if list, err := s.ListCheckouts(t.Context()); err != nil || len(list) != 0 {
					t.Errorf("ListCheckouts = %+v, %v, want none", list, err)
				}
			},
			func(s *Stores) { wantCodes(t, doctorOf(t, s)) },
		} {
			s, st := b.aged(t, docformat.PolicyExclusive)
			co := checkOut(t, s, "plan")
			ended := false
			s.hook(hooks{readLock: func() error {
				ended = true
				return errors.Join(os.RemoveAll(filepath.Dir(co.Path)), os.RemoveAll(s.layout.recordFile(st.Key, co.ID+"-"+co.Ckid)))
			}})
			look(s)
			if !ended {
				t.Error("the checkout did not end while it was looked at")
			}
		}
	})
}
