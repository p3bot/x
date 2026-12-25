package docstore

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/internal/gittest"
)

// writeNewerState marks the Layout as written by the next version of this module.
func writeNewerState(t *testing.T, s *Stores) {
	t.Helper()
	writeFile(t, s.layout.versionFile(), strconv.Itoa(s.supportedVersion()+1)+"\n")
}

// A failure means the index schema changed: add a step to stateMigrations and
// raise both numbers here. Version 2 added the sync records, version 3 the
// repository ids of hosted stores, and version 4 the names of staged fields.
func TestStateVersionCoversTheIndexSchema(t *testing.T) {
	const state, schema = 4, 1
	if got := len(stateMigrations()) + 1; got != state || docindex.SchemaVersion != schema {
		t.Errorf("state version %d with index schema %d, want the pair %d and %d", got, docindex.SchemaVersion, state, schema)
	}
}

func TestNewerStateIsRefusedUntouched(t *testing.T) {
	s := newStores(t)
	writeFile(t, s.layout.versionFile(), "7\n")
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
	} {
		p := wantCode(t, op(), "UPGRADE_REQUIRED", 78)
		if detail(p, "state_version") != "7" || detail(p, "supported_version") != "4" {
			t.Errorf("%s: details = %v", name, p.Details)
		}
		if after := snapshot(t, s.layout); !maps.Equal(before, after) {
			t.Fatalf("%s changed the Layout: %v", name, after)
		}
	}
}

func TestMalformedStateVersion(t *testing.T) {
	s := newStores(t)
	for _, content := range []string{"", "one", "0", "-1"} {
		writeFile(t, s.layout.versionFile(), content)
		_, err := s.ListStores(t.Context())
		wantCode(t, err, "CONFIG_INVALID", 78)
	}
}

func TestMigrationRunsOnceInOrderAndResumes(t *testing.T) {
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
	s := newStores(t)
	st := initStore(t, s, "scratch", "")
	for _, path := range []string{s.layout.layoutLock(), s.layout.storeLock(st.Key)} {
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

func TestDefaultLayout(t *testing.T) {
	home := t.TempDir()
	env := xdg.Env{HomeDir: func() (string, error) { return home, nil }}
	got, err := DefaultLayout(env, "tool")
	if err != nil {
		t.Fatal(err)
	}
	want := Layout{
		Config:    filepath.Join(home, ".config", "tool"),
		Data:      filepath.Join(home, ".local", "share", "tool"),
		State:     filepath.Join(home, ".local", "state", "tool"),
		Cache:     filepath.Join(home, ".cache", "tool"),
		AgentRoot: filepath.Join(home, ".agents", "p3bot", "tool"),
	}
	if got != want {
		t.Errorf("DefaultLayout = %+v, want %+v", got, want)
	}
	_, err = DefaultLayout(xdg.Env{}, "tool")
	wantCode(t, err, "CONFIG_INVALID", 78)
	for _, name := range []string{"", "..", "a/b"} {
		if l, err := DefaultLayout(env, name); err == nil {
			t.Errorf("DefaultLayout accepted the name %q as %+v", name, l)
		}
	}
}

func TestNewRefusesARelativeLayout(t *testing.T) {
	l := testLayout(t)
	l.State = "state"
	if _, err := New(Options{Layout: l}); err == nil {
		t.Error("New accepted a relative state directory")
	}
}

func TestGitUnavailable(t *testing.T) {
	gittest.Hermetic(t)
	s, err := New(Options{Layout: testLayout(t), Settings: Settings{Identity: testIdentity}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.InitLocal(t.Context(), NewLocalStore{Name: "scratch"})
	wantCode(t, err, "GIT_UNAVAILABLE", 78)
	if entries, err := os.ReadDir(s.layout.reposDir()); err != nil || len(entries) != 0 {
		t.Errorf("repositories left behind: %v, %v", entries, err)
	}
}
