package docstore

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/git/githost"
	"github.com/p3bot/x/internal/gittest"
)

const planText = "one\ntwo\nthree\n"

// hostedTeam is a hosted store, team, of the policy, synced at syncedAt by the
// clock it returns: plan with its row and an attachment, other, and files.
func hostedTeam(t *testing.T, policy docformat.Policy, files map[string]string) (*backend, *Stores, Store, *testClock) {
	t.Helper()
	all := map[string]string{
		docformat.ConfigFile: configWith("team", policy, testFields), planFile: planText, rowPath(t, idA): planRow,
		"notes/" + idA + "-att-x.txt": "x", "notes/" + idB + "-other.md": "other\n", rowPath(t, idB): "order: \"a1\"\n",
	}
	for p, content := range files {
		all[p] = content
	}
	return syncedStore(t, all)
}

// down makes the host of the backend unreachable, or reachable again.
func (b *backend) down(down bool) { b.host.down.Store(down) }

func TestHostedCheckoutFetchesTheDocumentInOneBatch(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	hostCommit(t, b, st, map[string]string{
		planFile: "theirs\n", rowPath(t, idA): planRow + "area: \"x\"\n", "notes/" + idA + "-att-x.txt": "new x",
		"notes/" + idB + "-other.md": "other, later\n",
	})
	fetches := recordFetches(s, nil)
	co := checkOut(t, s, "team:notes/plan")
	fetches.want(t, "the checkout", b.blobs(t, s, st, planFile, rowPath(t, idA), "notes/"+idA+"-att-x.txt"))
	if got := filesIn(t, filepath.Dir(co.Path)); got[idA+"-plan.md"] != "theirs\n" || got[idA+"-att-x.txt"] != "new x" || co.Base != tipOf(t, s, st) {
		t.Errorf("copy = %v at %s", got, co.Base)
	}
	if got := locksOf(t, s, st); !slices.Equal(got, []string{idA}) {
		t.Errorf("locks = %v", got)
	}
}

func TestHostedPolicyIsReadAtTheHead(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	for _, policy := range []docformat.Policy{docformat.PolicyOptimistic, docformat.PolicyExclusive} {
		hostCommit(t, b, st, map[string]string{docformat.ConfigFile: configWith("team", policy, testFields)})
		co := checkOut(t, s, "team:notes/plan")
		want := 0
		if policy == docformat.PolicyExclusive {
			want = 1
		}
		if got := locksOf(t, s, st); co.Policy != policy || len(got) != want {
			t.Errorf("%s: checkout %+v holds locks %v", policy, co, got)
		}
		if _, err := s.Discard(t.Context(), co.Path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHostedCheckinBuildsOnTheHostsHead(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	hostCommit(t, b, st, map[string]string{"notes/" + idB + "-other.md": "other, later\n"})
	out := checkIn(t, s, co.Path)
	if out.Cost.BranchAttempts != 1 || out.Commit != tipOf(t, s, st) || out.Commit != headOf(t, s, st) {
		t.Errorf("checkin = %+v", out)
	}
	if committed(t, s, st, planFile) != "mine" || committed(t, s, st, "notes/"+idB+"-other.md") != "other, later" {
		t.Error("the commit lost a change")
	}
	wantNothingLeft(t, s, st)
}

func TestHostedConfigThatIsInvalid(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	co := checkOut(t, s, "team:notes/plan")
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: "name: 3\n"})
	before := stateOf(t, s, st)

	_, err := s.Checkout(t.Context(), Input{Text: "team:notes/other"})
	if p := wantCode(t, err, "STORE_CONFIG_INVALID", 78); !strings.Contains(p.Fix, "run kb store config checkout team, correct the copy, then run kb checkin <path of the copy>") {
		t.Errorf("fix = %q", p.Fix)
	}
	if got := stateOf(t, s, st); !slices.Equal(got, before) || !slices.Equal(locksOf(t, s, st), []string{idA}) {
		t.Errorf("a refused checkout left %v", got)
	}
	if out, err := s.Discard(t.Context(), co.Path); err != nil || out.Lock != LockReleased {
		t.Errorf("discard = %+v, %v", out, err)
	}

	config, err := s.CheckoutConfig(t.Context(), "team")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(config.Path); err != nil || string(data) != "name: 3\n" {
		t.Errorf("config copy = %q, %v", data, err)
	}
	fixed := configWith("team", docformat.PolicyOptimistic, testFields)
	writeFile(t, config.Path, fixed)
	if out := checkIn(t, s, config.Path); out.Commit != tipOf(t, s, st) || committed(t, s, st, docformat.ConfigFile) != strings.TrimSpace(fixed) {
		t.Errorf("config checkin = %+v", out)
	}
	if co := checkOut(t, s, "team:notes/other"); co.Policy != docformat.PolicyOptimistic {
		t.Errorf("checkout = %+v", co)
	}
}

func TestHostedCreateChecksTheSchemaAtTheHead(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: configWith("team", docformat.PolicyOptimistic, testFields+"region: {type: \"text\"}\n")})
	co, err := s.Create(t.Context(), "team:notes/fresh", FieldValue{"region", "north"})
	if err != nil {
		t.Fatal(err)
	}
	checkIn(t, s, co.Path)
	if row := committed(t, s, st, rowPath(t, co.ID)); !regexp.MustCompile(`region: +"north"`).MatchString(row) {
		t.Errorf("row = %s", row)
	}
}

