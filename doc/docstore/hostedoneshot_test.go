package docstore

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// A write inside the TTL plans on the host's head, not the clone's, so another
// machine's commit costs it no second attempt.
func TestHostedOneShotLandsOnTheFirstAttempt(t *testing.T) {
	t.Parallel()
	for name, op := range map[string]func(*Stores) (Written, error){
		"meta set": func(s *Stores) (Written, error) {
			return s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
		},
		"move": func(s *Stores) (Written, error) {
			out, err := s.Move(t.Context(), Input{Text: idA}, "team:archive/plan", nil)
			return out.Written, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
			hostCommit(t, b, st, map[string]string{"notes/" + idB + "-other.md": "other, later\n"})
			out := write(t, s, st, WriteCommitted, func() (Written, error) { return op(s) })
			if out.Cost.BranchAttempts != 1 || out.Commit != headOf(t, s, st) {
				t.Errorf("write = %+v", out)
			}
			if got := committed(t, s, st, "notes/"+idB+"-other.md"); got != "other, later" {
				t.Errorf("other = %q", got)
			}
		})
	}
}

// A delete refused for another machine's edit brings that edit into the clone,
// so a read shows it, and the delete run again lands.
func TestHostedDeleteOfADocumentEditedElsewhere(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	hostCommit(t, b, st, map[string]string{planFile: "theirs\n"})
	_, err := s.Delete(t.Context(), Input{Text: "team:notes/plan"})
	if p := wantCode(t, err, "CONFLICT", 5); !strings.Contains(p.Fix, "kb get "+idA) {
		t.Errorf("fix = %q", p.Fix)
	}
	if got := body(t, s, "team:notes/plan"); got != "theirs\n" {
		t.Errorf("body = %q", got)
	}
	out, err := s.Delete(t.Context(), Input{Text: "team:notes/plan"})
	if err != nil || out.Commit != tipOf(t, s, st) || committed(t, s, st, planFile) != gone {
		t.Errorf("delete = %+v, %v", out, err)
	}
	wantNothingLeft(t, s, st)
}

// A move takes an attachment by its blob, which the clone need not hold.
func TestHostedMoveLeavesAnAttachmentItLacks(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	big := strings.Repeat("big attachment\n", 1<<16)
	hostCommit(t, b, st, map[string]string{"notes/" + idA + "-att-big.txt": big})
	blob := b.blobs(t, s, st, "notes/"+idA+"-att-big.txt")[0]
	fetches := recordFetches(s, nil)
	out, err := s.Move(t.Context(), Input{Text: idA}, "team:archive/plan", nil)
	if err != nil || out.Commit != tipOf(t, s, st) {
		t.Fatalf("move = %+v, %v", out, err)
	}
	fetches.want(t, "the move")
	// The row the move rewrites is the one blob it makes.
	if n := b.host.blobUploads.Load(); n != 1 {
		t.Errorf("the move uploaded %d blobs, want the row alone", n)
	}
	if got := committed(t, s, st, "archive/"+idA+"-att-big.txt"); got != strings.TrimSuffix(big, "\n") {
		t.Errorf("the moved attachment holds %d bytes", len(got))
	}
	lacked, err := s.repo(st).lacking(t.Context(), []treeFile{{path: "archive/" + idA + "-att-big.txt", blob: blob}})
	if err != nil || len(lacked) != 1 {
		t.Errorf("the clone lacks %v, %v; want the attachment", lacked, err)
	}
}

// The policy is the host's, so one made exclusive there takes a lock though the
// clone, inside its TTL, still has the old one.
func TestHostedOneShotTakesALockTheHostsPolicyAsksFor(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: configWith("team", docformat.PolicyExclusive, testFields)})
	locked := -1
	s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		if movesBranch(tx) {
			locked = len(locksOf(t, s, st))
		}
		return call()
	}})
	out := write(t, s, st, WriteCommitted, s.set(t, idA, "status", "accepted"))
	if locked != 1 || out.Cost.BranchAttempts != 1 {
		t.Errorf("%d locks during the write, cost %+v", locked, out.Cost)
	}
	wantNothingLeft(t, s, st)
}

