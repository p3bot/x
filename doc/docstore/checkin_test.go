package docstore

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// refuseCheckin checks in, and asserts the code, what was kept, that nothing
// was committed, and that the error carries the result.
func refuseCheckin(t *testing.T, s *Stores, st Store, path, code string, exit int, kept string) (fault.ErrorPayload, CheckedIn) {
	t.Helper()
	before := tipOf(t, s, st)
	out, err := s.Checkin(t.Context(), path)
	p := wantCode(t, err, code, exit)
	if got := detail(p, "kept"); got != kept {
		t.Errorf("%s kept %q, want %q", code, got, kept)
	}
	if v, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(v, out) || out.Commit != "" {
		t.Errorf("%s carries %+v, %v, want %+v with no commit", code, v, ok, out)
	}
	if tipOf(t, s, st) != before {
		t.Errorf("%s moved the branch", code)
	}
	if !exists(t, filepath.Dir(out.Path)) {
		t.Errorf("%s removed the checkout", code)
	}
	return p, out
}

func TestFencedCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, interfere := range map[string]func(*testing.T, *Stores, Store){
			"released": func(*testing.T, *Stores, Store) {},
			"taken by another": func(t *testing.T, s *Stores, _ Store) {
				checkOut(t, s, "plan")
			},
			"another committed": func(t *testing.T, s *Stores, _ Store) {
				co := checkOut(t, s, "plan")
				writeFile(t, co.Path, "theirs\n")
				checkIn(t, s, co.Path)
			},
			"another holds it after a commit": func(t *testing.T, s *Stores, _ Store) {
				co := checkOut(t, s, "plan")
				writeFile(t, co.Path, "theirs\n")
				checkIn(t, s, co.Path)
				checkOut(t, s, "plan")
			},
		} {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				s.settings.Vocabulary = kbVocabulary
				st := b.init(t, s, "scratch", "")
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan\n", idA + "-att-x.png": "x"})
				co := checkOut(t, s, "plan")
				writeFile(t, co.Path, "mine\n")
				forceRelease(t, s, st, idA)
				interfere(t, s, st)
				before := filesIn(t, filepath.Dir(co.Path))
				p, _ := refuseCheckin(t, s, st, co.Path, "FENCED", 5, "checkout")
				if !strings.Contains(p.Fix, "kb get scratch:plan") {
					t.Errorf("fix = %q", p.Fix)
				}
				if after := filesIn(t, filepath.Dir(co.Path)); !maps.Equal(before, after) {
					t.Errorf("files = %v, want %v", after, before)
				}
			})
		}
	})
}

// The lock can go between the attempt's read of it and its write.
func TestFencedInTheTransaction(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			forceRelease(t, s, st, idA)
			return call()
		}})
		_, out := refuseCheckin(t, s, st, co.Path, "FENCED", 5, "checkout")
		if out.Cost.BranchAttempts != 1 || out.Cost.HostRequests == 0 {
			t.Errorf("cost = %+v", out.Cost)
		}
	})
}

func TestUnchangedCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, tc := range map[string]struct {
			before func(*testing.T, *Stores, Store)
			want   LockEnd
		}{
			"lock held": {func(*testing.T, *Stores, Store) {}, LockReleased},
			"fenced":    {func(t *testing.T, s *Stores, st Store) { forceRelease(t, s, st, idA) }, LockSkipped},
			"now readonly": {func(t *testing.T, s *Stores, st Store) {
				commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", docformat.PolicyReadonly, "")})
			}, LockReleased},
			"read-only machine, no identity": {func(_ *testing.T, s *Stores, _ Store) {
				s.settings = Settings{Stores: map[string]StoreSettings{"scratch": {ReadOnly: true}}}
			}, LockReleased},
			"changed at the head": {func(t *testing.T, s *Stores, st Store) {
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": "theirs"})
			}, LockReleased},
		} {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				st := b.init(t, s, "scratch", "")
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", idA + "-att-x.png": "x"})
				co := checkOut(t, s, "plan")
				tc.before(t, s, st)
				head := tipOf(t, s, st)
				out := checkIn(t, s, co.Path)
				if !out.Unchanged || out.Commit != "" || out.Lock != tc.want {
					t.Errorf("checkin = %+v, want unchanged and the lock %s", out, tc.want)
				}
				if tipOf(t, s, st) != head {
					t.Error("the branch moved")
				}
				wantNothingLeft(t, s, st)
			})
		}
	})
}

func TestReadOnlyCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", docformat.PolicyReadonly, "")})
		p, _ := refuseCheckin(t, s, st, co.Path, "READONLY", 4, "checkout, lock")
		if !strings.Contains(p.Fix, "keep any checkout") || strings.Contains(p.Fix, "kb discard") {
			t.Errorf("fix = %q, want one that keeps the checkout", p.Fix)
		}
		commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", docformat.PolicyExclusive, "")})
		s.settings.Stores = map[string]StoreSettings{"scratch": {ReadOnly: true}}
		refuseCheckin(t, s, st, co.Path, "READONLY", 4, "checkout, lock")
		_, err := s.Attach(t.Context(), co.Path, co.Path, "x.png")
		wantCode(t, err, "READONLY", 4)
		if out, err := s.Discard(t.Context(), co.Path); err != nil || out.Lock != LockReleased {
			t.Errorf("Discard = %+v, %v", out, err)
		}
	})
}

// A document that another writer moved has the policy of where it is now.
func TestPolicyOfAMovedDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		doc := idA + "-plan.md"
		config := func(readonly string) string {
			return declared + "name: \"scratch\"\npolicy: paths: \"" + readonly + "\": \"readonly\"\nfields: {}\n"
		}
		start := func(t *testing.T, readonly string) (*Stores, Store, Checkout) {
			t.Helper()
			s := b.stores(t)
			st := b.init(t, s, "scratch", "")
			commitDocs(t, s, st, map[string]string{"notes/" + doc: lines})
			co := checkOut(t, s, "plan")
			writeFile(t, co.Path, "mine")
			commitDocs(t, s, st, map[string]string{"notes/" + doc: gone, "live/" + doc: lines, "config.cue": config(readonly)})
			return s, st, co
		}

		t.Run("out of a read-only directory", func(t *testing.T) {
			s, st, co := start(t, "notes")
			if _, out := refuseCheckin(t, s, st, co.Path, "REBASED", 5, "checkout, lock"); out.Address.String() != "scratch:live/plan" {
				t.Errorf("checkin = %+v", out)
			}
			checkIn(t, s, co.Path)
			if got := committed(t, s, st, "live/"+doc); got != "mine" {
				t.Errorf("committed %q", got)
			}
		})
		t.Run("into a read-only directory", func(t *testing.T) {
			s, st, co := start(t, "live")
			p, out := refuseCheckin(t, s, st, co.Path, "READONLY", 4, "checkout, lock")
			if !strings.Contains(p.Message, "scratch:live/plan") || out.Rebase != nil || filesIn(t, filepath.Dir(co.Path))[doc] != "mine" {
				t.Errorf("message = %q, checkin = %+v", p.Message, out)
			}
		})
	})
}

// A lock taken under an earlier policy is honoured.
func TestOptimisticCheckinHonoursALock(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.policyStore(t, s, "scratch", docformat.PolicyOptimistic)
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		lockElsewhere(t, s, st, idA)
		p, _ := refuseCheckin(t, s, st, co.Path, "LOCKED", 5, "checkout")
		if detail(p, "holder") != "Bob" {
			t.Errorf("details = %v", p.Details)
		}
	})
}

func TestLockedNamesACheckoutOnThisMachine(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.policyStore(t, s, "scratch", docformat.PolicyOptimistic)
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		first := checkOut(t, s, "plan")
		writeFile(t, first.Path, "mine")
		// A checkout under a later exclusive policy, with the first one's claim gone.
		commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", docformat.PolicyExclusive, "")})
		if err := os.Remove(s.layout.claimFile(st.Key, idA)); err != nil {
			t.Fatal(err)
		}
		second := checkOut(t, s, "plan")
		p, _ := refuseCheckin(t, s, st, first.Path, "LOCKED", 5, "checkout")
		if detail(p, "checkout_path") != second.Path || detail(p, "holder") == "" {
			t.Errorf("details = %v, want %s", p.Details, second.Path)
		}
	})
}

const lines = "one\ntwo\nthree\nfour\nfive\nsix\nseven\n"

