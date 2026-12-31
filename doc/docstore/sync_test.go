package docstore

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/git/gitlock"
	"github.com/p3bot/x/internal/gittest"
)

// testClock is a clock that a test moves.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var syncedAt = time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

// syncedStore is a hosted store of files, registered at syncedAt by the
// clock it returns, with its clone and its index at the host's head.
func syncedStore(t *testing.T, files map[string]string) (*backend, *Stores, Store, *testClock) {
	t.Helper()
	b := newHostedBackend(t)
	s := b.stores(t)
	s.settings.Vocabulary = kbVocabulary
	clock := &testClock{t: syncedAt}
	s.now = clock.now
	st := b.init(t, s, "team", "")
	b.commit(t, s, st, files)
	listAll(t, s)
	return b, s, st, clock
}

// hostCommit commits files, by path from .docstore/, on the host alone.
func hostCommit(t *testing.T, b *backend, st Store, files map[string]string) string {
	t.Helper()
	full := map[string]string{}
	for p, content := range files {
		full[docformat.StoreDir+"/"+p] = content
	}
	return commitTo(t, b.host.repo(st.Repo.Owner).Dir(), full)
}

// fetchCommit brings a commit of the host into the clone, and moves no branch.
func fetchCommit(t *testing.T, s *Stores, st Store, id string) {
	t.Helper()
	host, err := s.gitHubRepo(t.Context(), nil, st.Repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.FetchCommits(t.Context(), s.layout.repoDir(st.Key), []string{id}); err != nil {
		t.Fatal(err)
	}
}

func lastSync(t *testing.T, s *Stores, st Store) syncRecord {
	t.Helper()
	rec, err := s.readSync(st.Key)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// noticesOf returns the notices that a read's error carries.
func noticesOf(t *testing.T, err error) []Notice {
	t.Helper()
	v, _, ok := fault.Result(err)
	if !ok {
		return nil
	}
	switch r := v.(type) {
	case Content:
		return r.Notices
	case Resolution:
		return r.Notices
	case Metadata:
		return r.Notices
	case AttachmentCopy:
		return r.Notices
	case ConfigFile:
		return r.Notices
	case StoreDetails:
		return r.Notices
	case Page[Entry]:
		return r.Notices
	case Page[Document]:
		return r.Notices
	case Checkout:
		return r.Notices
	case LockState:
		return r.Notices
	case ReleasedLock:
		return r.Notices
	case LockList:
		return r.Notices
	case Written:
		return r.Notices
	case Moved:
		return r.Notices
	case Deleted:
		return r.Notices
	}
	t.Fatalf("the error carries %T", v)
	return nil
}

// wantNotice asserts one notice, of st, synced last at synced, that lacks the own
// write lacks or none for "".
func wantNotice(t *testing.T, notices []Notice, st Store, synced time.Time, lacks string) Notice {
	t.Helper()
	if len(notices) != 1 {
		t.Fatalf("notices = %+v, want one of store %s", notices, st.AddressName)
	}
	n := notices[0]
	if n.Store.Key != st.Key || !n.LastSync.Equal(synced) || n.Cause == nil {
		t.Errorf("notice = %+v, want one of store %s synced at %v with a cause", n, st.AddressName, synced)
	}
	switch {
	case lacks == "" && n.Lacks != nil:
		t.Errorf("notice lacks %+v, want no own write", n.Lacks)
	case lacks != "" && (n.Lacks == nil || n.Lacks.Commit != lacks):
		t.Errorf("notice lacks %+v, want own write %s", n.Lacks, lacks)
	}
	return n
}

func get(t *testing.T, s *Stores, input string) (Content, error) {
	t.Helper()
	return s.Get(t.Context(), Input{Text: input})
}

func syncAll(t *testing.T, s *Stores, stores ...string) []SyncOutcome {
	t.Helper()
	outcomes, err := s.Sync(t.Context(), stores...)
	if err != nil {
		t.Fatal(err)
	}
	return outcomes
}

func TestReadSyncsAfterTheTTL(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	hostCommit(t, b, st, map[string]string{idB + "-new.md": "new\n"})
	clock.add(DefaultSyncTTL - time.Second)
	_, err := get(t, s, "team:new")
	wantCode(t, err, "NOT_FOUND", 3)
	if n := noticesOf(t, err); n != nil {
		t.Errorf("a read inside the TTL has notices %+v", n)
	}
	clock.add(time.Second)
	if got := body(t, s, "team:new"); got != "new\n" {
		t.Errorf("body after the TTL = %q", got)
	}
	if rec := lastSync(t, s, st); !rec.Synced.Equal(clock.now()) {
		t.Errorf("last sync = %v, want %v", rec.Synced, clock.now())
	}

	hostCommit(t, b, st, map[string]string{idC + "-later.md": "later\n"})
	if _, err := get(t, s, "team:later"); !hasCode(err, fault.CodeNotFound) {
		t.Fatalf("Get inside the TTL = %v, want NOT_FOUND", err)
	}
	outcomes := syncAll(t, s, "team")
	if len(outcomes) != 1 || outcomes[0].Err != nil || !outcomes[0].LastSync.Equal(clock.now()) {
		t.Errorf("Sync = %+v", outcomes)
	}
	if got := body(t, s, "team:later"); got != "later\n" {
		t.Errorf("body after a sync = %q", got)
	}
}

func TestZeroTTLSyncsBeforeEveryRead(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	zero := time.Duration(0)
	s.settings.Stores = map[string]StoreSettings{"team": {SyncTTL: &zero}}
	hostCommit(t, b, st, map[string]string{planFile: "changed\n"})
	if got := body(t, s, "team:notes/plan"); got != "changed\n" {
		t.Errorf("body = %q", got)
	}
}

func TestRequestedSyncServesTheHostDown(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, planWithAttachments(t))
	hostCommit(t, b, st, map[string]string{planFile: "changed\n", rowPath(t, idA): "order: \"a9\"\n"})
	if out := syncAll(t, s); len(out) != 1 || out[0].Err != nil {
		t.Fatalf("Sync = %+v", out)
	}
	b.host.down.Store(true)
	clock.add(DefaultSyncTTL)
	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "changed\n" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	wantNotice(t, got.Notices, st, syncedAt, "")
	if m := metaGet(t, s, idA); metaField(m, "order").Value.String() != `"a9"` {
		t.Errorf("order = %v", metaField(m, "order").Value)
	}
}

func TestSyncOfLocalAndHostedStores(t *testing.T) {
	t.Parallel()
	b, s, team, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	crew := b.init(t, s, "crew", "")
	local := initStore(t, s, "scratch", "")
	hostCommit(t, b, team, map[string]string{planFile: "team\n"})
	hostCommit(t, b, crew, map[string]string{idB + "-crew.md": "crew\n"})
	lost := b.blobs(t, s, team, planFile)
	s.hook(hooks{fetch: func(ids []string, call func() error) error {
		if slices.Contains(ids, lost[0]) {
			return errors.New("unreachable")
		}
		return call()
	}})
	clock.add(time.Minute)
	outcomes := syncAll(t, s)
	byName := map[string]SyncOutcome{}
	for _, out := range outcomes {
		byName[out.Store.Name] = out
	}
	if len(outcomes) != 3 || byName["crew"].Err != nil || !byName["crew"].LastSync.Equal(clock.now()) ||
		byName["scratch"].Err != nil || !byName["scratch"].LastSync.IsZero() || byName["scratch"].Store != local {
		t.Errorf("outcomes = %+v", outcomes)
	}
	// The branch moved before the fetch failed, and stays moved.
	if out := byName["team"]; out.Err == nil || !strings.Contains(out.Err.Error(), "unreachable") || !out.LastSync.Equal(clock.now()) {
		t.Errorf("team = %+v, want its fetch's error and the new sync time", out)
	}
	if head := headOf(t, s, team); head != gittest.Run(t, b.repoDir(s, team), "rev-parse", "main") {
		t.Errorf("team's clone is at %s, want the host's head", head)
	}
	s.unhook()
	b.host.down.Store(true)
	if got := body(t, s, "crew:crew"); got != "crew\n" {
		t.Errorf("crew body = %q", got)
	}
}

// A clone that git cannot write fails its own store's sync, not its host's: the
// other store on that host still syncs in the same read, after it.
func TestReadOfACloneThatCannotTakeAFetch(t *testing.T) {
	t.Parallel()
	b, s, team, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	crew := b.init(t, s, "crew", "")
	listAll(t, s)
	hostCommit(t, b, crew, map[string]string{idB + "-crew.md": "crew\n"})
	hostCommit(t, b, team, map[string]string{idC + "-fresh.md": "fresh\n"})
	clone := s.layout.repoDir(crew.Key)
	chmod(t, filepath.Join(clone, "objects", "pack"), 0o555)
	clock.add(DefaultSyncTTL)
	page, err := s.Search(t.Context(), SearchRequest{Terms: "fresh"})
	if err != nil || len(page.Items) != 1 || page.Items[0].Store != team {
		t.Fatalf("Search = %+v, %v; want team's new document", page, err)
	}
	if rec := lastSync(t, s, team); !rec.Synced.Equal(clock.now()) {
		t.Errorf("team last synced at %v, want %v", rec.Synced, clock.now())
	}
	n := wantNotice(t, page.Notices, crew, syncedAt, "")
	p := wantCode(t, n.Cause, "CLONE_UNWRITABLE", 78)
	wantHolds(t, "fix", p.Fix, clone, "free space")
	if n.Commit != headOf(t, s, crew) {
		t.Errorf("notice = %+v, want crew served at its clone's head", n)
	}
}

// A clone that cannot take the content of the head it synced to serves the
// commit its index was built at, and leaves the host asked for its other store.
func TestReadOfACloneThatCannotTakeTheHeadsContent(t *testing.T) {
	t.Parallel()
	b, s, team, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	crew := b.init(t, s, "crew", "")
	b.commit(t, s, crew, map[string]string{idB + "-crew.md": "crew\n"})
	listAll(t, s)
	indexed := headOf(t, s, crew)
	hostCommit(t, b, crew, map[string]string{idB + "-crew.md": "changed\n"})
	hostCommit(t, b, team, map[string]string{idC + "-fresh.md": "fresh\n"})
	lost := b.blobs(t, s, crew, idB+"-crew.md")
	s.hook(hooks{fetch: func(ids []string, call func() error) error {
		if slices.Contains(ids, lost[0]) {
			return githost.CodeCloneUnwritable.New("git could not write the repository on this machine: No space left on device", "")
		}
		return call()
	}})
	clock.add(DefaultSyncTTL)
	page, err := s.Search(t.Context(), SearchRequest{Terms: "fresh"})
	if err != nil || len(page.Items) != 1 || page.Items[0].Store != team {
		t.Fatalf("Search = %+v, %v; want team's new document", page, err)
	}
	if rec := lastSync(t, s, team); !rec.Synced.Equal(clock.now()) {
		t.Errorf("team last synced at %v, want %v", rec.Synced, clock.now())
	}
	if len(page.Notices) != 1 {
		t.Fatalf("notices = %+v, want one of crew", page.Notices)
	}
	n := page.Notices[0]
	p := wantCode(t, n.Cause, "CLONE_UNWRITABLE", 78)
	wantHolds(t, "fix", p.Fix, s.layout.repoDir(crew.Key), "free space")
	if n.Store.Key != crew.Key || n.Commit != indexed {
		t.Errorf("notice = %+v, want crew served at %s, where its index was built", n, indexed)
	}
}

func TestGetWithTheHostDownServesTheClone(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	b.host.down.Store(true)
	clock.add(DefaultSyncTTL)
	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "plan\n" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	n := wantNotice(t, got.Notices, st, syncedAt, "")
	if n.Commit != headOf(t, s, st) || !hasCode(n.Cause, fault.CodeUpstreamError) {
		t.Errorf("notice = %+v", n)
	}
	for name, read := range map[string]func() ([]Notice, error){
		"list": func() ([]Notice, error) {
			p, err := s.List(t.Context(), ListRequest{Dir: "team:"})
			return p.Notices, err
		},
		"search": func() ([]Notice, error) {
			p, err := s.Search(t.Context(), SearchRequest{Terms: "plan"})
			return p.Notices, err
		},
		"resolve": func() ([]Notice, error) {
			r, err := s.Resolve(t.Context(), Input{Text: idA}, AcceptFind)
			return r.Notices, err
		},
		"prefix": func() ([]Notice, error) {
			r, err := s.ResolveIDPrefix(t.Context(), "team:notes", idA[:4])
			return r.Notices, err
		},
		"config":  func() ([]Notice, error) { c, err := s.ReadConfig(t.Context(), "team"); return c.Notices, err },
		"details": func() ([]Notice, error) { d, err := s.Details(t.Context(), "team"); return d.Notices, err },
		"meta":    func() ([]Notice, error) { m, err := s.MetaGet(t.Context(), Input{Text: idA}); return m.Notices, err },
	} {
		notices, err := read()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		wantNotice(t, notices, st, syncedAt, "")
	}
	statuses, err := s.ListStores(t.Context())
	if err != nil || len(statuses) != 1 || !statuses[0].LastSync.Equal(syncedAt) {
		t.Errorf("ListStores = %+v, %v", statuses, err)
	}
	if d, err := s.Details(t.Context(), "team"); err != nil || !d.LastSync.Equal(syncedAt) {
		t.Errorf("Details = %+v, %v", d, err)
	}
}

func TestConfigReadsFallBackWithTheHostDown(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	indexed := headOf(t, s, st)
	// The clone's head then has a config.cue whose blob it lacks.
	b.commit(t, s, st, map[string]string{docformat.ConfigFile: configWith("team", docformat.PolicyReadonly, "")})
	b.host.down.Store(true)
	file, err := s.ReadConfig(t.Context(), "team")
	if err != nil || string(file.Source) != teamConfigOf(t, b, st, indexed) || file.Commit != indexed {
		t.Errorf("ReadConfig = %+v, %v; want the config at %s", file, err, indexed)
	}
	wantNotice(t, file.Notices, st, syncedAt, "")
	d, err := s.Details(t.Context(), "team")
	if err != nil || d.Commit != indexed || d.Config == nil || d.Config.DefaultPolicy != docformat.PolicyExclusive {
		t.Errorf("Details = %+v, %v", d, err)
	}
	wantNotice(t, d.Notices, st, syncedAt, "")
}

// teamConfigOf returns config.cue as the host holds it at commit.
func teamConfigOf(t *testing.T, b *backend, st Store, commit string) string {
	t.Helper()
	return gittest.Run(t, b.host.repo(st.Repo.Owner).Dir(), "show", commit+":"+configPath) + "\n"
}

func TestSyncToABranchWithNoCommit(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	gittest.Run(t, b.repoDir(s, st), "update-ref", "-d", "refs/heads/main")
	out := syncAll(t, s)
	p := wantCode(t, out[0].Err, "NOT_FOUND", 3)
	wantHolds(t, "message", p.Message, "default branch main", "no commit")
	zero := time.Duration(0)
	s.settings.SyncTTL = &zero
	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "plan\n" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	wantNotice(t, got.Notices, st, syncedAt, "")
}

func TestGetThatMustSyncWithTheHostDown(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	hostCommit(t, b, st, map[string]string{idB + "-new.md": "new\n"})
	b.host.down.Store(true)
	clock.add(DefaultSyncTTL)
	_, err := get(t, s, "team:new")
	wantCode(t, err, "NOT_FOUND", 3)
	wantNotice(t, noticesOf(t, err), st, syncedAt, "")
}

func TestNotFoundInsideTheTTLHasNoNotice(t *testing.T) {
	t.Parallel()
	b, s, _, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	b.host.down.Store(true)
	_, err := get(t, s, "team:new")
	wantCode(t, err, "NOT_FOUND", 3)
	if _, _, ok := fault.Result(err); ok {
		t.Errorf("error %v carries a result", err)
	}
}

func TestIndexBehindTheCloneWithTheHostDown(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	b.commit(t, s, st, map[string]string{idB + "-new.md": "new\n"})
	b.host.down.Store(true)
	_, err := get(t, s, "team:new")
	wantCode(t, err, "NOT_FOUND", 3)
	n := wantNotice(t, noticesOf(t, err), st, syncedAt, "")
	if n.Commit == headOf(t, s, st) {
		t.Errorf("notice = %+v, want the commit the index was built at", n)
	}
	if got := body(t, s, idA); got != "plan\n" {
		t.Errorf("body = %q", got)
	}
}

func TestHostDownBetweenTheCommitAndTheBlobs(t *testing.T) {
	t.Parallel()
	config := configWith("team", docformat.PolicyExclusive, testFields)
	files := planWithAttachments(t)
	files[docformat.ConfigFile] = config
	b, s, st, clock := syncedStore(t, files)
	metaGet(t, s, idA)
	hostCommit(t, b, st, map[string]string{planFile: "changed\n", rowPath(t, idA): "order: \"a9\"\n"})
	s.hook(hooks{fetch: func([]string, func() error) error {
		b.host.down.Store(true)
		return errors.New("unreachable")
	}})
	clock.add(DefaultSyncTTL)
	if out := syncAll(t, s); out[0].Err == nil {
		t.Fatalf("Sync = %+v, want the blob fetch's error", out)
	}
	s.unhook()
	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "plan\n" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	wantNotice(t, got.Notices, st, clock.now(), "")
	m, err := s.MetaGet(t.Context(), Input{Text: idA})
	if err != nil || metaField(m, "order").Value.String() != `"a0"` || m.ConfigErr != nil || len(m.Attachments) != 4 {
		t.Errorf("MetaGet = %+v, %v", m, err)
	}
	if d, err := s.Details(t.Context(), "team"); err != nil || d.Config == nil || d.Config.DefaultPolicy != docformat.PolicyExclusive {
		t.Errorf("Details = %+v, %v", d, err)
	}
}

func TestMetaGetWithAnAttachmentThatCannotBeFetched(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, planWithAttachments(t))
	b.host.down.Store(true)
	clock.add(DefaultSyncTTL)
	git := &gitRuns{}
	s = b.open(t, s.layout, s.settings, git.trace)
	s.now = clock.now
	m, err := s.MetaGet(t.Context(), Input{Text: idA})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a.txt ? text/plain", "b.txt ? text/plain", "c.txt ? text/plain", "d.txt ? text/plain"}
	if got := attachmentLines(m.Attachments); !slices.Equal(got, want) || metaField(m, "order").Value.String() != `"a0"` {
		t.Errorf("attachments = %v, order %v", got, metaField(m, "order").Value)
	}
	wantNotice(t, m.Notices, st, syncedAt, "")
	// One for config.cue and one for the row: none asks for an attachment's size.
	if runs := git.take(); runs["git cat-file"] != 2 {
		t.Errorf("MetaGet ran %v, want cat-file for the config and the row alone", runs)
	}
	_, err = s.GetAttachment(t.Context(), Input{Text: idA}, "a.txt")
	wantCode(t, err, "UPSTREAM_ERROR", 75)
}