func TestHostedCheckinStoredUnderAnotherID(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	b.host.repo(st.Repo.Owner).ReturnDifferentCommitID(1)
	out := checkIn(t, s, co.Path)
	if out.Commit != tipOf(t, s, st) || out.Commit == headOf(t, s, st) {
		t.Errorf("checkin = %+v, want the host's id, which the clone lacks", out)
	}
	if got := body(t, s, idA); got != "mine\n" {
		t.Errorf("body = %q", got)
	}
	if headOf(t, s, st) != out.Commit {
		t.Error("the read did not sync")
	}
	wantNothingLeft(t, s, st)
}

// A refusal for another machine's commit brings that commit into the clone,
// whose next read inside the TTL shows it.
func TestHostedRefusalShowsTheHostsCommit(t *testing.T) {
	t.Parallel()
	t.Run("rebased", func(t *testing.T) {
		b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
		co := checkOut(t, s, "team:notes/plan")
		writeFile(t, co.Path, strings.Replace(planText, "one", "mine", 1))
		hostCommit(t, b, st, map[string]string{planFile: strings.Replace(planText, "three", "theirs", 1)})
		refuseCheckin(t, s, st, co.Path, "REBASED", 5, "checkout")
		if got := body(t, s, idA); got != strings.Replace(planText, "three", "theirs", 1) {
			t.Errorf("body = %q", got)
		}
	})
	t.Run("row conflict", func(t *testing.T) {
		b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
		co := checkOut(t, s, "team:notes/plan")
		if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "summary", "mine"); err != nil {
			t.Fatal(err)
		}
		hostCommit(t, b, st, map[string]string{rowPath(t, idA): strings.Replace(planRow, "old", "theirs", 1)})
		refuseCheckin(t, s, st, co.Path, "ROW_CONFLICT", 5, "checkout, staged row")
		m := metaGet(t, s, idA)
		if m.Commit != tipOf(t, s, st) || m.Document.Row["summary"].String() != `"theirs"` {
			t.Errorf("metadata at %s holds %v", m.Commit, m.Document.Row)
		}
	})
	t.Run("name taken", func(t *testing.T) {
		b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
		co, err := s.Create(t.Context(), "team:notes/fresh")
		if err != nil {
			t.Fatal(err)
		}
		hostCommit(t, b, st, map[string]string{"notes/" + idC + "-fresh.md": "theirs\n"})
		refuseCheckin(t, s, st, co.Path, "NAME_TAKEN", 5, "checkout")
		if got := body(t, s, "team:notes/fresh"); got != "theirs\n" {
			t.Errorf("body = %q", got)
		}
	})
}

func TestHostedCheckoutWithTheHostDown(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	unchanged := checkOut(t, s, "team:notes/plan")
	discarded := checkOut(t, s, "team:notes/other")
	b.down(true)
	if out, err := s.Checkin(t.Context(), unchanged.Path); err != nil || !out.Unchanged {
		t.Errorf("checkin = %+v, %v", out, err)
	}
	if out, err := s.Discard(t.Context(), discarded.Path); err != nil || out.Lock != LockNone {
		t.Errorf("discard = %+v, %v", out, err)
	}
	_, err := s.Checkout(t.Context(), Input{Text: "team:notes/plan"})
	wantCode(t, err, "UPSTREAM_ERROR", 75)
	b.down(false)
	wantNothingLeft(t, s, st)
}