func TestRebase(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		doc, png, txt := idA+"-plan.md", idA+"-att-x.png", idA+"-att-x.txt"
		binary := func(s string) string { return "\x00" + s }
		markers := func(mine, theirs string) string {
			return "<<<<<<< docstore-checkout\n" + mine + "\n=======\n" + theirs + "\n>>>>>>> docstore-head\n"
		}
		for name, tc := range map[string]struct {
			mine, theirs map[string]string
			want         map[string]string
			files        string
			renamed      bool
			headCopy     string
		}{
			"both edit apart": {
				mine:   map[string]string{doc: strings.Replace(lines, "one", "ONE", 1)},
				theirs: map[string]string{doc: strings.Replace(lines, "seven", "SEVEN", 1)},
				want:   map[string]string{doc: "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n", png: binary("x"), txt: lines},
			},
			"both edit one line": {
				mine:   map[string]string{doc: strings.Replace(lines, "one", "mine", 1)},
				theirs: map[string]string{doc: strings.Replace(lines, "one", "theirs", 1)},
				want:   map[string]string{doc: markers("mine", "theirs") + strings.TrimPrefix(lines, "one\n"), png: binary("x"), txt: lines},
				files:  doc,
			},
			"the head edits, the checkout attaches": {
				mine:   map[string]string{idA + "-att-new.png": "n"},
				theirs: map[string]string{doc: "theirs\n"},
				want:   map[string]string{doc: "theirs\n", png: binary("x"), txt: lines, idA + "-att-new.png": "n"},
			},
			"the head changes attachments": {
				mine:   map[string]string{doc: "mine\n"},
				theirs: map[string]string{doc: "mine\n", png: gone, txt: "theirs\n", idA + "-att-new.png": "n"},
				want:   map[string]string{doc: "mine\n", txt: "theirs\n", idA + "-att-new.png": "n"},
			},
			"the head renames": {
				mine:    map[string]string{doc: "mine\n"},
				theirs:  map[string]string{doc: gone, idA + "-renamed.md": lines},
				want:    map[string]string{idA + "-renamed.md": "mine\n", png: binary("x"), txt: lines},
				renamed: true,
			},
			"binary on both sides": {
				mine:     map[string]string{png: binary("mine")},
				theirs:   map[string]string{png: binary("theirs")},
				want:     map[string]string{doc: lines, png: binary("mine"), txt: lines},
				files:    png,
				headCopy: binary("theirs"),
			},
			"deleted at the head, changed here": {
				mine:   map[string]string{txt: "mine\n"},
				theirs: map[string]string{txt: gone},
				want:   map[string]string{doc: lines, png: binary("x"), txt: "mine\n"},
				files:  txt,
			},
			"deleted here, changed at the head": {
				mine:   map[string]string{txt: gone},
				theirs: map[string]string{txt: "theirs\n"},
				want:   map[string]string{doc: lines, png: binary("x"), txt: "theirs\n"},
				files:  txt,
			},
		} {
			for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
				t.Run(name+" "+string(policy), func(t *testing.T) {
					s := b.stores(t)
					s.settings.Vocabulary = kbVocabulary
					st := b.policyStore(t, s, "scratch", policy)
					commitDocs(t, s, st, map[string]string{doc: lines, png: binary("x"), txt: lines})
					co := checkOut(t, s, "plan")
					dir := filepath.Dir(co.Path)
					for f, content := range tc.mine {
						if content == gone {
							if err := os.Remove(filepath.Join(dir, f)); err != nil {
								t.Fatal(err)
							}
							continue
						}
						writeFile(t, filepath.Join(dir, f), content)
					}
					head := commitDocs(t, s, st, tc.theirs)

					code, kept := "REBASED", "checkout, lock"
					if tc.files != "" {
						code = "CONFLICTED"
					}
					if policy == docformat.PolicyOptimistic {
						kept = "checkout"
					}
					p, out := refuseCheckin(t, s, st, co.Path, code, 5, kept)
					if got := filesIn(t, dir); !maps.Equal(got, tc.want) {
						t.Errorf("checkout = %q\nwant %q", got, tc.want)
					}
					if detail(p, "files") != tc.files || (detail(p, "path") != "") != tc.renamed {
						t.Errorf("details = %v", p.Details)
					}
					if !strings.Contains(p.Fix, "kb diff "+out.Path) {
						t.Errorf("fix = %q", p.Fix)
					}
					if out.Rebase == nil || out.Rebase.Head != head || out.Rebase.Renamed != tc.renamed || !exists(t, out.Path) {
						t.Fatalf("result = %+v", out)
					}
					if tc.renamed && (detail(p, "path") != out.Path || out.Address.String() != "scratch:renamed") {
						t.Errorf("path = %v in %+v", p.Details, out)
					}
					if tc.headCopy != "" {
						if b, err := os.ReadFile(out.Rebase.HeadCopies[0]); err != nil || string(b) != tc.headCopy {
							t.Errorf("head copy = %q, %v", b, err)
						}
					}

					if strings.Contains(tc.want[doc], "<<<<<<<") {
						_, err := s.Checkin(t.Context(), co.Path)
						if p := wantCode(t, err, "CONFLICT_MARKERS", 2); !strings.Contains(p.Message, doc) {
							t.Errorf("message = %q", p.Message)
						}
						writeFile(t, co.Path, "settled\n")
					}
					want := filesIn(t, dir)
					// The path from before a rename still names the checkout.
					checkIn(t, s, co.Path)
					got := map[string]string{}
					for _, f := range strings.Fields(gittest.Run(t, hostDir(t, s, st), "ls-tree", "-r", "--name-only", "main")) {
						if name := filepath.Base(f); strings.HasPrefix(name, idA) {
							got[name] = strings.TrimSpace(committed(t, s, st, name))
						}
					}
					for f := range want {
						want[f] = strings.TrimSpace(want[f])
					}
					if !maps.Equal(got, want) {
						t.Errorf("committed %q, want %q", got, want)
					}
					wantNothingLeft(t, s, st)
				})
			}
		}
	})
}

// dieInRebase checks in and ends the checkin at the nth step of its rebase, and
// reports whether it got that far.
func dieInRebase(t *testing.T, s *Stores, n int, path string) (dead bool) {
	t.Helper()
	steps := 0
	s.rebaseStep = func() {
		if steps++; steps == n {
			panic(died{})
		}
	}
	defer func() {
		s.rebaseStep = func() {}
		if r := recover(); r != nil {
			if _, ok := r.(died); !ok {
				panic(r)
			}
			dead = true
		}
	}()
	_, _ = s.Checkin(t.Context(), path)
	return false
}

// rebasing is a checkout whose next checkin merges the body, keeps a file the
// head changed and the checkout deleted, and follows a rename.
func rebasing(t *testing.T, b *backend) (*Stores, Store, Checkout) {
	t.Helper()
	s := b.stores(t)
	st := b.init(t, s, "scratch", "")
	commitDocs(t, s, st, map[string]string{idA + "-plan.md": lines, idA + "-att-x.txt": lines})
	co := checkOut(t, s, "plan")
	writeFile(t, co.Path, strings.Replace(lines, "one", "mine", 1))
	if err := os.Remove(filepath.Join(filepath.Dir(co.Path), idA+"-att-x.txt")); err != nil {
		t.Fatal(err)
	}
	commitDocs(t, s, st, map[string]string{
		idA + "-plan.md": gone, idA + "-renamed.md": strings.Replace(lines, "one", "theirs", 1), idA + "-att-x.txt": "theirs\n",
	})
	return s, st, co
}

func TestInterruptedRebaseIsFinished(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st, co := rebasing(t, b)
		want, out := refuseCheckin(t, s, st, co.Path, "CONFLICTED", 5, "checkout, lock")
		wantFiles := filesIn(t, filepath.Dir(out.Path))

		steps := 0
		for n := 1; ; n++ {
			s, st, co := rebasing(t, b)
			if !dieInRebase(t, s, n, co.Path) {
				break
			}
			steps = n
			p, out := refuseCheckin(t, s, st, co.Path, "CONFLICTED", 5, "checkout, lock")
			if detail(p, "files") != detail(want, "files") || !out.Rebase.Renamed {
				t.Errorf("step %d: details = %v, want %v", n, p.Details, want.Details)
			}
			if got := filesIn(t, filepath.Dir(out.Path)); !maps.Equal(got, wantFiles) {
				t.Errorf("step %d: checkout = %q\nwant %q", n, got, wantFiles)
			}
			if _, err := s.Discard(t.Context(), co.Path); err != nil {
				t.Fatal(err)
			}
			wantNothingLeft(t, s, st)
		}
		// The record, two files, and the rename.
		if steps != 4 {
			t.Errorf("died at %d steps, want 4", steps)
		}
	})
}

func TestInterruptedRebaseKeepsALaterEdit(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st, co := rebasing(t, b)
		if !dieInRebase(t, s, 1, co.Path) {
			t.Fatal("the rebase did not die")
		}
		writeFile(t, co.Path, "later\n")
		p, out := refuseCheckin(t, s, st, co.Path, "CONFLICTED", 5, "checkout, lock")
		if filepath.Base(out.Path) != idA+"-renamed.md" || !strings.Contains(detail(p, "files"), idA+"-renamed.md") {
			t.Errorf("path = %s, details = %v", out.Path, p.Details)
		}
		if b, err := os.ReadFile(out.Path); err != nil || string(b) != "later\n" {
			t.Errorf("body = %q, %v", b, err)
		}
		if len(out.Rebase.HeadCopies) != 1 {
			t.Fatalf("head copies = %v", out.Rebase.HeadCopies)
		}
		if b, err := os.ReadFile(out.Rebase.HeadCopies[0]); err != nil || !strings.Contains(string(b), "theirs") {
			t.Errorf("head copy = %q, %v", b, err)
		}
	})
}

func TestDiscardOfAPendingRebaseLeavesNothing(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st, co := rebasing(t, b)
		if !dieInRebase(t, s, 1, co.Path) {
			t.Fatal("the rebase did not die")
		}
		if _, err := s.Discard(t.Context(), co.Path); err != nil {
			t.Fatal(err)
		}
		wantNothingLeft(t, s, st)
	})
}

// Marker-like text that a rebase did not write is a document's own.
func TestOnlyARebasesMarkersAreRefused(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "<<<<<<< HEAD\na\n=======\nb\n>>>>>>> branch\n")
		checkIn(t, s, co.Path)
	})
}

func TestDeletedAtTheHead(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, tc := range map[string]struct{ from, to map[string]string }{
			"document":                    {map[string]string{idA + "-plan.md": "plan"}, map[string]string{idA + "-plan.md": gone}},
			"unregistered, deleted":       {map[string]string{"plan.md": "plan"}, map[string]string{"plan.md": gone}},
			"unregistered, now has an id": {map[string]string{"plan.md": "plan"}, map[string]string{"plan.md": gone, idB + "-plan.md": "plan"}},
		} {
			t.Log(name)
			s := b.stores(t)
			st := b.init(t, s, "scratch", "")
			commitDocs(t, s, st, tc.from)
			co := checkOut(t, s, "plan")
			writeFile(t, co.Path, "mine")
			commitDocs(t, s, st, tc.to)
			refuseCheckin(t, s, st, co.Path, "DELETED_AT_HEAD", 5, "checkout, lock")
			if got := filesIn(t, filepath.Dir(co.Path)); len(got) != 1 || got[filepath.Base(co.Path)] != "mine" {
				t.Errorf("checkout = %v", got)
			}
			if _, err := s.Discard(t.Context(), co.Path); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestCheckinFollowsAMovedBranch(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		// One outside commit before the checkin, and one under it.
		commitTo(t, hostDir(t, s, st), map[string]string{"main.go": "1"})
		moved := false
		s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			if !moved && movesBranch(tx) {
				moved = true
				commitTo(t, hostDir(t, s, st), map[string]string{"main.go": "2"})
			}
			return call()
		}})
		out := checkIn(t, s, co.Path)
		if out.Cost.BranchAttempts != 2 || out.Cost.HostRequests < 2 {
			t.Errorf("cost = %+v, want two branch attempts", out.Cost)
		}
		if got := gittest.Run(t, hostDir(t, s, st), "show", "main:main.go"); got != "2" || committed(t, s, st, idA+"-plan.md") != "mine" {
			t.Errorf("main.go = %s", got)
		}
	})
}

func TestContendedCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			s := b.stores(t)
			st := b.policyStore(t, s, "scratch", policy)
			commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
			co := checkOut(t, s, "plan")
			writeFile(t, co.Path, "mine")
			var waits []time.Duration
			s.sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
			n := 0
			s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
				n++
				commitTo(t, hostDir(t, s, st), map[string]string{"main.go": strings.Repeat("x", n)})
				return call()
			}})
			out, err := s.Checkin(t.Context(), co.Path)
			p := wantCode(t, err, "CONTENDED", 75)
			if !strings.HasPrefix(detail(p, "kept"), "checkout") || out.Cost.BranchAttempts != branchAttempts || n != branchAttempts || len(waits) != branchAttempts-1 {
				t.Errorf("%s: %v after %d writes, waits %v, cost %+v", policy, p.Details, n, waits, out.Cost)
			}
			for i, wait := range waits {
				if limit := min(50*time.Millisecond<<i, 8*time.Second); wait < 0 || wait >= limit {
					t.Errorf("%s: wait %d is %s, want one under %s", policy, i+1, wait, limit)
				}
			}
			if committed(t, s, st, idA+"-plan.md") != "plan" {
				t.Error("the edit was committed")
			}

			// The end of the context's deadline ends the loop the same way.
			n = 0
			s.sleep = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
			_, err = s.Checkin(t.Context(), co.Path)
			wantCode(t, err, "CONTENDED", 75)
			s.sleep = func(context.Context, time.Duration) error { return context.Canceled }
			if _, err = s.Checkin(t.Context(), co.Path); !errors.Is(err, context.Canceled) || n != 2 {
				t.Errorf("error = %v after %d writes, want the cancellation after one each", err, n)
			}
			s.unhook()
			checkIn(t, s, co.Path)
		}
	})
}

func TestRefusedWriteIsNotRetried(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		n := 0
		s.hook(hooks{transact: func(githost.Transaction, func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			n++
			return "", githost.Usage{Requests: 1}, &githost.RefusedError{Err: fault.CodePermissionDenied.New("protected branch", "ask an owner")}
		}})
		p, _ := refuseCheckin(t, s, st, co.Path, "PERMISSION_DENIED", 4, "checkout, lock")
		if n != 1 || p.Fix != "ask an owner" {
			t.Errorf("%d writes, fix %q", n, p.Fix)
		}
	})
}

// dropReply makes the next content write land, or not, with no answer and no
// read-back.
func dropReply(s *Stores, lands bool) {
	blind := false
	s.hook(hooks{
		transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			if lands {
				if _, _, err := call(); err != nil {
					return "", githost.Usage{}, err
				}
			}
			blind = true
			return "", githost.Usage{}, errors.New("connection dropped")
		},
		readRefs: func() error {
			if blind {
				return errors.New("unreachable")
			}
			return nil
		},
	})
}

func TestUnresolvedCheckinThatLanded(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			for name, open := range map[string]func(*testing.T, *Stores, Store) Checkout{
				"committed": func(t *testing.T, s *Stores, st Store) Checkout {
					commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
					co := checkOut(t, s, "plan")
					writeFile(t, co.Path, "mine")
					return co
				},
				"unregistered": func(t *testing.T, s *Stores, st Store) Checkout {
					commitDocs(t, s, st, map[string]string{"plan.md": "plan"})
					return checkOut(t, s, "plan")
				},
				"new": func(t *testing.T, s *Stores, _ Store) Checkout {
					co, err := s.Create(t.Context(), "scratch:plan")
					if err != nil {
						t.Fatal(err)
					}
					return co
				},
			} {
				t.Run(name+" "+string(policy), func(t *testing.T) {
					s := b.stores(t)
					st := b.policyStore(t, s, "scratch", policy)
					co := open(t, s, st)
					writeFile(t, filepath.Join(filepath.Dir(co.Path), co.ID+"-att-x.png"), "\x00x")
					dropReply(s, true)
					_, err := s.Checkin(t.Context(), co.Path)
					p := wantCode(t, err, "UPSTREAM_ERROR", 75)
					if !strings.HasPrefix(detail(p, "kept"), "checkout") || !strings.Contains(p.Message, "may have") || !strings.Contains(p.Fix, "check in again") {
						t.Errorf("payload = %+v", p)
					}
					s.unhook()
					head := tipOf(t, s, st)

					if policy == docformat.PolicyExclusive {
						refuseCheckin(t, s, st, co.Path, "FENCED", 5, "checkout")
						return
					}
					// The document now has its id, and this checkout still holds it.
					_, err = s.Checkout(t.Context(), Input{Text: "plan"})
					wantCode(t, err, "CHECKED_OUT", 5)
					_, out := refuseCheckin(t, s, st, co.Path, "REBASED", 5, "checkout")
					if filepath.Base(out.Path) != co.ID+"-plan.md" || !exists(t, out.Path) || out.New {
						t.Errorf("rebased to %+v", out)
					}
					if again := checkIn(t, s, co.Path); !again.Unchanged || tipOf(t, s, st) != head {
						t.Errorf("second checkin = %+v", again)
					}
					wantNothingLeft(t, s, st)
				})
			}
		}
	})
}

func TestUnresolvedCheckinThatDidNotLand(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		dropReply(s, false)
		refuseCheckin(t, s, st, co.Path, "UPSTREAM_ERROR", 75, "checkout, lock")
		s.unhook()
		checkIn(t, s, co.Path)
		if committed(t, s, st, idA+"-plan.md") != "mine" {
			t.Error("the edit was lost")
		}
	})
}

// What fails after the commit does not make the checkin look refused.
func TestCheckinReportsAnUncleanEnd(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		if os.Getuid() == 0 {
			t.Skip("root ignores directory modes")
		}
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		claims := s.layout.claimsDir(st.Key)
		if err := os.Chmod(claims, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(claims, 0o700) })
		out, err := s.Checkin(t.Context(), co.Path)
		if err == nil || !strings.Contains(err.Error(), "is checked in as "+out.Commit) || out.Commit != tipOf(t, s, st) {
			t.Errorf("checkin = %+v, %v", out, err)
		}
		if p := wantCode(t, err, "UNKNOWN", 1); !strings.Contains(p.Fix, "then discard the checkout") || strings.Contains(p.Fix, "again") {
			t.Errorf("fix = %q", p.Fix)
		}
		if v, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(v, out) {
			t.Errorf("result = %+v, %v, want %+v", v, ok, out)
		}
	})
}

func rowOf(t *testing.T, s *Stores, st Store, id string) map[string]string {
	t.Helper()
	row, err := docformat.DecodeRow([]byte(committed(t, s, st, rowPath(t, id))))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for name, v := range row {
		out[name], _ = v.Text()
	}
	return out
}

func TestCreate(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.FixedZone("", 10*3600))
		s.now = func() time.Time { return now }
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{
			"notes/" + idA + "-first.md": "a", rowPath(t, idA): "order: \"a5\"\n",
			"notes/" + idB + "-second.md": "b", rowPath(t, idB): "order: \"not a key!\"\n",
			"other/" + idC + "-third.md": "c", rowPath(t, idC): "order: \"b00\"\n",
		})
		co, err := s.Create(t.Context(), "scratch:notes/cli-design")
		if err != nil {
			t.Fatal(err)
		}
		if !co.New || co.Address.String() != "" || filepath.Base(co.Path) != co.ID+"-cli-design.md" || filesIn(t, filepath.Dir(co.Path))[co.ID+"-cli-design.md"] != "# Cli design\n" {
			t.Errorf("create = %+v", co)
		}
		if got := locksOf(t, s, st); !slices.Equal(got, []string{co.ID}) {
			t.Errorf("locks = %v", got)
		}

		// Only its id names it.
		_, err = s.Resolve(t.Context(), Input{Text: "scratch:notes/cli-design"}, AcceptFind)
		wantCode(t, err, "NOT_FOUND", 3)
		res, err := s.Resolve(t.Context(), Input{Text: co.ID}, AcceptExact)
		if err != nil || !res.New || res.Document.ID != co.ID || res.Document.Name != "cli-design" {
			t.Errorf("Resolve = %+v, %v", res, err)
		}
		_, err = s.Get(t.Context(), Input{Text: co.ID})
		if p := wantCode(t, err, "NOT_FOUND", 3); !strings.Contains(p.Message, co.Path) {
			t.Errorf("message = %q", p.Message)
		}
		_, err = s.Checkout(t.Context(), Input{Text: co.ID})
		if p := wantCode(t, err, "CHECKED_OUT", 5); detail(p, "checkout_path") != co.Path {
			t.Errorf("details = %v", p.Details)
		}

		// It is committed even with the scaffold untouched.
		now = now.Add(time.Hour)
		out := checkIn(t, s, co.Path)
		if out.Address.String() != "scratch:notes/cli-design" || out.New || out.Unchanged || out.Lock != LockReleased {
			t.Errorf("checkin = %+v", out)
		}
		want := map[string]string{"created": "2026-12-01T10:00:00+10:00", "changed": "2026-12-01T10:00:00+10:00", "order": "a6"}
		if got := rowOf(t, s, st, co.ID); !maps.Equal(got, want) {
			t.Errorf("row = %v, want %v", got, want)
		}
		page, err := s.List(t.Context(), ListRequest{Dir: "scratch:notes"})
		if err != nil || page.Items[0].Address.String() != "scratch:notes/first" || page.Items[1].Address.String() != "scratch:notes/cli-design" {
			t.Errorf("listing = %+v, %v", page.Items, err)
		}
	})
}

