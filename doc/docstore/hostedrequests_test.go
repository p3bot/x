package docstore

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

// A write reads the repository once for each head it builds on, and its tree is
// one request, however deep its paths are.
func TestHostedWriteRequests(t *testing.T) {
	t.Parallel()
	create := func(address string) func(*Stores) error {
		return func(s *Stores) error {
			_, err := s.CreateWithBody(t.Context(), address, []byte("body\n"))
			return err
		}
	}
	for name, tc := range map[string]struct {
		write func(*Stores) error
		// reads is the reads of the repository.
		reads int
	}{
		"create":      {create("team:notes/new"), 3},
		"create deep": {create("team:a/b/c/d/e/new"), 3},
		"meta set": {func(s *Stores) error {
			_, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted")
			return err
		}, 3},
		"move": {func(s *Stores) error {
			_, err := s.Move(t.Context(), Input{Text: idA}, "team:a/b/c/plan", nil)
			return err
		}, 2},
		"delete": {func(s *Stores) error {
			_, err := s.Delete(t.Context(), Input{Text: idA})
			return err
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
			fake := b.host.repo(st.Repo.Owner)
			before := len(fake.Requests())
			if err := tc.write(s); err != nil {
				t.Fatal(err)
			}
			reads, trees := 0, 0
			for _, r := range fake.Requests()[before:] {
				switch r {
				case "GET " + fake.RepoPath():
					reads++
				case "POST " + fake.RepoPath("git", "trees"):
					trees++
				}
			}
			if reads != tc.reads || trees != 1 {
				t.Errorf("%d reads of the repository and %d tree requests, want %d and 1:\n%q", reads, trees, tc.reads, fake.Requests()[before:])
			}
		})
	}
}

func TestHostedRateLimitWaitIsReported(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	fake := b.host.repo(st.Repo.Owner)
	var waits []githost.RateLimitWait
	var before int
	s.onWait = func(w githost.RateLimitWait) { waits, before = append(waits, w), len(fake.Requests()) }
	fake.ReplyNext("POST "+fake.RepoPath("git", "trees"), gittest.Reply{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1"}}})
	if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "status", "accepted"); err != nil {
		t.Fatal(err)
	}
	if want := []githost.RateLimitWait{{Op: "transaction", Duration: time.Second}}; !slices.Equal(waits, want) {
		t.Errorf("waits = %+v, want %+v", waits, want)
	}
	if after := fake.Requests()[before:]; len(after) == 0 || after[0] != "POST "+fake.RepoPath("git", "trees") {
		t.Errorf("requests after the report = %q, want the tree sent again", after)
	}
}

// dueRequests returns the requests that read makes to the host of each store, by
// store name, once a sync of each is due. With moved, each host also has a commit
// that the clones lack.
func dueRequests(t *testing.T, b *backend, clock *testClock, moved bool, read func(), stores ...Store) map[string][]string {
	t.Helper()
	before := map[string]int{}
	clock.add(DefaultSyncTTL)
	for _, st := range stores {
		if moved {
			hostCommit(t, b, st, map[string]string{"bin/moved.txt": clock.now().String()})
		}
		before[st.Name] = len(b.host.repo(st.Repo.Owner).Requests())
	}
	read()
	out := map[string][]string{}
	for _, st := range stores {
		out[st.Name] = b.host.repo(st.Repo.Owner).Requests()[before[st.Name]:]
		if len(out[st.Name]) == 0 {
			t.Errorf("store %s was not synced", st.Name)
		}
	}
	return out
}

// wantNoMoreRequests asserts that got has no more requests to any host than limit.
func wantNoMoreRequests(t *testing.T, what string, got, limit map[string][]string) {
	t.Helper()
	for name := range limit {
		if len(got[name]) > len(limit[name]) {
			t.Errorf("%s: requests to the host of %s = %q, want no more than %q", what, name, got[name], limit[name])
		}
	}
}

func TestWrongKindReadMakesNoMoreRequests(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s, _, docs, tools := b.twoKinds(t)
	clock := &testClock{t: syncedAt}
	s.now = clock.now
	listAll(t, s)
	// Only a search of every kind has indexed the store tools before the reads.
	_, err := get(t, s, idC)
	wantWrongKind(t, "first read", err, idC)
	for _, moved := range []bool{false, true} {
		own := dueRequests(t, b, clock, moved, func() {
			if _, err := get(t, s, idA); err != nil {
				t.Error(err)
			}
		}, docs, tools)
		other := dueRequests(t, b, clock, moved, func() {
			_, err := get(t, s, idC)
			wantWrongKind(t, "read", err, idC)
		}, docs, tools)
		wantNoMoreRequests(t, fmt.Sprintf("read of another kind, hosts moved %v", moved), other, own)
	}
}

func TestRelationsMakeNoMoreRequests(t *testing.T) {
	t.Parallel()
	b := newHostedBackend(t)
	s, _, docs, tools := b.twoKinds(t)
	clock := &testClock{t: syncedAt}
	s.now = clock.now
	// requests reads the metadata of one document, whose row is brought into the
	// clone first, and wants links to the document idC of the other store.
	requests := func(moved bool, row string, links int) map[string][]string {
		t.Helper()
		setRow(t, s, docs, row)
		metaGet(t, s, idA)
		return dueRequests(t, b, clock, moved, func() {
			m := metaGet(t, s, idA)
			got := metaField(m, "related").Links
			if m.LinksErr != nil || len(got) != links {
				t.Fatalf("links = %+v, %v, want %d", got, m.LinksErr, links)
			}
			for _, l := range got {
				if l.ID != idC || l.Address.Store() != tools.Name || l.Kind != "script" {
					t.Errorf("link = %+v", l)
				}
			}
		}, docs, tools)
	}
	for _, moved := range []bool{false, true} {
		without := requests(moved, "order: \"a0\"\n", 0)
		with := requests(moved, "order: \"a0\"\nrelated: [\""+idC+"\"]\n", 1)
		wantNoMoreRequests(t, fmt.Sprintf("metadata with relations, hosts moved %v", moved), with, without)
	}
}