// An order change fetches the rows it places the document among in one batch
// for each head it plans on: the first, and the one another writer moved the
// branch to before its write landed.
func TestHostedOrderFetchesOnceAHead(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	// docs commits n documents with rows on the host from the alphabet's index
	// from, and returns the paths of their rows.
	docs := func(from, n int) []string {
		files := map[string]string{}
		var rows []string
		for i := from; i < from+n; i++ {
			id := "dddddddd" + docaddress.IDAlphabet[i:i+1] + "2"
			files[fmt.Sprintf("notes/%s-doc%d.md", id, i)] = fmt.Sprintf("doc %d\n", i)
			files[rowPath(t, id)] = fmt.Sprintf("order: \"b%d\"\n", i+10)
			rows = append(rows, rowPath(t, id))
		}
		hostCommit(t, b, st, files)
		return rows
	}
	first := docs(0, 15)
	firstBlobs := b.blobs(t, s, st, first...)
	var mu sync.Mutex
	var batches [][]string
	var second []string
	landed, moved := false, false
	s.hook(hooks{
		fetch: func(ids []string, call func() error) error {
			mu.Lock()
			if !landed {
				batches = append(batches, slices.Sorted(slices.Values(ids)))
			}
			mu.Unlock()
			return call()
		},
		transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			if !movesBranch(tx) {
				return call()
			}
			if !moved {
				moved = true
				second = docs(15, 5)
			}
			written, usage, err := call()
			mu.Lock()
			landed = landed || err == nil
			mu.Unlock()
			return written, usage, err
		},
	})
	out := write(t, s, st, WriteCommitted, func() (Written, error) {
		return s.Order(t.Context(), Input{Text: idA}, Place{Rank: RankLast})
	})
	want := [][]string{firstBlobs, b.blobs(t, s, st, second...)}
	if out.Cost.BranchAttempts != 2 || !slices.EqualFunc(batches, want, slices.Equal[[]string]) {
		t.Errorf("the order fetched %v over %d attempts, want one batch of new rows at each of two heads", batches, out.Cost.BranchAttempts)
	}
	if key := field(t, s, st, idA, "order"); key <= "b29" {
		t.Errorf("order = %q, want a key after b29", key)
	}
}

func TestHostedOneShotWithTheHostDown(t *testing.T) {
	t.Parallel()
	doc := Input{Text: idA}
	for name, op := range map[string]func(*Stores) error{
		"meta set": func(s *Stores) error { _, err := s.MetaSet(t.Context(), doc, "status", "accepted"); return err },
		"order":    func(s *Stores) error { _, err := s.Order(t.Context(), doc, Place{Rank: RankLast}); return err },
		"alias":    func(s *Stores) error { _, err := s.AddAliases(t.Context(), doc, "old-9"); return err },
		"move":     func(s *Stores) error { _, err := s.Move(t.Context(), doc, "team:archive/plan", nil); return err },
		"delete":   func(s *Stores) error { _, err := s.Delete(t.Context(), doc); return err },
	} {
		t.Run(name+" inside the TTL", func(t *testing.T) {
			b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
			tip := tipOf(t, s, st)
			b.down(true)
			wantCode(t, op(s), "UPSTREAM_ERROR", 75)
			b.down(false)
			if tipOf(t, s, st) != tip {
				t.Error("the host's branch moved")
			}
			wantNothingLeft(t, s, st)
		})
	}
	t.Run("past the TTL", func(t *testing.T) {
		b, s, st, clock := hostedTeam(t, docformat.PolicyExclusive, nil)
		clock.add(DefaultSyncTTL + time.Minute)
		b.down(true)
		asked := 0
		s.hook(hooks{repoInfo: func() error { asked++; return nil }})
		_, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
		wantCode(t, err, "UPSTREAM_ERROR", 75)
		if asked != 1 {
			t.Errorf("the host was asked for its head %d times, want 1", asked)
		}
		wantNotice(t, noticesOf(t, err), st, syncedAt, "")
		b.down(false)
		wantNothingLeft(t, s, st)
	})
}

// A write that landed stands when the host goes down before the index follows.
func TestHostedOneShotThatLandsAsTheHostGoesDown(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	// The index after the write lacks this, which the host is then down for.
	hostCommit(t, b, st, map[string]string{"notes/" + idB + "-other.md": "other, later\n"})
	s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		written, usage, err := call()
		if err == nil && movesBranch(tx) {
			b.down(true)
		}
		return written, usage, err
	}})
	out, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
	if err != nil || out.Outcome != WriteCommitted || out.Commit == "" {
		t.Errorf("write = %+v, %v", out, err)
	}
	b.down(false)
	if got := tipOf(t, s, st); got != out.Commit {
		t.Errorf("host at %s, want %s", got, out.Commit)
	}
}

// A write whose outcome githost could not tell is this machine's own, so the
// read its fix asks for syncs, though inside the TTL, and shows it.
func TestHostedOneShotWhoseOutcomeIsUnknown(t *testing.T) {
	t.Parallel()
	_, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	dropReply(s, true)
	_, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
	if p := wantCode(t, err, "UPSTREAM_ERROR", 75); !strings.Contains(p.Fix, "kb meta get team:notes/plan") {
		t.Errorf("fix = %q", p.Fix)
	}
	s.unhook()
	if headOf(t, s, st) == tipOf(t, s, st) {
		t.Error("the clone has the write, so the read below proves nothing")
	}
	if m := metaGet(t, s, idA); m.Document.Row["status"].String() != `"accepted"` {
		t.Errorf("status = %v", m.Document.Row["status"])
	}
}