func TestOwnWriteTheCloneLacks(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	from := headOf(t, s, st)
	stored := hostCommit(t, b, st, map[string]string{planFile: "written\n"})
	write := hostedWrite{from: from, commit: strings.Repeat("1", 40), stored: stored}
	if err := s.settleWrite(t.Context(), st, write); err != nil {
		t.Fatal(err)
	}
	if head := headOf(t, s, st); head != from {
		t.Errorf("the branch moved to %s for a commit the host stored under another id", head)
	}
	b.host.down.Store(true)
	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "plan\n" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if n := wantNotice(t, got.Notices, st, syncedAt, stored); n.Lacks.Uncertain {
		t.Errorf("notice = %+v, want a write that landed", n)
	}

	// Once the host can be reached, the read syncs to the write, inside the TTL.
	b.host.down.Store(false)
	got, err = get(t, s, idA)
	if err != nil || string(got.Body) != "written\n" || got.Notices != nil {
		t.Errorf("Get = %+v, %v", got, err)
	}
	if rec := lastSync(t, s, st); rec.Own != nil {
		t.Errorf("own write = %+v after the index reached it", rec.Own)
	}
}

func TestNoticeWithNoCommitJudgesTheClone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		write func(head string) string
		lacks bool
	}{
		{"held by the clone", func(head string) string { return head }, false},
		{"lacked by the clone", func(string) string { return strings.Repeat("4", 40) }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
			rec := lastSync(t, s, st)
			rec.Own = &ownWrite{Commit: tt.write(headOf(t, s, st)), Made: syncedAt}
			if err := s.writeSync(st.Key, rec); err != nil {
				t.Fatal(err)
			}
			rd := newReading()
			rd.fail(st.Key, errors.New("the host is down"))
			if err := rd.notice(t.Context(), s, st, ""); err != nil {
				t.Fatal(err)
			}
			want := ""
			if tt.lacks {
				want = rec.Own.Commit
			}
			wantNotice(t, rd.notices, st, syncedAt, want)
		})
	}
}