func TestCreateRefusals(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{"notes/" + idA + "-plan.md": "a", "notes/loose.md": "b"})
		for address, code := range map[string]string{
			"scratch:notes/plan": "NAME_TAKEN", "scratch:notes/loose": "NAME_TAKEN",
			"scratch:notes/Plan": "INVALID_ARGUMENT", "notes/plan": "INVALID_ARGUMENT", idA: "INVALID_ARGUMENT",
			"scratch@v1:notes/new": "INVALID_ARGUMENT", "other:new": "NOT_FOUND",
		} {
			_, err := s.Create(t.Context(), address)
			p := fault.Payload(err)
			if p == nil || p.Code != code {
				t.Errorf("Create(%s) = %v, want %s", address, err, code)
			} else if code == "NAME_TAKEN" && !strings.Contains(p.Fix, "kb get "+address) {
				t.Errorf("fix = %q", p.Fix)
			}
		}
		wantNothingLeft(t, s, st)
	})
}

// The random source draws an id the head holds first, then a free one.
func TestCreateMintsAnIDTheHeadLacks(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		zeros := strings.Repeat("a", 10)
		commitDocs(t, s, st, map[string]string{"notes/" + zeros + "-plan.md": "a"})
		drawn := 0
		s.rand = readerFunc(func(p []byte) (int, error) {
			drawn++
			p[0] = byte(min(drawn/11, 1))
			return 1, nil
		})
		co, err := s.Create(t.Context(), "scratch:new")
		if err != nil || co.ID != "bbbbbbbbbb" {
			t.Errorf("Create = %+v, %v, want the second id drawn", co, err)
		}
	})
}

func TestNameTakenAtCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		co, err := s.Create(t.Context(), "scratch:notes/plan")
		if err != nil {
			t.Fatal(err)
		}
		commitDocs(t, s, st, map[string]string{"notes/" + idA + "-plan.md": "theirs"})
		p, _ := refuseCheckin(t, s, st, co.Path, "NAME_TAKEN", 5, "checkout, lock")
		if !strings.Contains(p.Fix, "kb get scratch:notes/plan") || !strings.Contains(p.Fix, co.ID+"-<new name>.md") {
			t.Errorf("fix = %q", p.Fix)
		}
		changedID := filepath.Join(filepath.Dir(co.Path), idB+"-mine.md")
		if err := os.Rename(co.Path, changedID); err != nil {
			t.Fatal(err)
		}
		_, err = s.Checkin(t.Context(), co.Path)
		if p := wantCode(t, err, "INVALID_FILENAME", 2); detail(p, "filename") != co.ID+"-mine.md" {
			t.Errorf("details = %v", p.Details)
		}
		renamed := filepath.Join(filepath.Dir(co.Path), co.ID+"-mine.md")
		if err := os.Rename(changedID, renamed); err != nil {
			t.Fatal(err)
		}
		if list, err := s.ListCheckouts(t.Context()); err != nil || list[0].Path != renamed {
			t.Errorf("listed at %v, %v, want %s", list, err, renamed)
		}
		if out := checkIn(t, s, co.Path); out.Address.String() != "scratch:notes/mine" || out.ID != co.ID {
			t.Errorf("checkin = %+v", out)
		}
	})
}

// A clash that a write outside docstore made is settled by moving the other
// document, since a checked-out one cannot move.
func TestNameTakenFromACommittedDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		commitDocs(t, s, st, map[string]string{idB + "-plan.md": "theirs"})
		p, _ := refuseCheckin(t, s, st, co.Path, "NAME_TAKEN", 5, "checkout, lock")
		if !strings.Contains(p.Fix, "kb move "+idB+" <new address>") {
			t.Errorf("fix = %q", p.Fix)
		}
	})
}

// No command can name a file with no id that shares the address, so the user
// renames it.
func TestNameTakenFromAnUnregisteredFile(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		commitDocs(t, s, st, map[string]string{"plan.md": "theirs"})
		p, _ := refuseCheckin(t, s, st, co.Path, "NAME_TAKEN", 5, "checkout, lock")
		if !strings.HasPrefix(p.Fix, "ask the user to rename the file with no id that is also named scratch:plan with git") ||
			strings.Contains(p.Fix, "kb move") {
			t.Errorf("fix = %q", p.Fix)
		}
	})
}

// A new document that was never checked in, with no checkout left to name, has
// the reader give the path.
func TestUnregisteredWithNoCheckoutLeavesThePathToTheReader(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		err := s.errUnregistered(t.Context(), Document{Store: st, Kind: testKind.StoreKind, ID: idA}, true)
		p := wantCode(t, err, "UNREGISTERED", 5)
		wantHolds(t, "fix", p.Fix, "kb checkin <path> first", "kb discard <path>")
	})
}

// A checkin stops when another command rebased the checkout after it read the
// files.
func TestCheckinOfACheckoutThatWasRebased(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.policyStore(t, s, "scratch", docformat.PolicyOptimistic)
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": lines})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, strings.Replace(lines, "one", "ONE", 1))
		other := b.open(t, s.layout, s.settings, nil)
		ran := false
		s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			if !ran {
				ran = true
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": strings.Replace(lines, "seven", "SEVEN", 1)})
				_, err := other.Checkin(t.Context(), co.Path)
				wantCode(t, err, "REBASED", 5)
			}
			return call()
		}})
		_, err := s.Checkin(t.Context(), co.Path)
		wantCode(t, err, "CONFLICT", 5)
		s.unhook()
		checkIn(t, s, co.Path)
		if got := committed(t, s, st, idA+"-plan.md"); got != "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN" {
			t.Errorf("committed %q", got)
		}
	})
}

func TestNewDocumentWithNoFileIsNotToldToDelete(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		b.init(t, s, "scratch", "")
		co, err := s.Create(t.Context(), "scratch:plan")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(co.Path); err != nil {
			t.Fatal(err)
		}
		_, err = s.Checkin(t.Context(), co.Path)
		want := "restore " + filepath.Base(co.Path) + ", or run kb discard " + filepath.Dir(co.Path)
		if p := wantCode(t, err, "DOCUMENT_MISSING", 2); !strings.HasPrefix(p.Fix, want) || strings.Contains(p.Fix, "delete") {
			t.Errorf("fix = %q, want %q and no delete", p.Fix, want)
		}
	})
}

func TestCheckinThatEmptiesADocument(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		start   func(t *testing.T, s *Stores, st Store) Checkout
		deletes string
	}{
		"registered": {func(t *testing.T, s *Stores, st Store) Checkout {
			commitDocs(t, s, st, map[string]string{idA + "-plan.md": lines})
			return checkOut(t, s, "plan")
		}, "kb delete scratch:plan"},
		"unregistered": {func(t *testing.T, s *Stores, st Store) Checkout {
			commitDocs(t, s, st, map[string]string{"plan.md": lines})
			return checkOut(t, s, "plan")
		}, "kb delete scratch:plan"},
		"new": {func(t *testing.T, s *Stores, _ Store) Checkout {
			co, err := s.Create(t.Context(), "scratch:plan")
			if err != nil {
				t.Fatal(err)
			}
			return co
		}, ""},
		"rebased": {func(t *testing.T, s *Stores, st Store) Checkout {
			commitDocs(t, s, st, map[string]string{idA + "-plan.md": lines})
			co := checkOut(t, s, "plan")
			writeFile(t, co.Path, strings.Replace(lines, "one", "ONE", 1))
			commitDocs(t, s, st, map[string]string{idA + "-plan.md": strings.Replace(lines, "seven", "SEVEN", 1)})
			refuseCheckin(t, s, st, co.Path, "REBASED", 5, "checkout, lock")
			return co
		}, "kb delete scratch:plan"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onEachBackend(t, func(t *testing.T, b *backend) {
				s := b.stores(t)
				s.settings.Vocabulary = kbVocabulary
				st := b.init(t, s, "scratch", "")
				co := tc.start(t, s, st)
				if err := os.Truncate(co.Path, 0); err != nil {
					t.Fatal(err)
				}
				p, _ := refuseCheckin(t, s, st, co.Path, "DOCUMENT_EMPTY", 2, "")
				if locks := locksOf(t, s, st); !slices.Contains(locks, co.ID) {
					t.Errorf("locks = %v, want one for %s", locks, co.ID)
				}
				wantHolds(t, "fix", p.Fix, "write the document's text", "kb checkin "+co.Path, "kb discard "+filepath.Dir(co.Path), tc.deletes)
				if tc.deletes == "" && strings.Contains(p.Fix, "delete") {
					t.Errorf("fix = %q, want no delete", p.Fix)
				}
				if live, err := s.ListCheckouts(t.Context()); err != nil || len(live) != 1 || live[0].Ckid != co.Ckid {
					t.Errorf("checkouts = %+v, %v", live, err)
				}
				if tc.deletes != "" && body(t, s, "plan") == "" {
					t.Error("the committed text is gone")
				}

				writeFile(t, co.Path, "\n \n")
				checkIn(t, s, co.Path)
				if got := body(t, s, "plan"); got != "\n \n" {
					t.Errorf("body = %q", got)
				}
				wantNothingLeft(t, s, st)
			})
		})
	}
}

func TestCheckinKeepsStagedMetadataOfAnEmptiedDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		co := checkOut(t, s, idA)
		if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(co.Path, 0); err != nil {
			t.Fatal(err)
		}
		refuseCheckin(t, s, st, co.Path, "DOCUMENT_EMPTY", 2, "")
		if recs, err := s.records(st.Key); err != nil || len(recs) != 1 || !strings.Contains(recs[0].StagedRow, "accepted") {
			t.Errorf("records = %+v, %v", recs, err)
		}
	})
}