func TestHostedCheckinWithTheHostDown(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	dir := filepath.Dir(co.Path)
	want := filesIn(t, dir)
	b.down(true)
	refuseCheckin(t, s, st, co.Path, "UPSTREAM_ERROR", 75, "checkout, lock")
	if got := filesIn(t, dir); !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) || got[idA+"-plan.md"] != "mine\n" {
		t.Errorf("checkout = %v", got)
	}
	d, err := s.Diff(t.Context(), co.Path)
	if err != nil || !strings.Contains(string(d.Text), "+mine") {
		t.Errorf("diff = %s, %v", d.Text, err)
	}
	list, err := s.ListCheckouts(t.Context())
	if err != nil || len(list) != 1 || list[0].StaleErr == nil {
		t.Errorf("listing = %+v, %v", list, err)
	}
	m := metaGet(t, s, idA)
	if m.Live == nil || m.LiveErr == nil {
		t.Errorf("metadata live = %+v, %v", m.Live, m.LiveErr)
	}
	b.down(false)
	checkIn(t, s, co.Path)
	if committed(t, s, st, planFile) != "mine" {
		t.Error("the edit was lost")
	}
}

func TestHostedCheckinRefusedByABranchRule(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	if _, err := s.MetaSet(t.Context(), Input{Text: idA}, "summary", "mine"); err != nil {
		t.Fatal(err)
	}
	fake := b.host.repo(st.Repo.Owner)
	fake.SetClassicRule("main", gittest.ClassicRule{Locked: true, EnforceAdmins: true})
	p, out := refuseCheckin(t, s, st, co.Path, "UPSTREAM_REJECTED", 1, "checkout, staged row, lock")
	if !strings.Contains(p.Message, "protected") || !strings.Contains(p.Fix, "branch rule") || out.Cost.BranchAttempts != 1 {
		t.Errorf("payload = %+v, cost %+v", p, out.Cost)
	}
	if got := locksOf(t, s, st); !slices.Equal(got, []string{idA}) {
		t.Errorf("locks = %v", got)
	}
	fake.SetClassicRule("main", gittest.ClassicRule{})
	checkIn(t, s, co.Path)
	if committed(t, s, st, planFile) != "mine" || !strings.Contains(committed(t, s, st, rowPath(t, idA)), `summary: "mine"`) {
		t.Error("the checkin did not land whole")
	}
	wantNothingLeft(t, s, st)
}

func TestHostedDefaultBranchRenamed(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	gittest.Run(t, b.repoDir(s, st), "branch", "-m", "main", "trunk")
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	out := checkIn(t, s, co.Path)
	host := b.repoDir(s, st)
	if got := gittest.Run(t, host, "rev-parse", "refs/heads/trunk"); got != out.Commit {
		t.Errorf("trunk = %s, want %s", got, out.Commit)
	}
	if _, err := gittest.RunErr(t, host, "rev-parse", "--verify", "refs/heads/main"); err == nil {
		t.Error("main came back on the host")
	}
	if got := gittest.Run(t, s.layout.repoDir(st.repoKey), "symbolic-ref", "HEAD"); got != "refs/heads/trunk" || headOf(t, s, st) != out.Commit {
		t.Errorf("the clone's branch is %s at %s", got, headOf(t, s, st))
	}
	wantNothingLeft(t, s, st)
}

func TestHostedDocumentMovedToAReadOnlyDirectory(t *testing.T) {
	t.Parallel()
	config := declared + "name: \"team\"\npolicy: paths: archive: \"readonly\"\nfields: {" + testFields + "}\n"
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, map[string]string{docformat.ConfigFile: config})
	hostCommit(t, b, st, map[string]string{planFile: gone, "archive/" + idA + "-plan.md": planText})
	_, err := s.Checkout(t.Context(), Input{Text: "team:notes/plan"})
	wantCode(t, err, "READONLY", 4)
	wantNothingLeft(t, s, st)
}