func TestOwnWriteInTheBranchWhoseBlobsCannotBeFetched(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	from := headOf(t, s, st)
	written := hostCommit(t, b, st, map[string]string{planFile: "written\n"})
	fetchCommit(t, s, st, written)
	if err := s.settleWrite(t.Context(), st, hostedWrite{from: from, commit: written}); err != nil {
		t.Fatal(err)
	}
	if head := headOf(t, s, st); head != written {
		t.Fatalf("branch = %s, want the written commit", head)
	}
	// A config read does not build the index, so it keeps the record.
	if _, err := s.Details(t.Context(), "team"); err != nil {
		t.Fatal(err)
	}
	if rec := lastSync(t, s, st); rec.Own == nil || rec.Own.Commit != written || rec.Own.Uncertain {
		t.Fatalf("own write = %+v", rec.Own)
	}
	b.host.down.Store(true)
	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "plan\n" || got.Commit != from {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	wantNotice(t, got.Notices, st, syncedAt, written)
}

func TestUncertainWriteSyncsFirst(t *testing.T) {
	t.Parallel()
	for name, landed := range map[string]bool{"landed": true, "lost": false} {
		t.Run(name, func(t *testing.T) {
			b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
			from := headOf(t, s, st)
			sent := strings.Repeat("2", 40)
			if landed {
				sent = hostCommit(t, b, st, map[string]string{planFile: "written\n"})
			}
			if err := s.settleWrite(t.Context(), st, hostedWrite{from: from, commit: sent, unresolved: true}); err != nil {
				t.Fatal(err)
			}
			if headOf(t, s, st) != from {
				t.Error("the branch moved for a write that may not have landed")
			}
			want := "plan\n"
			if landed {
				want = "written\n"
			}
			got, err := get(t, s, idA)
			if err != nil || string(got.Body) != want || got.Notices != nil {
				t.Errorf("Get = %+v, %v; want %q", got, err, want)
			}
			if rec := lastSync(t, s, st); rec.Own != nil {
				t.Errorf("own write = %+v, want none", rec.Own)
			}
		})
	}
}

func TestUncertainWriteWithTheHostDown(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	sent := strings.Repeat("3", 40)
	if err := s.settleWrite(t.Context(), st, hostedWrite{from: headOf(t, s, st), commit: sent, unresolved: true}); err != nil {
		t.Fatal(err)
	}
	b.host.down.Store(true)
	got, err := get(t, s, idA)
	if err != nil {
		t.Fatal(err)
	}
	if n := wantNotice(t, got.Notices, st, syncedAt, sent); !n.Lacks.Uncertain {
		t.Errorf("notice = %+v, want a write that may have landed", n)
	}
}

func TestSettleWrite(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// moved is where another process moved the branch: "" for nowhere, or
		// "past" the written commit, "before" it, or "beside" it.
		moved string
		want  string
	}{
		"unmoved": {"", "written"},
		"past":    {"past", "past"},
		"before":  {"before", "written"},
		"beside":  {"beside", "beside"},
	} {
		t.Run(name, func(t *testing.T) {
			b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
			from := headOf(t, s, st)
			dir := b.repoDir(s, st)
			commits := map[string]string{}
			commits["before"] = hostCommit(t, b, st, map[string]string{planFile: "before\n"})
			commits["written"] = hostCommit(t, b, st, map[string]string{planFile: "written\n"})
			commits["past"] = hostCommit(t, b, st, map[string]string{planFile: "past\n"})
			gittest.Run(t, dir, "update-ref", "refs/heads/main", commits["before"])
			commits["beside"] = hostCommit(t, b, st, map[string]string{planFile: "beside\n"})
			for _, id := range commits {
				fetchCommit(t, s, st, id)
			}
			clone := s.layout.repoDir(st.Key)
			if tc.moved != "" {
				gittest.Run(t, clone, "update-ref", "refs/heads/main", commits[tc.moved])
			}
			if err := s.settleWrite(t.Context(), st, hostedWrite{from: from, commit: commits["written"]}); err != nil {
				t.Fatal(err)
			}
			if head := headOf(t, s, st); head != commits[tc.want] {
				t.Errorf("branch = %s, want the %s commit", head, tc.want)
			}
			if rec := lastSync(t, s, st); rec.Own == nil || rec.Own.Commit != commits["written"] || rec.Own.Uncertain {
				t.Errorf("own write = %+v", rec.Own)
			}
		})
	}
}

