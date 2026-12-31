package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/internal/gittest"
)

// writeNewerState marks the Layout as written by the next version of this module.
func writeNewerState(t *testing.T, s *Stores) {
	t.Helper()
	writeFile(t, s.layout.versionFile(), strconv.Itoa(s.supportedVersion()+1)+"\n")
}

// A failure means the index schema changed: add a step to stateMigrations and
// raise both numbers here.
func TestStateVersionCoversTheIndexSchema(t *testing.T) {
	t.Parallel()
	const state, schema = 1, 3
	if got := len(stateMigrations()) + 1; got != state || docindex.SchemaVersion != schema {
		t.Errorf("state version %d with index schema %d, want the pair %d and %d", got, docindex.SchemaVersion, state, schema)
	}
}

func TestNewerStateIsRefusedUntouched(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	writeNewerState(t, s)
	before := snapshot(t, s.layout)
	ctx := t.Context()
	for name, op := range map[string]func() error{
		"init":               func() error { _, err := s.InitLocal(ctx, NewLocalStore{Name: "new"}); return err },
		"forget":             func() error { _, err := s.Forget(ctx, "scratch"); return err },
		"list":               func() error { _, err := s.ListStores(ctx); return err },
		"details":            func() error { _, err := s.Details(ctx, "scratch"); return err },
		"config":             func() error { _, err := s.ReadConfig(ctx, "scratch"); return err },
		"alias":              func() error { _, err := s.SetAlias(ctx, "scratch", "s"); return err },
		"clear":              func() error { _, err := s.ClearAlias(ctx, "scratch"); return err },
		"get":                func() error { _, err := s.Get(ctx, Input{Text: "scratch:a"}); return err },
		"resolve":            func() error { _, err := s.Resolve(ctx, Input{Text: "scratch:a"}, AcceptNew); return err },
		"prefix":             func() error { _, err := s.ResolveIDPrefix(ctx, "scratch:", "aaaa"); return err },
		"search":             func() error { _, err := s.Search(ctx, SearchRequest{Terms: "a"}); return err },
		"listing":            func() error { _, err := s.List(ctx, ListRequest{}); return err },
		"checkout":           func() error { _, err := s.Checkout(ctx, Input{Text: "scratch:a"}); return err },
		"configure":          func() error { _, err := s.CheckoutConfig(ctx, "scratch"); return err },
		"create":             func() error { _, err := s.Create(ctx, "scratch:a"); return err },
		"create with a body": func() error { _, err := s.CreateWithBody(ctx, "scratch:a", nil); return err },
		"checkin":            func() error { _, err := s.Checkin(ctx, s.layout.copiesRoot()); return err },
		"discard":            func() error { _, err := s.Discard(ctx, s.layout.copiesRoot()); return err },
		"diff":               func() error { _, err := s.Diff(ctx, s.layout.copiesRoot()); return err },
		"attach":             func() error { _, err := s.Attach(ctx, s.layout.copiesRoot(), "a.png", ""); return err },
		"checkouts":          func() error { _, err := s.ListCheckouts(ctx); return err },
		"reindex":            func() error { _, err := s.Reindex(ctx); return err },
		"sync":               func() error { _, err := s.Sync(ctx); return err },
		"settings":           func() error { _, err := s.ReadSettings(ctx, "scratch"); return err },
		"set":                func() error { _, err := s.ChangeSettings(ctx, "scratch", func(*StoreSettings) {}); return err },
	} {
		p := wantCode(t, op(), "UPGRADE_REQUIRED", 78)
		if detail(p, "state_version") != "2" || detail(p, "supported_version") != "1" {
			t.Errorf("%s: details = %v", name, p.Details)
		}
		wantHolds(t, "message", p.Message, "this tool or of another one")
		wantHolds(t, "fix", p.Fix, "upgrade this tool")
		if after := snapshot(t, s.layout); !maps.Equal(before, after) {
			t.Fatalf("%s changed the Layout: %v", name, after)
		}
	}
}