func TestCheckinOfADocumentThatWasAlreadyEmpty(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		commitDocs(t, s, st, map[string]string{planFile: "", "bare.md": ""})
		co := checkOut(t, s, idA)
		if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Attach(t.Context(), co.Path, writeTemp(t, "x"), "a.txt"); err != nil {
			t.Fatal(err)
		}
		if out := checkIn(t, s, co.Path); out.Commit == "" || len(out.Added) != 1 {
			t.Errorf("checkin = %+v", out)
		}
		if got := fields(t, s, st, idA)["status"]; got != `"accepted"` {
			t.Errorf("status = %s", got)
		}

		bare := checkOut(t, s, "bare")
		checkIn(t, s, bare.Path)
		if got := committed(t, s, st, bare.ID+"-bare.md"); got != "" {
			t.Errorf("registered %q", got)
		}
		wantNothingLeft(t, s, st)
	})
}

func TestCreateWithNoBody(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		noTransactions(t, s)
		_, err := s.CreateWithBody(t.Context(), "scratch:plan", nil)
		wantCode(t, err, "DOCUMENT_EMPTY", 2)
		if live, err := s.ListCheckouts(t.Context()); err != nil || len(live) != 0 {
			t.Errorf("checkouts = %+v, %v", live, err)
		}
		wantNothingLeft(t, s, st)
	})
}

func TestCreateWithBody(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		out, err := s.CreateWithBody(t.Context(), "scratch:plan", []byte("whole"))
		if err != nil || out.Commit != tipOf(t, s, st) || out.Address.String() != "scratch:plan" || body(t, s, "plan") != "whole" {
			t.Errorf("CreateWithBody = %+v, %v", out, err)
		}
		// Two lock writes and the checkin's.
		if out.Cost.HostWrites < 3 || out.Cost.BranchAttempts != 1 {
			t.Errorf("cost = %+v", out.Cost)
		}
		wantNothingLeft(t, s, st)

		s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			if movesBranch(tx) {
				return "", githost.Usage{}, &githost.RefusedError{Err: fault.CodePermissionDenied.New("protected", "ask")}
			}
			return call()
		}})
		out, err = s.CreateWithBody(t.Context(), "scratch:kept", []byte("kept"))
		wantCode(t, err, "PERMISSION_DENIED", 4)
		if v, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(v, out) {
			t.Errorf("result = %+v, %v, want %+v", v, ok, out)
		}
		if b, readErr := os.ReadFile(out.Path); readErr != nil || string(b) != "kept" || !out.New {
			t.Errorf("copy = %q, %v in %+v", b, readErr, out)
		}
	})
}

func TestUnregisteredDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		dir := hostDir(t, s, st)
		commitDocs(t, s, st, map[string]string{"notes/todo.md": "todo\n", "notes/" + idB + "-x.md": "x"})
		commitDocs(t, s, st, map[string]string{"notes/todo.md": "todo, later\n"})
		co := checkOut(t, s, "todo")
		if filepath.Base(co.Path) != "todo.md" || co.Address.String() != "scratch:notes/todo" || co.New {
			t.Errorf("checkout = %+v", co)
		}
		diff, err := s.Diff(t.Context(), co.Path)
		if err != nil || diff.Unchanged || !strings.Contains(string(diff.Text), "rename to notes/"+co.ID+"-todo.md") {
			t.Errorf("diff = %s, %v", diff.Text, err)
		}
		out := checkIn(t, s, co.Path)
		if out.Unchanged || out.ID != co.ID || out.Address.String() != "scratch:notes/todo" {
			t.Errorf("checkin = %+v", out)
		}
		if committed(t, s, st, "notes/todo.md") != gone || committed(t, s, st, "notes/"+co.ID+"-todo.md") != "todo, later" {
			t.Error("the file was not renamed as it was")
		}
		added := gittest.Run(t, dir, "log", "--diff-filter=A", "--format=%cI", "main", "--", ".docstore/notes/todo.md")
		if row := rowOf(t, s, st, co.ID); row["created"] != added || row["order"] != "a0" || row["changed"] == added {
			t.Errorf("row = %v, want it created at %s", row, added)
		}
		wantNothingLeft(t, s, st)

		// Discard leaves it unregistered.
		commitDocs(t, s, st, map[string]string{"notes/more.md": "more"})
		more := checkOut(t, s, "more")
		if _, err := s.Discard(t.Context(), more.Path); err != nil || committed(t, s, st, "notes/more.md") != "more" {
			t.Errorf("discard: %v", err)
		}
		wantNothingLeft(t, s, st)
	})
}

func TestUnregisteredChangedAtTheHead(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{"todo.md": lines})
		co := checkOut(t, s, "todo")
		writeFile(t, co.Path, strings.Replace(lines, "one", "ONE", 1))
		commitDocs(t, s, st, map[string]string{"todo.md": strings.Replace(lines, "seven", "SEVEN", 1)})
		refuseCheckin(t, s, st, co.Path, "REBASED", 5, "checkout, lock")
		if got, err := s.Get(t.Context(), Input{Text: "todo"}); err != nil || got.Live == nil {
			t.Errorf("live = %v, %v", got.Live, err)
		}
		checkIn(t, s, co.Path)
		if got := committed(t, s, st, co.ID+"-todo.md"); got != "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN" {
			t.Errorf("committed %q", got)
		}
		wantNothingLeft(t, s, st)
	})
}

// A rebase keeps the name that the holder gave a document with no committed one.
func TestRebaseKeepsTheNameOfAnUnregisteredDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for file, name := range map[string]string{"README.md": "readme", "todo.md": "tasks"} {
			for what, tc := range map[string]struct{ theirs, code, files string }{
				"apart":    {strings.Replace(lines, "seven", "SEVEN", 1), "REBASED", ""},
				"one line": {strings.Replace(lines, "one", "theirs", 1), "CONFLICTED", "ID-" + name + ".md"},
			} {
				t.Run(file+" "+what, func(t *testing.T) {
					s := b.stores(t)
					st := b.init(t, s, "scratch", "")
					commitDocs(t, s, st, map[string]string{file: lines})
					co := checkOut(t, s, "scratch:"+strings.TrimSuffix(file, ".md"))
					renamed := filepath.Join(filepath.Dir(co.Path), co.ID+"-"+name+".md")
					if err := os.Rename(co.Path, renamed); err != nil {
						t.Fatal(err)
					}
					writeFile(t, renamed, strings.Replace(lines, "one", "ONE", 1))
					commitDocs(t, s, st, map[string]string{file: tc.theirs})

					p, out := refuseCheckin(t, s, st, co.Path, tc.code, 5, "checkout, lock")
					if out.Rebase == nil || out.Rebase.Renamed || out.Path != renamed || !exists(t, renamed) || exists(t, co.Path) {
						t.Fatalf("checkin = %+v, rebase %+v, want the file at %s", out, out.Rebase, renamed)
					}
					if detail(p, "path") != "" || detail(p, "files") != strings.Replace(tc.files, "ID", co.ID, 1) {
						t.Errorf("details = %v", p.Details)
					}
					writeFile(t, renamed, "settled")
					if out := checkIn(t, s, renamed); out.Address.String() != "scratch:"+name {
						t.Errorf("checkin = %+v", out)
					}
					if committed(t, s, st, file) != gone || committed(t, s, st, co.ID+"-"+name+".md") != "settled" {
						t.Error("the document was not committed under its new name")
					}
					wantNothingLeft(t, s, st)
				})
			}
		}
	})
}

// A head that moves a document to another directory does not rename it.
func TestRebaseOntoAMove(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{"notes/" + idA + "-plan.md": lines})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		commitDocs(t, s, st, map[string]string{"notes/" + idA + "-plan.md": gone, "live/" + idA + "-plan.md": lines})
		_, out := refuseCheckin(t, s, st, co.Path, "REBASED", 5, "checkout, lock")
		if out.Rebase == nil || out.Rebase.Renamed || out.Path != co.Path || out.Address.String() != "scratch:live/plan" {
			t.Errorf("checkin = %+v, rebase %+v", out, out.Rebase)
		}
		checkIn(t, s, co.Path)
		if got := committed(t, s, st, "live/"+idA+"-plan.md"); got != "mine" {
			t.Errorf("committed %q", got)
		}
	})
}