func TestSyncThatLosesTheBranch(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	other := hostCommit(t, b, st, map[string]string{planFile: "other\n"})
	head := hostCommit(t, b, st, map[string]string{planFile: "head\n"})
	fetchCommit(t, s, st, other)
	clock.add(time.Minute)
	s.hook(hooks{readRefs: func() error {
		gittest.Run(t, s.layout.repoDir(st.Key), "update-ref", "refs/heads/main", other)
		return nil
	}})
	got, err := s.syncClone(t.Context(), nil, st, 0)
	if err != nil || got.Moved || got.Head != head || got.Branch != "refs/heads/main" {
		t.Errorf("syncClone = %+v, %v", got, err)
	}
	if at := headOf(t, s, st); at != other {
		t.Errorf("branch = %s, want the other process's commit", at)
	}
	if rec := lastSync(t, s, st); !rec.Synced.Equal(syncedAt) {
		t.Errorf("last sync = %v, want it unchanged", rec.Synced)
	}
	// The head it read is in the clone.
	if commits, err := s.repo(st).heldCommits(t.Context(), head); err != nil || !commits[head] {
		t.Errorf("held = %v, %v", commits, err)
	}
}

func TestSyncNeedsNoLock(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	hostCommit(t, b, st, map[string]string{planFile: "changed\n"})
	locked := 0
	try := func() {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		lock, err := s.lockStore(ctx, st.Key)
		if err != nil {
			t.Errorf("the store's lock is held during a request to the host: %v", err)
			return
		}
		locked++
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}
	before := func() error { try(); return nil }
	s.hook(hooks{
		repoInfo: before, readRefs: before, fetchCommits: before,
		fetch: func(_ []string, call func() error) error { try(); return call() },
	})
	if out := syncAll(t, s); out[0].Err != nil {
		t.Fatal(out[0].Err)
	}
	// The repository, the head, its commit, then the index's blobs: config.cue is unchanged.
	if locked != 4 {
		t.Errorf("took the lock %d times, want once in each of four requests", locked)
	}
}

