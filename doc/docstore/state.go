package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/clikit/xdg"
)

// migration moves a Layout's state from one format version to the next. It
// runs under the Layout lock, and again if it was interrupted, so a second run
// must finish what the first began.
type migration func(ctx context.Context, l Layout) error

// stateMigrations returns the steps from the first state format version to this
// binary's, in order. The version this binary supports is one more than their
// number. It covers the registry, every record under State, and the index
// schema: a change to any of them adds a step, which for the index does
// nothing, since docindex recreates an older schema itself.
func stateMigrations() []migration {
	return []migration{
		// Version 2 adds each hosted store's sync record, which a binary of
		// version 1 would ignore, and so hide this machine's own writes.
		func(context.Context, Layout) error { return nil },
		// Version 3 adds the host's id of a hosted store's repository to its
		// registry entry, which a binary of version 2 refuses as an unknown field.
		// An entry with none takes the id at the store's next sync, since a
		// migration holds the Layout lock and so cannot ask the host.
		func(context.Context, Layout) error { return nil },
		// Version 4 adds the names of the staged fields to a checkout record, which
		// a binary of version 3 would drop from a record it saves. A record with
		// none keeps none, since a hosted clone can lack the row they come from.
		func(context.Context, Layout) error { return nil },
	}
}

func (s *Stores) supportedVersion() int { return len(s.migrations) + 1 }

// stateVersion reads the Layout's state format version, and fails with
// UPGRADE_REQUIRED for one newer than this binary. No marker is the first
// version.
func (s *Stores) stateVersion() (int, error) {
	path := s.layout.versionFile()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("docstore: read state version: %w", err)
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || v < 1 {
		return 0, fault.CodeConfigInvalid.New(
			fmt.Sprintf("the state version file %s does not hold a version number", path),
			"ask the user to restore the file from a backup, or to upgrade this tool")
	}
	if v > s.supportedVersion() {
		return 0, errUpgradeState(v, s.supportedVersion())
	}
	return v, nil
}

// lockLayout takes the Layout lock and brings the state to this binary's
// version. The version is also read before the lock, so that a newer Layout is
// refused without creating a file in it.
func (s *Stores) lockLayout(ctx context.Context) (*filelock.Lock, error) {
	if _, err := s.stateVersion(); err != nil {
		return nil, err
	}
	lock, err := s.lock(ctx, s.layout.layoutLock())
	if err != nil {
		return nil, err
	}
	if err := s.migrate(ctx); err != nil {
		return nil, join(err, lock.Release())
	}
	return lock, nil
}

func (s *Stores) migrate(ctx context.Context) error {
	v, err := s.stateVersion()
	if err != nil {
		return err
	}
	for ; v < s.supportedVersion(); v++ {
		if err := s.migrations[v-1](ctx, s.layout); err != nil {
			return fmt.Errorf("docstore: migrate state from version %d: %w", v, err)
		}
		if err := atomicfile.Write(s.layout.versionFile(), []byte(strconv.Itoa(v+1)+"\n"), 0o600); err != nil {
			return fmt.Errorf("docstore: record state version: %w", err)
		}
	}
	return nil
}

func (s *Stores) lock(ctx context.Context, path string) (*filelock.Lock, error) {
	if err := xdg.Ensure(s.layout.locksDir()); err != nil {
		return nil, fmt.Errorf("docstore: %w", err)
	}
	lock, err := filelock.Acquire(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("docstore: %w", err)
	}
	return lock, nil
}

// lockStore takes a registered store's lock. The Layout lock is always taken
// first: a caller holding a store's lock releases it before lockLayout.
func (s *Stores) lockStore(ctx context.Context, key string) (*filelock.Lock, error) {
	lock, err := s.lock(ctx, s.layout.storeLock(key))
	if err != nil {
		return nil, err
	}
	reg, err := s.readRegistry()
	if err == nil && !reg.has(key) {
		err = errForgotten(key)
	}
	if err != nil {
		return nil, join(err, lock.Release())
	}
	return lock, nil
}