func TestHostedCheckinRunsNoSyncAfterItsWrite(t *testing.T) {
	t.Parallel()
	b, s, st, clock := hostedTeam(t, docformat.PolicyExclusive, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	hostCommit(t, b, st, map[string]string{"notes/" + idB + "-other.md": "other, later\n"})
	clock.add(DefaultSyncTTL + time.Minute)
	landed, synced := false, 0
	s.hook(hooks{
		transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
			written, usage, err := call()
			landed = landed || (err == nil && movesBranch(tx))
			return written, usage, err
		},
		repoInfo: func() error {
			if landed {
				synced++
			}
			return nil
		},
	})
	out := checkIn(t, s, co.Path)
	if synced != 0 || out.Commit != headOf(t, s, st) {
		t.Errorf("checkin = %+v, after %d syncs", out, synced)
	}
	if got := body(t, s, "team:notes/other"); got != "other, later\n" {
		t.Errorf("other = %q", got)
	}
}

func TestHostedCheckinThatLandsAsTheHostGoesDown(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	// The index after the write lacks this, which the host is then down for.
	hostCommit(t, b, st, map[string]string{"notes/" + idB + "-other.md": "other, later\n"})
	s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		written, usage, err := call()
		if err == nil && movesBranch(tx) {
			b.down(true)
		}
		return written, usage, err
	}})
	out, err := s.Checkin(t.Context(), co.Path)
	if err != nil || out.Commit == "" || exists(t, filepath.Dir(co.Path)) {
		t.Errorf("checkin = %+v, %v", out, err)
	}
	b.down(false)
	if got := tipOf(t, s, st); got != out.Commit {
		t.Errorf("host at %s, want %s", got, out.Commit)
	}
}

func TestHostedCheckinWhoseOutcomeIsUnknown(t *testing.T) {
	t.Parallel()
	_, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	dropReply(s, true)
	_, err := s.Checkin(t.Context(), co.Path)
	if p := wantCode(t, err, "UPSTREAM_ERROR", 75); detail(p, "kept") != "checkout" {
		t.Errorf("details = %v", p.Details)
	}
	s.unhook()
	if headOf(t, s, st) == tipOf(t, s, st) {
		t.Error("the clone has the write, so the read below proves nothing")
	}
	if got := body(t, s, idA); got != "mine\n" {
		t.Errorf("body = %q", got)
	}
}

// cappedConfig is the config.cue of the store hostedTeam makes, with a size cap.
func cappedConfig(policy docformat.Policy, size string) string {
	return "size_cap: \"" + size + "\"\n" + configWith("team", policy, testFields)
}

func TestHostedSizeCapIsJudgedAtTheHead(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, map[string]string{docformat.ConfigFile: cappedConfig(docformat.PolicyExclusive, "1KiB")})
	co := checkOut(t, s, "team:notes/plan")
	big := filepath.Join(t.TempDir(), "big.txt")
	writeFile(t, big, strings.Repeat("b", 2000))
	small := filepath.Join(t.TempDir(), "small.txt")
	writeFile(t, small, "small")

	_, err := s.Attach(t.Context(), co.Path, big, "")
	wantCode(t, err, "TOO_LARGE", 2)
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: cappedConfig(docformat.PolicyExclusive, "4KiB")})
	if _, err := s.Attach(t.Context(), co.Path, big, ""); err != nil {
		t.Fatal(err)
	}
	b.down(true)
	if _, err := s.Attach(t.Context(), co.Path, small, ""); err != nil {
		t.Fatal(err)
	}
	b.down(false)
	checkIn(t, s, co.Path)
	if got := committed(t, s, st, "notes/"+idA+"-att-big.txt"); len(got) != 2000 {
		t.Errorf("big attachment holds %d bytes", len(got))
	}

	// A file put in the checkout is judged at the head too.
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: cappedConfig(docformat.PolicyExclusive, "1KiB")})
	co = checkOut(t, s, "team:notes/plan")
	writeFile(t, filepath.Join(filepath.Dir(co.Path), idA+"-att-bigger.txt"), strings.Repeat("c", 3000))
	refuseCheckin(t, s, st, co.Path, "TOO_LARGE", 2, "")
	hostCommit(t, b, st, map[string]string{docformat.ConfigFile: cappedConfig(docformat.PolicyExclusive, "4KiB")})
	checkIn(t, s, co.Path)
	if got := committed(t, s, st, "notes/"+idA+"-att-bigger.txt"); len(got) != 3000 {
		t.Errorf("bigger attachment holds %d bytes", len(got))
	}
}