func TestInvalidFilenames(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", "README.md": "read"})
		co := checkOut(t, s, "plan")
		dir := filepath.Dir(co.Path)
		for file, want := range map[string]string{
			"shot.png": idA + "-att-shot.png", idA + "-My Shot.png": idA + "-att-my-shot.png", idB + "-att-x.png": idA + "-att-x.png",
			"noext": idA + "-att-<name>.<extension>", idB + "-plan.md": idA + "-att-" + idB + "-plan.md",
		} {
			writeFile(t, filepath.Join(dir, file), "x")
			_, err := s.Checkin(t.Context(), co.Path)
			p := wantCode(t, err, "INVALID_FILENAME", 2)
			if got := detail(p, "filename"); got != want {
				t.Errorf("%s: filename = %q, want %q", file, got, want)
			}
			if err := os.Remove(filepath.Join(dir, file)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(filepath.Join(dir, idA+"-att-x.png"), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := s.Checkin(t.Context(), co.Path)
		wantCode(t, err, "INVALID_FILENAME", 2)
		if err := os.Remove(filepath.Join(dir, idA+"-att-x.png")); err != nil {
			t.Fatal(err)
		}

		renamed := filepath.Join(dir, idA+"-new.md")
		if err := os.Rename(co.Path, renamed); err != nil {
			t.Fatal(err)
		}
		_, err = s.Checkin(t.Context(), co.Path)
		if p := wantCode(t, err, "INVALID_FILENAME", 2); detail(p, "filename") != idA+"-plan.md" || !strings.Contains(p.Fix, "kb move "+idA) {
			t.Errorf("renamed: %v, fix %q", p.Details, p.Fix)
		}
		if err := os.Remove(renamed); err != nil {
			t.Fatal(err)
		}
		_, err = s.Checkin(t.Context(), co.Path)
		if p := wantCode(t, err, "DOCUMENT_MISSING", 2); !strings.Contains(p.Fix, "kb delete scratch:plan --force") || detail(p, "kept") != "" {
			t.Errorf("missing: fix %q, details %v", p.Fix, p.Details)
		}

		readme := checkOut(t, s, "scratch:README")
		_, err = s.Checkin(t.Context(), readme.Path)
		p := wantCode(t, err, "INVALID_FILENAME", 2)
		if detail(p, "filename") != readme.ID+"-readme.md" {
			t.Fatalf("details = %v", p.Details)
		}
		if err := os.Rename(readme.Path, filepath.Join(filepath.Dir(readme.Path), detail(p, "filename"))); err != nil {
			t.Fatal(err)
		}
		if out := checkIn(t, s, readme.Path); out.Address.String() != "scratch:readme" {
			t.Errorf("checkin = %+v", out)
		}
	})
}

func TestTightenedSchema(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		row := "status: \"odd\"\n"
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", rowPath(t, idA): row, idA + "-att-big.bin": strings.Repeat("x", 2000)})
		co := checkOut(t, s, "plan")
		fresh, err := s.Create(t.Context(), "scratch:new")
		if err != nil {
			t.Fatal(err)
		}
		commitDocs(t, s, st, map[string]string{"config.cue": "size_cap: \"1KiB\"\n" +
			configWith("scratch", docformat.PolicyExclusive, "status: {type: \"enum\", values: [\"draft\"]}")})
		writeFile(t, co.Path, "mine")
		checkIn(t, s, co.Path)
		if committed(t, s, st, rowPath(t, idA)) != strings.TrimSpace(row) {
			t.Error("the row was rewritten")
		}

		opened, err := s.openCheckout(t.Context(), fresh.Path)
		if err != nil {
			t.Fatal(err)
		}
		stage := func(row string) {
			t.Helper()
			if err := s.save(opened, func(r *record) { r.StagedRow = row }); err != nil {
				t.Fatal(err)
			}
		}
		stage("status: \"odd\"\norder: \"a4\"\n")
		p, _ := refuseCheckin(t, s, st, fresh.Path, "SCHEMA_INVALID", 5, "checkout, staged row, lock")
		if !strings.Contains(p.Message, "status") || !strings.Contains(p.Message, "draft") {
			t.Errorf("message = %q", p.Message)
		}
		stage("status: \"draft\"\norder: \"a4\"\n")
		big := filepath.Join(filepath.Dir(fresh.Path), fresh.ID+"-att-big.bin")
		writeFile(t, big, strings.Repeat("x", 1025))
		_, err = s.Checkin(t.Context(), fresh.Path)
		if p := wantCode(t, err, "TOO_LARGE", 2); detail(p, "size_cap") != "1KiB" {
			t.Errorf("details = %v", p.Details)
		}
		writeFile(t, big, strings.Repeat("x", 1024))
		checkIn(t, s, fresh.Path)
		if got := rowOf(t, s, st, fresh.ID); got["status"] != "draft" || got["order"] != "a4" || got["created"] == "" {
			t.Errorf("row = %v", got)
		}
	})
}

func TestAttach(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", "config.cue": "size_cap: \"1KiB\"\n" + configWith("scratch", docformat.PolicyExclusive, "")})
		co := checkOut(t, s, "plan")
		src := t.TempDir()
		shot, notes := filepath.Join(src, "My Shot.PNG"), filepath.Join(src, "notes.tar.gz")
		writeFile(t, shot, "shot")
		writeFile(t, notes, "notes")

		got, err := s.Attach(t.Context(), co.Path, shot, "")
		want := Attached{Checkout: co.CheckoutInfo, Name: "my-shot.png", Path: filepath.Join(filepath.Dir(co.Path), idA+"-att-my-shot.png"), Link: "![my-shot.png](" + idA + "-att-my-shot.png)"}
		if err != nil || got != want || filesIn(t, filepath.Dir(co.Path))[idA+"-att-my-shot.png"] != "shot" {
			t.Errorf("Attach = %+v, %v, want %+v", got, err, want)
		}
		want.Existing = true
		if got, err = s.Attach(t.Context(), co.Path, shot, ""); err != nil || got != want {
			t.Errorf("again = %+v, %v", got, err)
		}
		if got, err = s.Attach(t.Context(), co.Path, notes, "Source Notes.gz"); err != nil || got.Link != "[source-notes.gz]("+idA+"-att-source-notes.gz)" {
			t.Errorf("named = %+v, %v", got, err)
		}
		_, err = s.Attach(t.Context(), co.Path, notes, "my-shot.png")
		if p := wantCode(t, err, "NAME_TAKEN", 5); !strings.Contains(p.Fix, "--name") || !strings.Contains(p.Fix, "overwrite") {
			t.Errorf("fix = %q", p.Fix)
		}
		_, err = s.Attach(t.Context(), co.Path, notes, "source")
		if p := wantCode(t, err, "INVALID_FILENAME", 2); detail(p, "filename") != idA+"-att-source.gz" {
			t.Errorf("details = %v", p.Details)
		}
		big := filepath.Join(src, "big.bin")
		writeFile(t, big, strings.Repeat("x", 1025))
		_, err = s.Attach(t.Context(), co.Path, big, "")
		if p := wantCode(t, err, "TOO_LARGE", 2); detail(p, "size_cap") != "1KiB" {
			t.Errorf("details = %v", p.Details)
		}
		writeFile(t, big, strings.Repeat("x", 1024))
		if _, err = s.Attach(t.Context(), co.Path, big, ""); err != nil {
			t.Errorf("a file at the cap: %v", err)
		}
		_, err = s.Attach(t.Context(), co.Path, filepath.Join(src, "none.png"), "")
		wantCode(t, err, "NOT_FOUND", 3)
		_, err = s.Attach(t.Context(), co.Path, src, "dir.png")
		wantCode(t, err, "INVALID_ARGUMENT", 2)
		if out := checkIn(t, s, co.Path); len(out.Added) != 3 {
			t.Errorf("added = %v", out.Added)
		}
	})
}

func TestDiff(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{"n/" + idA + "-plan.md": lines, "n/" + idA + "-att-x.png": "\x00x", "n/" + idA + "-att-y.txt": "y\n"})
		co := checkOut(t, s, "plan")
		if d, err := s.Diff(t.Context(), co.Path); err != nil || !d.Unchanged || len(d.Text) != 0 {
			t.Errorf("diff = %+v, %v", d, err)
		}
		dir := filepath.Dir(co.Path)
		writeFile(t, co.Path, strings.Replace(lines, "four", "FOUR", 1))
		writeFile(t, filepath.Join(dir, idA+"-att-x.png"), "\x00new")
		if err := os.Remove(filepath.Join(dir, idA+"-att-y.txt")); err != nil {
			t.Fatal(err)
		}
		head := tipOf(t, s, st)
		d, err := s.Diff(t.Context(), dir)
		if err != nil || d.Unchanged {
			t.Fatalf("diff = %+v, %v", d, err)
		}
		for _, want := range []string{
			"--- a/n/" + idA + "-plan.md\n+++ b/n/" + idA + "-plan.md\n", "-four\n+FOUR\n",
			"Binary files a/n/" + idA + "-att-x.png and b/n/" + idA + "-att-x.png differ", "deleted file mode 100644", "-y\n",
		} {
			if !strings.Contains(string(d.Text), want) {
				t.Errorf("diff =\n%s\nwant %q in it", d.Text, want)
			}
		}
		if tipOf(t, s, st) != head {
			t.Error("diff moved the branch")
		}

		fresh, err := s.Create(t.Context(), "scratch:n/new-doc")
		if err != nil {
			t.Fatal(err)
		}
		if d, err := s.Diff(t.Context(), fresh.Path); err != nil || d.Unchanged || !strings.Contains(string(d.Text), "new file mode 100644") || !strings.Contains(string(d.Text), "+# New doc") {
			t.Errorf("diff = %s, %v", d.Text, err)
		}
	})
}

