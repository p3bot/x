package docstore

import (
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