func TestSyncToARenamedDefaultBranch(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	hostCommit(t, b, st, map[string]string{planFile: "renamed\n"})
	gittest.Run(t, b.repoDir(s, st), "branch", "--move", "main", "trunk")
	if out := syncAll(t, s); out[0].Err != nil {
		t.Fatal(out[0].Err)
	}
	clone := s.layout.repoDir(st.Key)
	if ref := gittest.Run(t, clone, "symbolic-ref", "HEAD"); ref != "refs/heads/trunk" {
		t.Errorf("HEAD = %s", ref)
	}
	if refs := gittest.Run(t, clone, "for-each-ref", "--format=%(refname)", "refs/heads/"); refs != "refs/heads/trunk" {
		t.Errorf("branches = %s, want trunk alone", refs)
	}
	if got := body(t, s, idA); got != "renamed\n" {
		t.Errorf("body = %q", got)
	}
}

func TestReindexWithTheHostDown(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	b.host.down.Store(true)
	outcomes, err := s.Reindex(t.Context())
	if err != nil || len(outcomes) != 1 || outcomes[0].Err != nil {
		t.Fatalf("Reindex = %+v, %v", outcomes, err)
	}
	b.host.down.Store(false)
	b.commit(t, s, st, map[string]string{planFile: "changed\n"})
	b.host.down.Store(true)
	outcomes, err = s.Reindex(t.Context())
	if err != nil || len(outcomes) != 1 {
		t.Fatalf("Reindex = %+v, %v", outcomes, err)
	}
	wantCode(t, outcomes[0].Err, "UPSTREAM_ERROR", 75)
	got, err := get(t, s, idA)
	if err != nil || string(got.Body) != "plan\n" {
		t.Errorf("Get = %+v, %v", got, err)
	}
	wantNotice(t, got.Notices, st, syncedAt, "")
}