func TestConfigCheckout(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		s.settings.Vocabulary = kbVocabulary
		st := b.init(t, s, "scratch", "")
		broken := declared + "name: \"scratch\"\nfields: {}\nodd: 1\n"
		commitDocs(t, s, st, map[string]string{"config.cue": broken, idA + "-plan.md": "plan"})
		co, err := s.CheckoutConfig(t.Context(), "scratch")
		if err != nil {
			t.Fatal(err)
		}
		if co.Path != filepath.Join(s.layout.copiesRoot(), st.Key, ".config", co.Ckid, "config.cue") || !co.Config || co.ID != "" {
			t.Errorf("checkout = %+v", co)
		}
		_, err = s.CheckoutConfig(t.Context(), "scratch")
		if p := wantCode(t, err, "CHECKED_OUT", 5); detail(p, "checkout_path") != co.Path {
			t.Errorf("details = %v", p.Details)
		}
		_, err = s.Attach(t.Context(), co.Path, co.Path, "")
		wantCode(t, err, "INVALID_ARGUMENT", 2)

		refuse := func(content, code string, exit int, message string) {
			t.Helper()
			writeFile(t, co.Path, content)
			before := tipOf(t, s, st)
			_, err := s.Checkin(t.Context(), co.Path)
			if p := wantCode(t, err, code, exit); !strings.Contains(p.Message, message) {
				t.Errorf("message = %q, want %q in it", p.Message, message)
			}
			if tipOf(t, s, st) != before {
				t.Error("the branch moved")
			}
		}
		refuse(broken+"more: 2\n", "CONFIG_REJECTED", 2, "odd")
		refuse(declared+"name: \"other\"\nfields: {}\n", "CONFIG_REJECTED", 2, "never changes")
		refuse("", "CONFIG_REJECTED", 2, "name: required")
		// The driver named is the one in effect already, so a lock does not stand
		// in the way.
		lockElsewhere(t, s, st, idB)
		withDriver := "driver: \"github-api\"\n" + configWith("scratch", docformat.PolicyOptimistic, "")
		writeFile(t, co.Path, withDriver)

		d, err := s.Diff(t.Context(), co.Path)
		if err != nil || !strings.Contains(string(d.Text), "+++ b/config.cue") {
			t.Errorf("diff = %s, %v", d.Text, err)
		}
		if out := checkIn(t, s, co.Path); !out.Config || out.Commit != tipOf(t, s, st) {
			t.Errorf("checkin = %+v", out)
		}
		if got := gittest.Run(t, hostDir(t, s, st), "log", "-1", "--format=%s", "HEAD"); got != "store config checkin scratch" {
			t.Errorf("message = %q", got)
		}
		forceRelease(t, s, st, idB)
		wantNothingLeft(t, s, st)
		// The new policy applies at once.
		if doc := checkOut(t, s, "plan"); doc.Policy != docformat.PolicyOptimistic {
			t.Errorf("policy = %s", doc.Policy)
		}

		if co, err = s.CheckoutConfig(t.Context(), "scratch"); err != nil {
			t.Fatal(err)
		}
		writeFile(t, co.Path, strings.Replace(withDriver, "optimistic", "exclusive", 1))
		commitDocs(t, s, st, map[string]string{"config.cue": withDriver + "size_cap: \"1MiB\"\n"})
		refuseCheckin(t, s, st, co.Path, "REBASED", 5, "checkout")
		checkIn(t, s, co.Path)
		if got := committed(t, s, st, "config.cue"); !strings.Contains(got, "exclusive") || !strings.Contains(got, "1MiB") {
			t.Errorf("config = %s", got)
		}

		if co, err = s.CheckoutConfig(t.Context(), "scratch"); err != nil {
			t.Fatal(err)
		}
		s.settings.Identity = gitcli.Identity{}
		if out := checkIn(t, s, co.Path); !out.Unchanged {
			t.Errorf("checkin = %+v", out)
		}
		commitDocs(t, s, st, map[string]string{"config.cue": gone})
		_, err = s.CheckoutConfig(t.Context(), "scratch")
		wantCode(t, err, "STORE_CONFIG_MISSING", 78)
	})
}

func TestCheckinRefusesAnUnreadableConfig(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		for config, code := range map[string]string{
			gone: "STORE_CONFIG_MISSING", "later: 1\n": "STORE_CONFIG_INVALID", declared + "later: 1\n": "STORE_CONFIG_INVALID",
		} {
			commitDocs(t, s, st, map[string]string{"config.cue": configWith("scratch", docformat.PolicyExclusive, "")})
			commitDocs(t, s, st, map[string]string{"config.cue": config})
			_, err := s.Checkin(t.Context(), co.Path)
			wantCode(t, err, code, 78)
			_, err = s.Attach(t.Context(), co.Path, co.Path, "x.png")
			wantCode(t, err, code, 78)
			// A read needs the kind alone.
			if got, err := s.Get(t.Context(), Input{Text: "plan"}); !strings.HasPrefix(config, declared) {
				wantCode(t, err, code, 78)
			} else if err != nil || string(got.Body) != "plan" {
				t.Errorf("Get = %q, %v", got.Body, err)
			}
		}
	})
}

func TestAmendKeepsTheRestOfAnError(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	inner := fault.CodeRateLimited.New("limited", "wait").WithRetryAfter("1m").WithDetails([2]string{"attempts", "4"}).WithCause(cause)
	for name, err := range map[string]error{"alone": inner, "wrapped": errors.Join(errors.New("first"), inner)} {
		got := amend(err, [2]string{"kept", "checkout"})
		p := fault.Payload(got)
		want := *fault.Payload(err)
		want.Details = append(want.Details, [2]string{"kept", "checkout"})
		if !reflect.DeepEqual(*p, want) || !errors.Is(got, cause) {
			t.Errorf("%s: payload = %+v, want %+v", name, *p, want)
		}
	}
	if p := fault.Payload(amend(errors.New("plain"), [2]string{"kept", "x"})); p.Message != "plain" || len(p.Details) > 0 {
		t.Error("an error with no code changed")
	}
}

// A change made after a checkin read the files is neither lost nor committed.
func TestChangeDuringCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		doc := idA + "-plan.md"
		attach := func(t *testing.T, s *Stores, co Checkout) {
			t.Helper()
			src := filepath.Join(t.TempDir(), "x.png")
			writeFile(t, src, "x")
			if _, err := b.open(t, s.layout, s.settings, nil).Attach(t.Context(), co.Path, src, ""); err != nil {
				t.Error(err)
			}
		}
		save := func(content string) func(*testing.T, *Stores, Checkout) {
			return func(t *testing.T, _ *Stores, co Checkout) { t.Helper(); writeFile(t, co.Path, content) }
		}
		config := func(size string) string {
			return configWith("scratch", docformat.PolicyExclusive, "") + "size_cap: \"" + size + "\"\n"
		}
		for name, tc := range map[string]struct {
			file, content string
			config        bool
			// mine is the edit to check in, or empty for none.
			mine   string
			change func(*testing.T, *Stores, Checkout)
			// want is committed after the second checkin, by path with the id as ID.
			want map[string]string
		}{
			"attach": {
				file: doc, content: "plan", mine: "mine", change: attach,
				want: map[string]string{"ID-plan.md": "mine", "ID-att-x.png": "x"},
			},
			"attach to an unregistered document": {
				file: "todo.md", content: "todo", mine: "mine", change: attach,
				want: map[string]string{"todo.md": gone, "ID-todo.md": "mine", "ID-att-x.png": "x"},
			},
			"save in an unregistered document": {
				file: "todo.md", content: "todo", mine: "mine", change: save("later"),
				want: map[string]string{"todo.md": gone, "ID-todo.md": "later"},
			},
			"save with nothing to commit": {
				file: doc, content: "plan", change: save("later"),
				want: map[string]string{"ID-plan.md": "later"},
			},
			"save in a config": {
				file: doc, content: "plan", config: true, mine: config("1MiB"), change: save(config("2MiB")),
				want: map[string]string{"config.cue": strings.TrimSpace(config("2MiB"))},
			},
		} {
			for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
				if policy == docformat.PolicyOptimistic && (tc.config || tc.mine == "") {
					// Neither makes a host write besides the commit to change it in.
					continue
				}
				t.Run(name+" "+string(policy), func(t *testing.T) {
					s := b.stores(t)
					s.settings.Vocabulary = kbVocabulary
					st := b.policyStore(t, s, "scratch", policy)
					commitDocs(t, s, st, map[string]string{tc.file: tc.content})
					var co Checkout
					if tc.config {
						var err error
						if co, err = s.CheckoutConfig(t.Context(), "scratch"); err != nil {
							t.Fatal(err)
						}
					} else {
						co = checkOut(t, s, strings.TrimSuffix(strings.TrimPrefix(tc.file, idA+"-"), ".md"))
					}
					if tc.mine != "" {
						writeFile(t, co.Path, tc.mine)
					}
					before := tipOf(t, s, st)
					s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
						tc.change(t, s, co)
						return call()
					}})
					out, err := s.Checkin(t.Context(), co.Path)
					s.unhook()
					p := wantCode(t, err, "CONFLICT", 5)
					if detail(p, "kept") != "checkout" || p.Fix != "run kb checkin "+out.Path+" again to commit the later change" {
						t.Errorf("details = %v, fix = %q", p.Details, p.Fix)
					}
					if v, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(v, out) {
						t.Errorf("result = %+v, %v, want %+v", v, ok, out)
					}
					if head := tipOf(t, s, st); out.Unchanged || (tc.mine == "") != (out.Commit == "") || (out.Commit != "" && out.Commit != head) || (tc.mine == "" && head != before) {
						t.Errorf("checkin = %+v with the head %s", out, head)
					}
					if !exists(t, out.Path) || len(locksOf(t, s, st)) != 0 {
						t.Errorf("path %s, locks %v", out.Path, locksOf(t, s, st))
					}

					if again := checkIn(t, s, out.Path); again.Commit == "" {
						t.Errorf("second checkin = %+v", again)
					}
					for file, want := range tc.want {
						if got := committed(t, s, st, strings.Replace(file, "ID", co.ID, 1)); got != want {
							t.Errorf("%s = %q, want %q", file, got, want)
						}
					}
					wantNothingLeft(t, s, st)
				})
			}
		}
	})
}

// A checkout that another command ended once the commit landed has ended.
func TestDiscardDuringCheckin(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.policyStore(t, s, "scratch", docformat.PolicyOptimistic)
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
		co := checkOut(t, s, "plan")
		writeFile(t, co.Path, "mine")
		other := b.open(t, s.layout, s.settings, nil)
		s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			out, usage, err := call()
			if _, err := other.Discard(t.Context(), co.Path); err != nil {
				t.Error(err)
			}
			return out, usage, err
		}})
		if out := checkIn(t, s, co.Path); out.Commit != tipOf(t, s, st) || committed(t, s, st, idA+"-plan.md") != "mine" {
			t.Errorf("checkin = %+v", out)
		}
		wantNothingLeft(t, s, st)
	})
}