// A write the host refuses is not tried again, and frees the command lock it
// took.
func TestHostedOneShotRefusedByABranchRule(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	b.host.repo(st.Repo.Owner).SetClassicRule("main", gittest.ClassicRule{Locked: true, EnforceAdmins: true})
	tip := tipOf(t, s, st)
	out, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
	p := wantCode(t, err, "UPSTREAM_REJECTED", 1)
	if !strings.Contains(p.Message, "protected") || !strings.Contains(p.Fix, "branch rule") || out.Cost.BranchAttempts != 1 {
		t.Errorf("payload = %+v, cost %+v", p, out.Cost)
	}
	if tipOf(t, s, st) != tip {
		t.Error("the host's branch moved")
	}
	wantNothingLeft(t, s, st)
}

// A write to a local store carries the notice of a hosted store that a lookup
// read without reaching its host.
func TestOneShotCarriesTheNoticesOfItsLookups(t *testing.T) {
	t.Parallel()
	local, st := metaStore(t, docformat.PolicyOptimistic)
	b := newHostedBackend(t)
	s := b.open(t, local.layout, local.settings, nil)
	clock := &testClock{t: syncedAt}
	s.now = clock.now
	team := b.init(t, s, "team", "")
	b.commit(t, s, team, map[string]string{idC + "-far.md": "far\n", rowPath(t, idC): "order: \"a0\"\n"})
	listAll(t, s)
	clock.add(DefaultSyncTTL + time.Minute)
	b.down(true)
	out := write(t, s, st, WriteCommitted, func() (Written, error) {
		return s.MetaAdd(t.Context(), Input{Text: idA}, "related", "team:far")
	})
	wantNotice(t, out.Notices, team, syncedAt, "")
	if got := fields(t, s, st, idA)["related"]; got != `["`+idC+`"]` {
		t.Errorf("related = %s", got)
	}
	_, err := s.MetaAdd(t.Context(), Input{Text: idA}, "related", "team:none")
	wantCode(t, err, "NOT_FOUND", 3)
	wantNotice(t, noticesOf(t, err), team, syncedAt, "")
}

// Each one-shot write reads the host's head to prepare, and again at each
// attempt; only a lock adds one, read after it is taken.
func TestHostedOneShotHeadReads(t *testing.T) {
	t.Parallel()
	for policy, want := range map[docformat.Policy]int{docformat.PolicyOptimistic: 2, docformat.PolicyExclusive: 3} {
		t.Run(string(policy), func(t *testing.T) {
			_, s, st, _ := hostedTeam(t, policy, nil)
			asked := 0
			s.hook(hooks{repoInfo: func() error { asked++; return nil }})
			out := write(t, s, st, WriteCommitted, s.set(t, idA, "status", "accepted"))
			if asked != want || out.Cost.BranchAttempts != 1 {
				t.Errorf("the host was asked for its head %d times over %d attempts, want %d over 1", asked, out.Cost.BranchAttempts, want)
			}
			wantNothingLeft(t, s, st)
		})
	}
}

// A write that is refused, or has nothing to change, needs no commit identity:
// only a commit or a lock reads it.
func TestOneShotNeedsAnIdentityOnlyToWrite(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.metaStore(t, docformat.PolicyExclusive)
		s.settings.Identity = gitcli.Identity{}
		write(t, s, st, WriteUnchanged, s.set(t, idA, "status", "draft"))
		_, err := s.Move(t.Context(), Input{Text: idA}, "scratch:notes/other", nil)
		wantCode(t, err, "NAME_TAKEN", 5)
		_, err = s.MetaSet(t.Context(), Input{Text: idB}, "status", "accepted")
		wantCode(t, err, "CONFIG_INVALID", 78)
		wantNothingLeft(t, s, st)
	})
}

// A write that lands and cannot then update the clone is still reported whole.
func TestHostedWriteThatItsCloneCannotFollow(t *testing.T) {
	t.Parallel()
	broken := func(t *testing.T) (*Stores, Store, func()) {
		_, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
		restore := func() {}
		s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			id, usage, err := call()
			if movesBranch(tx) {
				restore = hide(t, s, st)
			}
			return id, usage, err
		}})
		return s, st, func() { restore() }
	}
	t.Run("move", func(t *testing.T) {
		s, st, restore := broken(t)
		out, err := s.Move(t.Context(), Input{Text: idA}, "team:archive/plan", nil)
		restore()
		if err == nil || !strings.Contains(err.Error(), "not cleanly") || out.Outcome != WriteCommitted || out.Commit != tipOf(t, s, st) ||
			out.Address.String() != "team:archive/plan" || out.From.Address.String() != "team:notes/plan" {
			t.Errorf("move = %+v, %v", out, err)
		}
	})
	t.Run("delete", func(t *testing.T) {
		s, st, restore := broken(t)
		out, err := s.Delete(t.Context(), Input{Text: idA})
		restore()
		if err == nil || !strings.Contains(err.Error(), "not cleanly") || out.Outcome != WriteCommitted || out.Commit != tipOf(t, s, st) {
			t.Errorf("delete = %+v, %v", out, err)
		}
		wantUnread(t, out.BackLinksErr, "team")
	})
}