func TestSyncToAnInvalidConfig(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: declared + "name: 3\n", planFile: "invalid\n"})
	if out := syncAll(t, s); out[0].Err != nil {
		t.Fatal(out[0].Err)
	}
	if got := body(t, s, idA); got != "invalid\n" {
		t.Errorf("body = %q", got)
	}
	// With no kind either, the clone follows the host and no read is served.
	head := hostCommit(t, b, st, map[string]string{docformat.ConfigFile: "name: 3\n"})
	wantCode(t, syncAll(t, s)[0].Err, "STORE_CONFIG_INVALID", 78)
	if got := headOf(t, s, st); got != head {
		t.Errorf("clone is at %s, want %s", got, head)
	}
	_, getErr := s.Get(t.Context(), Input{Text: idA})
	wantCode(t, getErr, "STORE_CONFIG_INVALID", 78)
	_, err := s.ReadConfig(t.Context(), "team")
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Details(t.Context(), "team")
	if err != nil {
		t.Fatal(err)
	}
	p := wantCode(t, d.ConfigErr, "STORE_CONFIG_INVALID", 78)
	wantHolds(t, "fix", p.Fix, "run kb store config checkout team")
	if d.Driver != docformat.DriverGitHubAPI {
		t.Errorf("driver = %q of a config that does not decode", d.Driver)
	}
	if strings.Contains(p.Fix, "register") {
		t.Errorf("fix = %q", p.Fix)
	}

	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: teamConfig})
	if out := syncAll(t, s, "team"); out[0].Err != nil {
		t.Fatal(out[0].Err)
	}
	if d, err := s.Details(t.Context(), "team"); err != nil || d.ConfigErr != nil || d.Config == nil {
		t.Errorf("Details = %+v, %v", d, err)
	}
}

func TestSyncFetchesAChangedConfig(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	config := configWith("team", docformat.PolicyReadonly, "")
	head := hostCommit(t, b, st, map[string]string{docformat.ConfigFile: config})
	got, err := s.syncClone(t.Context(), nil, st, 0)
	if err != nil || !got.Moved || got.Head != head {
		t.Fatalf("syncClone = %+v, %v", got, err)
	}
	b.host.down.Store(true)
	file, err := s.ReadConfig(t.Context(), "team")
	if err != nil || string(file.Source) != config || file.Commit != head || file.Notices != nil {
		t.Errorf("ReadConfig = %+v, %v", file, err)
	}
}

func TestSyncWhoseConfigCannotBeFetched(t *testing.T) {
	t.Parallel()
	b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	from := headOf(t, s, st)
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: configWith("team", docformat.PolicyReadonly, "")})
	s.hook(hooks{fetch: func([]string, func() error) error { return errors.New("unreachable") }})
	clock.add(time.Minute)
	if _, err := s.syncClone(t.Context(), nil, st, 0); err == nil {
		t.Fatal("no error")
	}
	if headOf(t, s, st) != from || !lastSync(t, s, st).Synced.Equal(syncedAt) {
		t.Error("a sync that could not fetch config.cue moved the branch or the sync time")
	}
}