// A command judges a checkout's files by its record as it is under the store's
// lock, not as it was when the command found the checkout.
func TestCheckoutChangedSinceItWasOpened(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		doc := idA + "-plan.md"
		commands := map[string]func(*testing.T, *Stores, string) error{
			"checkin": func(t *testing.T, s *Stores, p string) error { _, err := s.Checkin(t.Context(), p); return err },
			"diff":    func(t *testing.T, s *Stores, p string) error { _, err := s.Diff(t.Context(), p); return err },
			"attach": func(t *testing.T, s *Stores, p string) error {
				src := filepath.Join(t.TempDir(), "x.png")
				writeFile(t, src, "x")
				_, err := s.Attach(t.Context(), p, src, "")
				return err
			},
		}
		for name, tc := range map[string]struct {
			mine string
			// change runs as another command, with the checkout open.
			change      func(*testing.T, *Stores, Store, string)
			code        string
			exit        int
			kept        string
			recoverable bool
		}{
			"ended": {
				mine: "mine",
				change: func(t *testing.T, other *Stores, _ Store, p string) {
					if _, err := other.Discard(t.Context(), p); err != nil {
						t.Error(err)
					}
				},
				code: "NOT_FOUND", exit: 3,
			},
			"rebased onto a rename": {
				mine: "mine",
				change: func(t *testing.T, other *Stores, st Store, p string) {
					commitDocs(t, other, st, map[string]string{doc: gone, idA + "-renamed.md": lines})
					_, err := other.Checkin(t.Context(), p)
					wantCode(t, err, "REBASED", 5)
				},
				code: "CONFLICT", exit: 5, kept: "checkout, lock", recoverable: true,
			},
			// The other command has nothing to commit, releases the lock, and then
			// finds a later change.
			"lost its lock to a later change": {
				mine: lines,
				change: func(t *testing.T, other *Stores, _ Store, p string) {
					other.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
						writeFile(t, p, "later")
						return call()
					}})
					_, err := other.Checkin(t.Context(), p)
					wantCode(t, err, "CONFLICT", 5)
				},
				code: "CONFLICT", exit: 5, kept: "checkout", recoverable: true,
			},
		} {
			for command, run := range commands {
				t.Run(name+" "+command, func(t *testing.T) {
					s := b.stores(t)
					st := b.init(t, s, "scratch", "")
					commitDocs(t, s, st, map[string]string{doc: lines})
					co := checkOut(t, s, "plan")
					writeFile(t, co.Path, tc.mine)
					other := b.open(t, s.layout, s.settings, nil)
					s.opened = func() { tc.change(t, other, st, co.Path) }
					err := run(t, s, co.Path)
					s.opened = func() {}
					p := wantCode(t, err, tc.code, tc.exit)
					if command == "checkin" && detail(p, "kept") != tc.kept {
						t.Errorf("kept %q, want %q", detail(p, "kept"), tc.kept)
					}
					if !tc.recoverable {
						wantNothingLeft(t, s, st)
						return
					}
					if err := run(t, s, co.Path); err != nil {
						t.Errorf("run again: %v", err)
					}
				})
			}
		}
	})
}

// A directory removed by hand is a missing document, with a rebase pending too.
func TestCheckoutWhoseDirectoryIsGone(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, pending := range []bool{false, true} {
			s := b.stores(t)
			st := b.init(t, s, "scratch", "")
			commitDocs(t, s, st, map[string]string{idA + "-plan.md": lines})
			co := checkOut(t, s, "plan")
			src := filepath.Join(t.TempDir(), "x.png")
			writeFile(t, src, "x")
			if pending {
				writeFile(t, co.Path, "mine")
				commitDocs(t, s, st, map[string]string{idA + "-att-new.png": "n", idA + "-plan.md": lines + "eight\n"})
				s.rebaseStep = func() { panic(died{}) }
				func() {
					defer func() {
						if r := recover(); r != (died{}) {
							t.Errorf("recovered %v", r)
						}
					}()
					_, _ = s.Checkin(t.Context(), co.Path)
				}()
				s.rebaseStep = func() {}
			}
			if err := os.RemoveAll(filepath.Dir(co.Path)); err != nil {
				t.Fatal(err)
			}
			_, err := s.Checkin(t.Context(), co.Path)
			wantCode(t, err, "DOCUMENT_MISSING", 2)
			_, err = s.Diff(t.Context(), co.Path)
			wantCode(t, err, "DOCUMENT_MISSING", 2)
			_, err = s.Attach(t.Context(), co.Path, src, "")
			wantCode(t, err, "DOCUMENT_MISSING", 2)
			if _, err := s.Discard(t.Context(), co.Path); err != nil {
				t.Error(err)
			}
			wantNothingLeft(t, s, st)
		}
	})
}

// Several checkins of one checkout make one commit, and none undoes it.
func TestConcurrentCheckins(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		for _, policy := range []docformat.Policy{docformat.PolicyExclusive, docformat.PolicyOptimistic} {
			s := b.stores(t)
			st := b.policyStore(t, s, "scratch", policy)
			commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan"})
			co := checkOut(t, s, "plan")
			writeFile(t, co.Path, "mine")
			// The first checkin meets a second one that runs whole before its write.
			ran := false
			other := b.open(t, s.layout, s.settings, nil)
			// Checkins of one edit in one second are the same commit, which both made.
			other.now = func() time.Time { return time.Now().Add(time.Hour) }
			s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
				if !ran {
					ran = true
					checkIn(t, other, co.Path)
				}
				return call()
			}})
			_, err := s.Checkin(t.Context(), co.Path)
			want := map[docformat.Policy]string{docformat.PolicyExclusive: "FENCED", docformat.PolicyOptimistic: "NOT_FOUND"}[policy]
			if p := fault.Payload(err); p == nil || p.Code != want {
				t.Errorf("%s: second checkin = %v, want %s", policy, err, want)
			}
			if got := gittest.Run(t, hostDir(t, s, st), "rev-list", "--count", co.Base+"..main"); got != "1" {
				t.Errorf("%s: %s commits, want 1", policy, got)
			}
			wantNothingLeft(t, s, st)
		}
	})
}

// An attachment is bounded by the larger of the head's cap and its size in the
// base. The body is not, and a config that does not decode sets no bound.
func TestAttachmentReadLimit(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s := b.stores(t)
		st := b.init(t, s, "scratch", "")
		capOf := func(size string) string {
			return "size_cap: \"" + size + "\"\n" + configWith("scratch", docformat.PolicyOptimistic, "")
		}
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", "config.cue": capOf("1KiB")})
		co := checkOut(t, s, "plan")
		dir := filepath.Dir(co.Path)
		big := filepath.Join(dir, idA+"-att-big.bin")
		writeFile(t, big, strings.Repeat("x", 1025))
		for _, read := range []func() error{
			func() error { _, err := s.Checkin(t.Context(), co.Path); return err },
			func() error { _, err := s.Diff(t.Context(), co.Path); return err },
		} {
			if p := wantCode(t, read(), "TOO_LARGE", 2); detail(p, "size_cap") != "1KiB" {
				t.Errorf("details = %v", p.Details)
			}
		}
		writeFile(t, big, strings.Repeat("x", 1024))
		checkIn(t, s, co.Path)

		// The cap was raised after the checkout. A file between the two caps is kept.
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", "config.cue": capOf("1KiB")})
		co = checkOut(t, s, "plan")
		commitDocs(t, s, st, map[string]string{"config.cue": capOf("2KiB")})
		if _, err := s.Attach(t.Context(), co.Path, writeTemp(t, strings.Repeat("y", 1500)), ""); err != nil {
			t.Fatal(err)
		}
		checkIn(t, s, co.Path)

		// The cap was lowered under an attachment that is already committed.
		commitDocs(t, s, st, map[string]string{
			idA + "-plan.md": "plan", idA + "-att-kept.bin": strings.Repeat("z", 2000), "config.cue": capOf("4KiB"),
		})
		commitDocs(t, s, st, map[string]string{"config.cue": capOf("1KiB")})
		co = checkOut(t, s, "plan")
		writeFile(t, co.Path, "edited")
		checkIn(t, s, co.Path)
		co = checkOut(t, s, "plan")
		writeFile(t, filepath.Join(filepath.Dir(co.Path), idA+"-att-kept.bin"), strings.Repeat("z", 1025))
		_, err := s.Checkin(t.Context(), co.Path)
		if p := wantCode(t, err, "TOO_LARGE", 2); detail(p, "size_cap") != "1KiB" {
			t.Errorf("changed attachment: %v", p.Details)
		}
		if _, err := s.Discard(t.Context(), co.Path); err != nil {
			t.Fatal(err)
		}

		// A config that does not decode sets no cap. The checkout is left as it was.
		commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan", "config.cue": capOf("1KiB")})
		co = checkOut(t, s, "plan")
		commitDocs(t, s, st, map[string]string{"config.cue": declared + "name: \"scratch\"\nfields: {}\nodd: 1\n"})
		if d, err := s.Diff(t.Context(), co.Path); err != nil || !d.Unchanged {
			t.Fatalf("diff = %+v, %v", d, err)
		}
		if out := checkIn(t, s, co.Path); !out.Unchanged {
			t.Errorf("checkin = %+v", out)
		}
	})
}

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "file.bin")
	writeFile(t, p, content)
	return p
}

// An end that fails after the lock is released keeps only what its record still
// holds, and never reports the lock as kept.
func TestKeptAfterTheLockIsSettled(t *testing.T) {
	t.Parallel()
	ends := map[string]func(context.Context, *Stores, string) error{
		"discard": func(ctx context.Context, s *Stores, p string) error { _, err := s.Discard(ctx, p); return err },
		"checkin": func(ctx context.Context, s *Stores, p string) error { _, err := s.Checkin(ctx, p); return err },
	}
	onEachBackend(t, func(t *testing.T, b *backend) {
		for name, end := range ends {
			t.Run(name, func(t *testing.T) {
				s := b.stores(t)
				st := b.init(t, s, "scratch", "")
				commitDocs(t, s, st, map[string]string{idA + "-plan.md": "plan\n"})
				// A checkin with nothing to commit releases the lock, then ends.
				co := checkOut(t, s, "plan")
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				s.hook(hooks{transact: func(_ githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
					id, usage, err := call()
					cancel(fault.CodeUpstreamError.New("cut off after the release", "run the command again"))
					return id, usage, err
				}})
				p := wantCode(t, end(ctx, s, co.Path), "UPSTREAM_ERROR", 75)
				s.unhook()
				if got := detail(p, "kept"); got != "checkout" {
					t.Errorf("kept = %q, want only the checkout", got)
				}
				if left := locksOf(t, s, st); len(left) > 0 {
					t.Errorf("locks = %v, want the lock released", left)
				}
				if err := end(t.Context(), s, co.Path); err != nil {
					t.Fatalf("%s again: %v", name, err)
				}
				wantNothingLeft(t, s, st)
			})
		}
	})
}