func TestHostedDetailsReportTheDriver(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	for _, config := range []string{configWith("team", docformat.PolicyExclusive, ""), declared + "name: 3\n"} {
		hostCommit(t, b, st, map[string]string{docformat.ConfigFile: config})
		if out := syncAll(t, s, "team"); out[0].Err != nil {
			t.Fatal(out[0].Err)
		}
		d, err := s.Details(t.Context(), "team")
		if err != nil || d.Driver != docformat.DriverGitHubAPI {
			t.Errorf("details of %q = %+v, %v", config, d, err)
		}
	}
	local := initStore(t, s, "here", "")
	if d, err := s.Details(t.Context(), local.Name); err != nil || d.Driver != "" {
		t.Errorf("details of a local store = %+v, %v", d, err)
	}
}

func TestHostedLockOfADeletedDocument(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	lockElsewhere(t, s, st, idB)
	hostCommit(t, b, st, map[string]string{"notes/" + idB + "-other.md": gone, rowPath(t, idB): gone})
	if out := syncAll(t, s, "team"); out[0].Err != nil {
		t.Fatal(out[0].Err)
	}
	if got, err := s.GetLock(t.Context(), Input{Text: idB}); err != nil || got.Lock == nil || got.Lock.Holder != "Bob" || got.Store != st {
		t.Errorf("lock = %+v, %v", got, err)
	}
	if out, err := s.ForceRelease(t.Context(), Input{Text: idB}); err != nil || out.Lock == nil || out.Lock.Holder != "Bob" {
		t.Errorf("release = %+v, %v", out, err)
	}
	wantNothingLeft(t, s, st)
}

func TestHostedSearchThatCouldNotSyncCarriesANotice(t *testing.T) {
	t.Parallel()
	b, s, st, clock := hostedTeam(t, docformat.PolicyOptimistic, nil)
	clock.add(DefaultSyncTTL + time.Minute)
	b.down(true)
	_, err := s.Checkout(t.Context(), Input{Text: "team:notes/plan"})
	wantCode(t, err, "UPSTREAM_ERROR", 75)
	v, _, ok := fault.Result(err)
	if co, isCheckout := v.(Checkout); !ok || !isCheckout || len(co.Notices) != 1 || co.Notices[0].Store != st {
		t.Errorf("the error carries %+v", v)
	}
	b.down(false)
	wantNothingLeft(t, s, st)
}

// A checkout kept for a change made during its checkin is based on the commit
// made here, which has the tree of the one the host stored under another id.
func TestHostedCheckoutKeptAfterTheHostRewroteItsCommit(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	b.host.repo(st.Repo.Owner).ReturnDifferentCommitID(1)
	var made string
	s.hook(hooks{transact: func(tx githost.Transaction, call func() (string, githost.Usage, error)) (string, githost.Usage, error) {
		if tx.Send != nil {
			made = tx.Send.Commit
			writeFile(t, co.Path, "later\n")
		}
		return call()
	}})
	out, err := s.Checkin(t.Context(), co.Path)
	wantCode(t, err, "CONFLICT", 5)
	s.unhook()
	if out.Commit != tipOf(t, s, st) || out.Commit == made || made == "" {
		t.Errorf("checkin = %+v, sent %s", out, made)
	}
	opened, err := s.openCheckout(t.Context(), co.Path)
	if err != nil {
		t.Fatal(err)
	}
	if opened.rec.Base != made || opened.rec.RowBase != made || opened.rec.Token != "" {
		t.Errorf("kept record = %+v, want it based on %s", opened.rec, made)
	}
	if d, err := s.Diff(t.Context(), co.Path); err != nil || !strings.Contains(string(d.Text), "-mine\n+later") {
		t.Errorf("diff = %s, %v", d.Text, err)
	}
	checkIn(t, s, co.Path)
	if committed(t, s, st, planFile) != "later" {
		t.Error("the later change was lost")
	}
	wantNothingLeft(t, s, st)
}

func TestHostedWritesStageIntoTheCheckout(t *testing.T) {
	t.Parallel()
	_, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
	ctx, doc := t.Context(), Input{Text: idA}
	co := checkOut(t, s, "team:notes/plan")
	write(t, s, st, WriteStaged, s.set(t, idA, "status", "accepted"))
	write(t, s, st, WriteStaged, func() (Written, error) { return s.Order(ctx, doc, Place{Rank: RankLast}) })
	write(t, s, st, WriteStaged, func() (Written, error) { return s.AddAliases(ctx, doc, "old-2") })
	checkIn(t, s, co.Path)
	row := committed(t, s, st, rowPath(t, idA))
	if !strings.Contains(row, `"accepted"`) || !strings.Contains(row, `aliases: ["old-2"]`) || strings.Contains(row, `"a0"`) {
		t.Errorf("row = %s", row)
	}
	// With the checkout gone, each is one commit.
	write(t, s, st, WriteCommitted, s.set(t, idA, "status", "dropped"))
	write(t, s, st, WriteCommitted, func() (Written, error) { return s.Order(ctx, doc, Place{Rank: RankFirst}) })
	write(t, s, st, WriteCommitted, func() (Written, error) { return s.AddAliases(ctx, doc, "old-3") })
	row = committed(t, s, st, rowPath(t, idA))
	if !strings.Contains(row, `"dropped"`) || !strings.Contains(row, `aliases: ["old-2", "old-3"]`) {
		t.Errorf("row = %s", row)
	}
	wantNothingLeft(t, s, st)
}