func TestSyncThatStartedBeforeAWrite(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	sent := strings.Repeat("4", 40)
	once := sync.OnceFunc(func() {
		err := s.settleWrite(t.Context(), st, hostedWrite{from: headOf(t, s, st), commit: sent, unresolved: true})
		if err != nil {
			t.Error(err)
		}
	})
	s.hook(hooks{readRefs: func() error { once(); return nil }})
	if out := syncAll(t, s); out[0].Err != nil {
		t.Fatal(out[0].Err)
	}
	if rec := lastSync(t, s, st); rec.Own == nil || rec.Own.Commit != sent {
		t.Fatalf("own write = %+v, want the one recorded during the sync", rec.Own)
	}
	fake := b.host.repo("team")
	reads := fake.Count("GET " + fake.RepoPath() + "/git/matching-refs/")
	if _, err := get(t, s, idA); err != nil {
		t.Fatal(err)
	}
	if fake.Count("GET "+fake.RepoPath()+"/git/matching-refs/") != reads+1 {
		t.Error("the read after the sync did not sync again")
	}
	if rec := lastSync(t, s, st); rec.Own != nil {
		t.Errorf("own write = %+v after a sync that started after it", rec.Own)
	}
}

func TestStateOfVersionOneIsMovedOn(t *testing.T) {
	t.Parallel()
	b, s, st, _ := syncedStore(t, map[string]string{planFile: "plan\n"})
	writeFile(t, s.layout.versionFile(), "1\n")
	if got := body(t, s, idA); got != "plan\n" {
		t.Errorf("body = %q", got)
	}
	if v, err := s.stateVersion(t.Context()); err != nil || v != 6 {
		t.Errorf("state version = %d, %v", v, err)
	}
	old := b.open(t, s.layout, s.settings, nil)
	old.migrations = nil
	_, err := old.Get(t.Context(), Input{Text: idA})
	p := wantCode(t, err, "UPGRADE_REQUIRED", 78)
	if detail(p, "state_version") != "6" || detail(p, "supported_version") != "1" {
		t.Errorf("details = %v", p.Details)
	}
	if rec := lastSync(t, s, st); !rec.Synced.Equal(syncedAt) {
		t.Errorf("last sync = %v", rec.Synced)
	}
}