func TestMalformedStateVersion(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	for _, content := range []string{"", "one", "0", "-1"} {
		writeFile(t, s.layout.versionFile(), content)
		_, err := s.ListStores(t.Context())
		wantCode(t, err, "CONFIG_INVALID", 78)
	}
}

func TestMigrationRunsOnceInOrderAndResumes(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	var ran []string
	fail := true
	s.migrations = []migration{
		func(context.Context, Layout) error { ran = append(ran, "1"); return nil },
		func(context.Context, Layout) error {
			ran = append(ran, "2")
			if fail {
				return errors.New("interrupted")
			}
			return nil
		},
	}
	if _, err := s.ListStores(t.Context()); err == nil || !strings.Contains(err.Error(), "from version 2") {
		t.Fatalf("error = %v, want the failed step", err)
	}
	fail = false
	for range 2 {
		if _, err := s.ListStores(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(ran, ","); got != "1,2,2" {
		t.Errorf("steps ran %s, want 1,2,2", got)
	}
	older := openStores(t, s.layout, Settings{})
	older.migrations = s.migrations[:1]
	_, err := older.ListStores(t.Context())
	if p := wantCode(t, err, "UPGRADE_REQUIRED", 78); detail(p, "state_version") != "3" {
		t.Errorf("details = %v, want state version 3", p.Details)
	}
}

// The marker can turn newer while an operation waits for the Layout lock.
func TestVersionIsReadAgainUnderTheLock(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	initStore(t, s, "scratch", "")
	held, err := filelock.Acquire(t.Context(), s.layout.layoutLock())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Get(t.Context(), Input{Text: "scratch:a"})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Get finished without the Layout lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	writeNewerState(t, s)
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	wantCode(t, <-done, "UPGRADE_REQUIRED", 78)
	if exists(t, s.layout.indexFile()) {
		t.Error("the index was opened")
	}
}

func TestNewerIndexSchema(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	initStore(t, s, "scratch", "")
	// Only the header matters: user_version is the big-endian word at 60.
	if _, err := s.Search(t.Context(), SearchRequest{Terms: "x"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.layout.indexFile(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0, 0, 0, 99}, 60); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.layout.indexFile())
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Get(t.Context(), Input{Text: "scratch:a"})
	if p := wantCode(t, err, "UPGRADE_REQUIRED", 78); len(p.Details) != 0 {
		t.Errorf("details = %v, want none", p.Details)
	}
	if after, err := os.ReadFile(s.layout.indexFile()); err != nil || string(after) != string(before) {
		t.Errorf("the index file changed, or %v", err)
	}
}

func TestDeadlineBoundsTheLockWaits(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	for _, path := range []string{s.layout.layoutLock(), s.layout.repoLock(st.repoKey)} {
		held, err := filelock.Acquire(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		if _, err := s.Get(ctx, Input{Text: "scratch:a"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Get with %s held = %v, want the deadline", filepath.Base(path), err)
		}
		cancel()
		if err := held.Release(); err != nil {
			t.Fatal(err)
		}
	}
}

// openUnbuilt opens the index, with the store's partition emptied so that the
// next read builds it.
func openUnbuilt(t *testing.T, s *Stores, st Store) *docindex.Index {
	t.Helper()
	index, err := docindex.Open(t.Context(), s.layout.indexFile())
	if err == nil {
		err = index.Forget(t.Context(), st.Key)
	}
	if err != nil {
		t.Fatal(err)
	}
	return index
}

func TestUnwritableStateIsCoded(t *testing.T) {
	t.Parallel()
	remove := func(t *testing.T, p string) {
		t.Helper()
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		// change returns the path the message names, and the one to make writable.
		change func(t *testing.T, s *Stores, st Store) (at, mend string)
	}{
		"everything": {func(t *testing.T, s *Stores, st Store) (string, string) {
			l := s.layout
			writeFile(t, l.versionFile(), "1\n")
			for _, file := range []string{l.layoutLock(), l.repoLock(st.repoKey), l.indexFile(), l.versionFile()} {
				chmod(t, file, 0o400)
			}
			chmod(t, l.locksDir(), 0o500)
			chmod(t, l.State, 0o500)
			return l.layoutLock(), l.State
		}},
		"layout lock": {func(t *testing.T, s *Stores, _ Store) (string, string) {
			p := s.layout.layoutLock()
			chmod(t, p, 0o400)
			return p, p
		}},
		"store lock": {func(t *testing.T, s *Stores, st Store) (string, string) {
			p := s.layout.repoLock(st.repoKey)
			chmod(t, p, 0o400)
			return p, p
		}},
		"lock to create": {func(t *testing.T, s *Stores, st Store) (string, string) {
			remove(t, s.layout.repoLock(st.repoKey))
			chmod(t, s.layout.locksDir(), 0o500)
			return s.layout.locksDir(), s.layout.locksDir()
		}},
		"locks directory to create": {func(t *testing.T, s *Stores, _ Store) (string, string) {
			remove(t, s.layout.locksDir())
			chmod(t, s.layout.State, 0o500)
			return s.layout.State, s.layout.State
		}},
		"version to record": {func(t *testing.T, s *Stores, _ Store) (string, string) {
			s.migrations = []migration{func(context.Context, Layout) error { return nil }}
			chmod(t, s.layout.State, 0o500)
			return s.layout.State, s.layout.State
		}},
		"directory of another user": {func(t *testing.T, s *Stores, _ Store) (string, string) {
			chmod(t, s.layout.State, 0)
			return s.layout.State, s.layout.State
		}},
		"index to open": {func(t *testing.T, s *Stores, _ Store) (string, string) {
			chmod(t, s.layout.State, 0o500)
			return s.layout.State, s.layout.State
		}},
		"index to create": {func(t *testing.T, s *Stores, _ Store) (string, string) {
			remove(t, s.layout.indexFile())
			chmod(t, s.layout.State, 0o500)
			return s.layout.State, s.layout.State
		}},
		"index to reset": {func(t *testing.T, s *Stores, _ Store) (string, string) {
			corruptIndex(t, s, 0)
			chmod(t, s.layout.State, 0o500)
			return s.layout.State, s.layout.State
		}},
		"index to update": {func(t *testing.T, s *Stores, st Store) (string, string) {
			if err := openUnbuilt(t, s, st).Close(); err != nil {
				t.Fatal(err)
			}
			p := s.layout.indexFile()
			chmod(t, p, 0o400)
			return p, p
		}},
		// SQLite replaces a side file that no other process uses, so the index is
		// held open.
		"index side file": {func(t *testing.T, s *Stores, st Store) (string, string) {
			index := openUnbuilt(t, s, st)
			t.Cleanup(func() { _ = index.Close() })
			p := docindex.SideFiles(s.layout.indexFile())[0]
			chmod(t, p, 0o400)
			return p, p
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onEachBackend(t, func(t *testing.T, b *backend) {
				s, st := b.doctorStore(t, docformat.PolicyExclusive)
				at, mend := tc.change(t, s, st)
				_, getErr := s.Get(t.Context(), Input{Text: "plan"})
				_, searchErr := s.Search(t.Context(), SearchRequest{Terms: "plan"})
				for op, err := range map[string]error{"get": getErr, "search": searchErr} {
					p := wantCode(t, err, "STATE_UNWRITABLE", 78)
					wantHolds(t, op+" message", p.Message, "cannot write "+at+",")
					wantHolds(t, op+" fix", p.Fix, "make "+mend+" writable", "sandbox")
				}
				if h := doctorOf(t, s); !slices.ContainsFunc(h.Machine, func(r CheckResult) bool {
					return r.Code == "STATE_UNWRITABLE" && strings.Contains(r.Problem, "cannot write "+at+",")
				}) {
					t.Errorf("doctor does not report %s: %+v", at, h.Machine)
				}
			})
		})
	}
}

func TestForgetWithAnUnwritableIndexIsCoded(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		s, st := b.doctorStore(t, docformat.PolicyExclusive)
		index := s.layout.indexFile()
		chmod(t, index, 0o400)
		_, err := s.Forget(t.Context(), st.Name)
		p := wantCode(t, err, "STATE_UNWRITABLE", 78)
		wantHolds(t, "message", p.Message, "cannot write "+index+",")
		wantHolds(t, "fix", p.Fix, "make "+index+" writable", "sandbox")
	})
}

// Within one process SQLite shares its handle on the -shm file, so a read here
// cannot meet one that it may not write.
func TestIndexErrorNamesTheFileRefused(t *testing.T) {
	t.Parallel()
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	for _, side := range docindex.SideFiles(s.layout.indexFile()) {
		writeFile(t, side, "")
		chmod(t, side, 0o400)
		p := wantCode(t, s.indexErr(t.Context(), errors.New("readonly database")), "STATE_UNWRITABLE", 78)
		wantHolds(t, "message", p.Message, "cannot write "+side+",")
		if err := os.Remove(side); err != nil {
			t.Fatal(err)
		}
	}
}

// A build also reads the store's repository, whose failure is not the index's.
func TestCodedFailureOfABuildKeepsItsCode(t *testing.T) {
	t.Parallel()
	s, _ := doctorStore(t, docformat.PolicyExclusive)
	chmod(t, s.layout.indexFile(), 0o400)
	unreadable := CodeStoreUnreadable.New("no repository", "restore it")
	if err := s.indexErr(t.Context(), unreadable); !hasCode(err, CodeStoreUnreadable) {
		t.Errorf("error = %v, want it unchanged", err)
	}
}

func TestMissingStateDirectoryIsAskedForItself(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	state := s.layout.State
	if err := os.RemoveAll(state); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(state)
	chmod(t, parent, 0o500)
	_, err := s.ListStores(t.Context())
	p := wantCode(t, err, "STATE_UNWRITABLE", 78)
	r := resultOf(t, doctorOf(t, s), "STATE_UNWRITABLE")
	for what, got := range map[string][2]string{"read": {p.Message, p.Fix}, "doctor": {r.Problem, r.Fix}} {
		wantHolds(t, what+" problem", got[0], "cannot create "+state+",", "cannot write "+parent+":")
		wantHolds(t, what+" fix", got[1], "create "+state+", writable", "sandbox")
		if strings.Contains(got[1], "make "+parent) {
			t.Errorf("%s fix = %q, which asks for the parent", what, got[1])
		}
	}
}

// A sandbox can refuse a write to a path whose modes allow it, which a test
// cannot provoke, so the refusal is given to stateErr.
func TestRefusalOfAPathJudgedWritable(t *testing.T) {
	t.Parallel()
	refusal := func(p string) error {
		return fmt.Errorf("docstore: %w", &fs.PathError{Op: "open", Path: p, Err: syscall.EACCES})
	}
	t.Run("state directory present", func(t *testing.T) {
		s, _ := doctorStore(t, docformat.PolicyExclusive)
		lock := s.layout.layoutLock()
		refused := refusal(lock)
		err := s.stateErr(t.Context(), lock, refused)
		p := wantCode(t, err, "STATE_UNWRITABLE", 78)
		wantHolds(t, "message", p.Message, "cannot write "+lock+",")
		wantHolds(t, "fix", p.Fix, "make "+s.layout.State+" writable", "sandbox")
		if !errors.Is(err, refused) {
			t.Errorf("error = %v, which lost its cause", err)
		}
	})
	t.Run("state directory absent", func(t *testing.T) {
		s := newStores(t)
		state := s.layout.State
		if err := os.RemoveAll(state); err != nil {
			t.Fatal(err)
		}
		parent := filepath.Dir(state)
		p := wantCode(t, s.stateErr(t.Context(), s.layout.layoutLock(), refusal(state)), "STATE_UNWRITABLE", 78)
		wantHolds(t, "message", p.Message, "cannot create "+state+",", "cannot write "+parent+":")
		wantHolds(t, "fix", p.Fix, "create "+state+", writable", "sandbox")
		if strings.Contains(p.Fix, "make "+parent) {
			t.Errorf("fix = %q, which asks for the parent", p.Fix)
		}
	})
}

// A read-only filesystem needs a mount to provoke, so its error is judged here.
func TestWriteRefused(t *testing.T) {
	t.Parallel()
	for cause, want := range map[error]bool{
		syscall.EROFS: true, syscall.EACCES: true, syscall.ENOSPC: false, syscall.ENOTDIR: false,
	} {
		if got := writeRefused(&fs.PathError{Op: "open", Path: "lock", Err: cause}); got != want {
			t.Errorf("writeRefused(%v) = %t, want %t", cause, got, want)
		}
	}
}

func TestOtherStateFailuresKeepTheirError(t *testing.T) {
	t.Parallel()
	t.Run("ended context", func(t *testing.T) {
		s, _ := doctorStore(t, docformat.PolicyExclusive)
		chmod(t, s.layout.layoutLock(), 0o400)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := s.Get(ctx, Input{Text: "plan"})
		if !errors.Is(err, context.Canceled) || hasCode(err, CodeStateUnwritable) {
			t.Errorf("error = %v, want the cancellation alone", err)
		}
	})
	t.Run("version file that alone is unreadable", func(t *testing.T) {
		s, _ := doctorStore(t, docformat.PolicyExclusive)
		writeFile(t, s.layout.versionFile(), "1\n")
		chmod(t, s.layout.versionFile(), 0)
		_, err := s.Get(t.Context(), Input{Text: "plan"})
		if !errors.Is(err, fs.ErrPermission) || fault.Payload(err).Code != "UNKNOWN" {
			t.Errorf("error = %v, want the uncoded refusal", err)
		}
	})
	t.Run("file in place of the locks directory", func(t *testing.T) {
		s, _ := doctorStore(t, docformat.PolicyExclusive)
		if err := os.RemoveAll(s.layout.locksDir()); err != nil {
			t.Fatal(err)
		}
		writeFile(t, s.layout.locksDir(), "")
		_, err := s.Get(t.Context(), Input{Text: "plan"})
		if _, isPath := errors.AsType[*fs.PathError](err); !isPath || fault.Payload(err).Code != "UNKNOWN" {
			t.Errorf("error = %v, want the uncoded path error", err)
		}
	})
}

func TestDefaultLayout(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	env := xdg.Env{HomeDir: func() (string, error) { return home, nil }}
	got, err := DefaultLayout(env)
	if err != nil {
		t.Fatal(err)
	}
	want := Layout{
		Config:    filepath.Join(home, ".config", "docstore"),
		Data:      filepath.Join(home, ".local", "share", "docstore"),
		State:     filepath.Join(home, ".local", "state", "docstore"),
		Cache:     filepath.Join(home, ".cache", "docstore"),
		AgentRoot: filepath.Join(home, ".agents", "p3bot", "docstore"),
	}
	if got != want {
		t.Errorf("DefaultLayout = %+v, want %+v", got, want)
	}
	_, err = DefaultLayout(xdg.Env{})
	wantCode(t, err, "CONFIG_INVALID", 78)
	if file := got.registryFile(); file != filepath.Join(home, ".config", "docstore", "registry.cue") {
		t.Errorf("registry file = %s", file)
	}
}

func TestNewRefusesARelativeLayout(t *testing.T) {
	t.Parallel()
	l := testLayout(t)
	l.State = "state"
	if _, err := New(Options{Kind: testKind, Layout: l}); err == nil {
		t.Error("New accepted a relative state directory")
	}
}

func TestGitUnavailable(t *testing.T) {
	t.Parallel()
	gittest.Hermetic(t)
	s, err := New(Options{Kind: testKind, Layout: testLayout(t), Settings: Settings{Identity: testIdentity}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.InitLocal(t.Context(), NewLocalStore{Name: "scratch"})
	wantCode(t, err, "GIT_UNAVAILABLE", 78)
	if entries, err := os.ReadDir(s.layout.reposDir()); err != nil || len(entries) != 0 {
		t.Errorf("repositories left behind: %v, %v", entries, err)
	}
}