// A checkout whose search could not reach the host refuses at once: it does
// not wait for the host a second time.
func TestHostedCheckoutAsksAnUnreachableHostOnce(t *testing.T) {
	t.Parallel()
	b, s, _, clock := hostedTeam(t, docformat.PolicyExclusive, nil)
	clock.add(DefaultSyncTTL + time.Minute)
	b.down(true)
	asked := 0
	s.hook(hooks{repoInfo: func() error { asked++; return nil }})
	_, err := s.Checkout(t.Context(), Input{Text: "team:notes/plan"})
	wantCode(t, err, "UPSTREAM_ERROR", 75)
	if asked != 1 {
		t.Errorf("the host was asked for its head %d times, want 1", asked)
	}
	if got := noticesOf(t, err); len(got) != 1 {
		t.Errorf("notices = %+v", got)
	}
}

// An attempt's own NOT_FOUND keeps its fix: the fix of a repository the host
// cannot find is for the host's answers alone.
func TestHostedCheckinKeepsTheFixOfALocalNotFound(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	co := checkOut(t, s, "team:notes/plan")
	writeFile(t, co.Path, "mine\n")
	hostCommit(t, b, st, map[string]string{planFile: "theirs\n" + planText})
	s.hook(hooks{fetch: func([]string, func() error) error {
		reg, err := s.readRegistry()
		if err != nil {
			return err
		}
		if err := s.writeRegistry(reg.without(st.Key)); err != nil {
			return err
		}
		return errors.New("the fetch failed")
	}})
	_, err := s.Checkin(t.Context(), co.Path)
	if p := wantCode(t, err, "NOT_FOUND", 3); !strings.Contains(p.Message, "was forgotten") || !strings.Contains(p.Fix, "register it again") {
		t.Errorf("payload = %+v", p)
	}
}

func TestHostedCreateOnAReadOnlyMachine(t *testing.T) {
	t.Parallel()
	for name, cut := range map[string]func(*backend, *Stores){
		"host down": func(b *backend, _ *Stores) { b.down(true) },
		"no token":  func(_ *backend, s *Stores) { s.gitHub.Env = githost.Env{} },
	} {
		for _, meta := range [][]FieldValue{nil, {{"status", "draft"}}} {
			t.Run(fmt.Sprintf("%s, %d fields", name, len(meta)), func(t *testing.T) {
				b, s, st, _ := hostedTeam(t, docformat.PolicyExclusive, nil)
				setReadOnly(t, s, "team", true)
				cut(b, s)
				asked := 0
				s.hook(hooks{repoInfo: func() error { asked++; return nil }})
				_, err := s.Create(t.Context(), "team:notes/fresh", meta...)
				wantCode(t, err, "READONLY", 4)
				if asked != 0 {
					t.Errorf("the host was asked for its head %d times", asked)
				}
				b.down(false)
				wantNothingLeft(t, s, st)
			})
		}
	}
}

