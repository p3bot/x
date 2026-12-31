package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/p3bot/x/clikit/atomicfile"
	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/clikit/filelock"
	"github.com/p3bot/x/clikit/xdg"
	"github.com/p3bot/x/doc/internal/access"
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
		// Version 5 names a row's directory by the first two characters of its id.
		// A binary of version 4 looks for rows elsewhere, and so would index every
		// document without its metadata.
		func(context.Context, Layout) error { return nil },
		// Version 6 records the kind of each store in the index. A binary of version 5
		// takes every document for markdown, and refuses the kind in a config.cue.
		func(context.Context, Layout) error { return nil },
	}
}

func (s *Stores) supportedVersion() int { return len(s.migrations) + 1 }

// stateVersion reads the Layout's state format version, and fails with
// UPGRADE_REQUIRED for one newer than this binary. No marker is the first
// version.
func (s *Stores) stateVersion(ctx context.Context) (int, error) {
	path := s.layout.versionFile()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 1, nil
	}
	if err != nil {
		// Only the directory is judged: a version file that alone is refused needs
		// to be made readable, not writable.
		return 0, s.judgedStateErr(ctx, s.layout.State, fmt.Errorf("docstore: read state version: %w", err))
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
	if _, err := s.stateVersion(ctx); err != nil {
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
	v, err := s.stateVersion(ctx)
	if err != nil {
		return err
	}
	for ; v < s.supportedVersion(); v++ {
		if err := s.migrations[v-1](ctx, s.layout); err != nil {
			return fmt.Errorf("docstore: migrate state from version %d: %w", v, err)
		}
		if err := atomicfile.Write(s.layout.versionFile(), []byte(strconv.Itoa(v+1)+"\n"), 0o600); err != nil {
			return s.stateErr(ctx, s.layout.versionFile(), fmt.Errorf("docstore: record state version: %w", err))
		}
	}
	return nil
}

func (s *Stores) lock(ctx context.Context, path string) (*filelock.Lock, error) {
	if err := xdg.Ensure(s.layout.locksDir()); err != nil {
		return nil, s.stateErr(ctx, path, fmt.Errorf("docstore: %w", err))
	}
	lock, err := filelock.Acquire(ctx, path)
	if err != nil {
		return nil, s.stateErr(ctx, path, fmt.Errorf("docstore: %w", err))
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

// stateErr is judgedStateErr for a failed write, which is also STATE_UNWRITABLE
// when err is itself a refusal by the operating system: a sandbox can refuse a
// write to a path that is judged writable.
func (s *Stores) stateErr(ctx context.Context, path string, err error) error {
	judged := s.judgedStateErr(ctx, path, err)
	if ctx.Err() != nil || !writeRefused(err) || hasCode(judged, CodeStateUnwritable) {
		return judged
	}
	// The sandbox would refuse the next file too, so the fix names the directory.
	at, mend := path, s.layout.State
	if dir := access.Existing(s.layout.State); isAbove(dir, s.layout.State) {
		at, mend = dir, dir
	}
	return s.layout.errStateUnwritable(at, mend, err).WithCause(err)
}

// judgedStateErr returns err, met in using the state file at path, as
// STATE_UNWRITABLE when this user cannot write that file or the state
// directory, and otherwise unchanged. The state directory as path judges it
// alone. An ended ctx keeps its own error.
func (s *Stores) judgedStateErr(ctx context.Context, path string, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	at, cause := judgeStateFile(path)
	mend := at
	// A user who mends one file only would meet the next, so the fix names the
	// whole directory when it can.
	if dir, dirCause := judgeStateDir(s.layout.State); writeRefused(dirCause) {
		mend = dir
		if !writeRefused(cause) {
			at, cause = dir, dirCause
		}
	}
	if !writeRefused(cause) {
		return err
	}
	return s.layout.errStateUnwritable(at, mend, cause).WithCause(err)
}

// judgeStateFile returns why this user cannot write the file at path, or create
// it while it does not exist, and the path that stops it.
func judgeStateFile(path string) (at string, err error) {
	if at := access.Existing(path); at != path {
		return at, access.Dir(at)
	}
	return path, access.File(path)
}

// judgeStateDir is judgeStateFile for a directory to create files in.
func judgeStateDir(dir string) (at string, err error) {
	at = access.Existing(dir)
	return at, access.Dir(at)
}

func writeRefused(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// errStateUnwritable is the error of a path at that this user cannot write, with
// mend as the path to make writable.
func (l Layout) errStateUnwritable(at, mend string, cause error) *fault.Error {
	problem := fmt.Sprintf("this user cannot write %s, which every read needs: %v", at, cause)
	if isAbove(at, l.State) {
		problem = fmt.Sprintf("this user cannot create %s, which every read needs: cannot write %s: %v", l.State, at, cause)
	}
	return CodeStateUnwritable.New(problem, fixWritableUnder(l.State, mend))
}