func TestInitHostedCountsAsASync(t *testing.T) {
	t.Parallel()
	fake, s := hostedStores(t, nil)
	clock := &testClock{t: syncedAt}
	s.now = clock.now
	created, err := s.InitHosted(t.Context(), NewHostedStore{Repo: hostedAddress, Name: "team"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := lastSync(t, s, created.Store); !rec.Synced.Equal(syncedAt) {
		t.Errorf("last sync = %v", rec.Synced)
	}
	fake.Close()
	clock.add(time.Minute)
	if _, err := s.List(t.Context(), ListRequest{Dir: "team:"}); err != nil {
		t.Errorf("a list inside the TTL with the host down: %v", err)
	}
}

func TestReadWaitsOnceForAHostThatHangs(t *testing.T) {
	t.Parallel()
	b, s, team, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
	crew := b.init(t, s, "crew", "")
	b.commit(t, s, crew, map[string]string{idB + "-crew.md": "crew\n"})
	listAll(t, s)
	// The index of crew is then behind its clone's head, which a read would fetch.
	b.commit(t, s, crew, map[string]string{idC + "-more.md": "more\n"})
	s.headWait = 200 * time.Millisecond
	// Each register asked for its repository.
	asked := 0
	for _, st := range []Store{team, crew} {
		fake := b.host.repo(st.Repo.Owner)
		fake.Delay("GET "+fake.RepoPath(), time.Minute)
		asked -= fake.Count("GET " + fake.RepoPath())
	}
	fetches := recordFetches(s, nil)
	clock.add(DefaultSyncTTL)
	started := time.Now()
	page, err := s.List(t.Context(), ListRequest{Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("the read took %s", took)
	}
	if len(page.Notices) != 2 {
		t.Fatalf("notices = %+v, want one for each store", page.Notices)
	}
	for _, n := range page.Notices {
		wantHolds(t, "cause", n.Cause.Error(), "did not answer within 200ms")
		if p := fault.Payload(n.Cause); p.Code != "UPSTREAM_ERROR" {
			t.Errorf("cause of %s = %+v", n.Store.Name, p)
		}
	}
	for _, st := range []Store{team, crew} {
		fake := b.host.repo(st.Repo.Owner)
		asked += fake.Count("GET " + fake.RepoPath())
	}
	if asked != 1 {
		t.Errorf("the host was asked for %d repositories, want one before it was known to hang", asked)
	}
	fetches.want(t, "a read of a host that hangs")
}

func TestNotFoundOffersASyncOfWhatWasNotAsked(t *testing.T) {
	t.Parallel()
	const find = "run kb search <terms>, or run kb list, to find its address"
	const since = "; if another machine may have added or changed it since the last sync, sync the store and run the command again: "

	lookups := map[string]func(*Stores) error{
		"find": func(s *Stores) error {
			_, err := s.Resolve(t.Context(), Input{Text: "team:new"}, AcceptFind)
			return err
		},
		"exact": func(s *Stores) error {
			_, err := s.Resolve(t.Context(), Input{Text: "team:new"}, AcceptExact)
			return err
		},
		"prefix": func(s *Stores) error {
			_, err := s.ResolveIDPrefix(t.Context(), "team:", idB[:4])
			return err
		},
	}
	wantFix := func(t *testing.T, err error, want string) {
		t.Helper()
		if p := wantCode(t, err, "NOT_FOUND", 3); p.Fix != want {
			t.Errorf("fix = %q\nwant  %q", p.Fix, want)
		}
	}
	for name, lookup := range lookups {
		t.Run(name, func(t *testing.T) {
			b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
			clock.add(3 * time.Minute)
			wantFix(t, lookup(s), find+since+"store team last synced 3m ago, run kb sync team")

			s.settings.Vocabulary.Sync = gitlock.Template{}
			wantFix(t, lookup(s), find+since+"store team last synced 3m ago, sync store team")
			s.settings.Vocabulary = kbVocabulary

			syncAll(t, s, "team")
			wantFix(t, lookup(s), find+since+"store team last synced 1s ago, run kb sync team")

			clock.add(DefaultSyncTTL)
			wantFix(t, lookup(s), find)

			clock.add(DefaultSyncTTL)
			b.down(true)
			err := lookup(s)
			wantFix(t, err, find)
			wantNotice(t, noticesOf(t, err), st, clock.now().Add(-DefaultSyncTTL), "")
			b.down(false)

			hostCommit(t, b, st, map[string]string{idB + "-new.md": "new\n"})
			syncAll(t, s, "team")
			if err := lookup(s); err != nil {
				t.Errorf("after a sync: %v", err)
			}
		})
	}

	t.Run("content that cannot be fetched", func(t *testing.T) {
		b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
		hostCommit(t, b, st, map[string]string{idB + "-new.md": "new\n"})
		lost := b.blobs(t, s, st, idB+"-new.md")
		s.hook(hooks{fetch: func(ids []string, call func() error) error {
			if slices.Contains(ids, lost[0]) {
				return errors.New("unreachable")
			}
			return call()
		}})
		clock.add(time.Minute)
		if out := syncAll(t, s, "team"); out[0].Err == nil || !out[0].LastSync.Equal(clock.now()) {
			t.Fatalf("Sync = %+v, want an error and the new sync time", out)
		}
		_, err := s.Resolve(t.Context(), Input{Text: "team:new"}, AcceptFind)
		wantFix(t, err, find)
		wantNotice(t, noticesOf(t, err), st, clock.now(), "")
	})

	t.Run("an attachment", func(t *testing.T) {
		const name = "name an attachment with its extension, without the document's id"
		b, s, _, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
		b.init(t, s, "work", "")
		clock.add(time.Minute)
		// The id is looked up in both stores, and only the document's own can have the file.
		_, err := s.GetAttachment(t.Context(), Input{Text: idA}, "flow.png")
		wantFix(t, err, name+since+"store team last synced 1m ago, run kb sync team")
		clock.add(DefaultSyncTTL)
		_, err = s.GetAttachment(t.Context(), Input{Text: idA}, "flow.png")
		wantFix(t, err, name)
	})

	t.Run("a directory", func(t *testing.T) {
		const top = "run kb list team: to find the right path"
		b, s, st, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
		b.init(t, s, "work", "")
		list := func() error {
			_, err := s.List(t.Context(), ListRequest{Dir: "team:new"})
			return err
		}
		clock.add(time.Minute)
		wantFix(t, list(), top+since+"store team last synced 1m ago, run kb sync team")
		_, err := s.List(t.Context(), ListRequest{Dir: "team:notes/plan"})
		wantFix(t, err, "run kb get team:notes/plan to see what it holds")
		clock.add(DefaultSyncTTL)
		wantFix(t, list(), top)
		clock.add(DefaultSyncTTL)
		b.down(true)
		err = list()
		wantFix(t, err, top)
		wantNotice(t, noticesOf(t, err), st, clock.now().Add(-DefaultSyncTTL), "")
	})

	t.Run("several stores", func(t *testing.T) {
		b, s, _, clock := syncedStore(t, map[string]string{planFile: "plan\n"})
		clock.add(time.Minute)
		b.init(t, s, "work", "")
		if _, err := s.InitLocal(t.Context(), NewLocalStore{Name: "scratch"}); err != nil {
			t.Fatal(err)
		}
		clock.add(time.Minute)
		_, err := s.Resolve(t.Context(), Input{Text: "nothere"}, AcceptFind)
		wantFix(t, err, find+since+"store team last synced 2m ago, run kb sync team; store work last synced 1m ago, run kb sync work")
		_, err = s.Resolve(t.Context(), Input{Text: "scratch:nothere"}, AcceptFind)
		wantFix(t, err, find)
	})

	t.Run("a write that synced the store", func(t *testing.T) {
		b, s, _, clock := syncedStore(t, map[string]string{
			planFile:     "plan\n",
			"config.cue": configWith("team", docformat.PolicyOptimistic, "related: {type: \"relation\"}"),
		})
		b.init(t, s, "work", "")
		doc := Input{Text: "team:notes/plan"}
		clock.add(time.Minute)
		_, err := s.MetaAdd(t.Context(), doc, "related", "team:nothere")
		wantFix(t, err, find)
		clock.add(time.Minute)
		_, err = s.Order(t.Context(), doc, Place{Rank: RankBefore, Target: Input{Text: "team:nothere"}})
		wantFix(t, err, find)
		clock.add(time.Minute)
		// An id is looked up in both stores, and the write synced only the document's.
		_, err = s.MetaAdd(t.Context(), doc, "related", idB)
		wantFix(t, err, find+since+"store work last synced 3m ago, run kb sync work")
	})
}