// The metadata of a create is checked at the head its checkout plans from, so
// it brings the host's head in no more often than a create without it.
func TestHostedCreateWithMetadataBringsTheHeadInOnce(t *testing.T) {
	t.Parallel()
	_, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	asked := 0
	s.hook(hooks{repoInfo: func() error { asked++; return nil }})
	creates := func(name string, meta ...FieldValue) int {
		t.Helper()
		asked = 0
		co, err := s.Create(t.Context(), "team:notes/"+name, meta...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Discard(t.Context(), co.Path); err != nil {
			t.Fatal(err)
		}
		return asked
	}
	bare, with := creates("bare"), creates("with", FieldValue{"status", "draft"})
	if with != bare || bare == 0 {
		t.Errorf("a create asked for the head %d times with metadata, %d without", with, bare)
	}
	wantNothingLeft(t, s, st)
}

// A size cap that could not be read from the host is the clone's, and the
// refusal says why.
func TestHostedSizeCapThatCouldNotBeRead(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		cut  func(*backend, *Stores)
		want string
	}{
		"host down": {func(b *backend, _ *Stores) { b.down(true) }, "not read: "},
		"no token":  {func(_ *backend, s *Stores) { s.gitHub.Env = githost.Env{} }, "GITHUB_TOKEN"},
	} {
		t.Run(name, func(t *testing.T) {
			b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, map[string]string{docformat.ConfigFile: cappedConfig(docformat.PolicyOptimistic, "1KiB")})
			co := checkOut(t, s, "team:notes/plan")
			hostCommit(t, b, st, map[string]string{docformat.ConfigFile: cappedConfig(docformat.PolicyOptimistic, "4KiB")})
			big := filepath.Join(t.TempDir(), "big.txt")
			writeFile(t, big, strings.Repeat("b", 2000))
			tc.cut(b, s)
			_, err := s.Attach(t.Context(), co.Path, big, "")
			p := wantCode(t, err, "TOO_LARGE", 2)
			if got := detail(p, "host_cap"); !strings.HasPrefix(got, "not read: ") || !strings.Contains(got, tc.want) || detail(p, "size_cap") != "1KiB" {
				t.Errorf("details = %v", p.Details)
			}
			writeFile(t, filepath.Join(filepath.Dir(co.Path), idA+"-att-big.txt"), strings.Repeat("c", 2000))
			p = wantCode(t, func() error { _, err := s.Checkin(t.Context(), co.Path); return err }(), "TOO_LARGE", 2)
			if got := detail(p, "host_cap"); !strings.Contains(got, tc.want) {
				t.Errorf("checkin details = %v", p.Details)
			}
		})
	}
}

// A write staged into a hosted checkout first fetches the rows it reads, so
// that a host that is down is a reason to retry, not a broken clone.
func TestHostedStagedOrderFetchesTheRowsItReads(t *testing.T) {
	t.Parallel()
	b, s, st, _ := hostedTeam(t, docformat.PolicyOptimistic, nil)
	hostCommit(t, b, st, map[string]string{rowPath(t, idB): "order: \"a5\"\n"})
	co := checkOut(t, s, "team:notes/plan")
	order := func() (Written, error) { return s.Order(t.Context(), Input{Text: idA}, Place{Rank: RankLast}) }
	// The host goes down at the fetch of the row, after the head is read.
	row := b.blobs(t, s, st, rowPath(t, idB))[0]
	fetched := false
	s.hook(hooks{fetch: func(ids []string, call func() error) error {
		if slices.Contains(ids, row) {
			fetched = true
			b.down(true)
		}
		return call()
	}})
	_, err := order()
	wantCode(t, err, "UPSTREAM_ERROR", 75)
	if !fetched {
		t.Error("the row was not fetched")
	}
	s.unhook()
	b.down(false)
	write(t, s, st, WriteStaged, order)
	checkIn(t, s, co.Path)
	if row := committed(t, s, st, rowPath(t, idA)); !regexp.MustCompile(`order:\s+"a6"`).MatchString(row) {
		t.Errorf("row = %s", row)
	}
}

// A lock read whose search could not reach the host refuses at once, for a
// document and for an id that names none: it does not wait for the host again.
func TestHostedLockReadAsksAnUnreachableHostOnce(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{"document": "team:notes/plan", "id of none": "zzzzzzzzz9"} {
		t.Run(name, func(t *testing.T) {
			b, s, _, clock := hostedTeam(t, docformat.PolicyExclusive, nil)
			clock.add(DefaultSyncTTL + time.Minute)
			b.down(true)
			asked, reads := 0, 0
			s.hook(hooks{repoInfo: func() error { asked++; return nil }, readLock: func() error { reads++; return nil }})
			_, err := s.GetLock(t.Context(), Input{Text: input})
			wantCode(t, err, "UPSTREAM_ERROR", 75)
			if asked != 1 || reads != 0 {
				t.Errorf("the host was asked for its head %d times and for the lock %d times, want 1 and 0", asked, reads)
			}
			if got := noticesOf(t, err); len(got) != 1 {
				t.Errorf("notices = %+v", got)
			}
		})
	}
}
