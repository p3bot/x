package docindex

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/p3bot/x/doc/internal/access"
)

// ErrUnwritable is Check's error for an index that this user cannot write. It is
// not opened, because SQLite would leave side files beside it that stay
// unwritable once the index itself is mended.
var ErrUnwritable = errors.New("index is not writable by this user")

// Check reports what is wrong with the index at path, and needs no lock. It is
// ErrFilesystem, ErrUnwritable, ErrNewerSchema, or ErrCorrupt, the last from
// SQLite's full integrity check. Any other error means that the index could not
// be checked. An index that the next Open creates, because it is missing, empty,
// or of an older schema, is nil.
//
// It changes no content, but SQLite may create the index's -wal and -shm files
// and rewrite the -shm file.
func Check(ctx context.Context, path string) error {
	return check(ctx, path, busyTimeout, classifyNonLocal)
}

func check(ctx context.Context, path string, busy time.Duration, classify func(dir string) string) (err error) {
	defer annotate(&err, "check "+path)
	if err := checkFilesystem(path, classify); err != nil {
		return err
	}
	info, statErr := os.Stat(path)
	if errors.Is(statErr, fs.ErrNotExist) || (statErr == nil && info.Size() == 0) {
		return nil
	}
	if err := checkWritable(path); err != nil {
		return fmt.Errorf("%w: %w", ErrUnwritable, err)
	}
	if statErr != nil {
		return statErr
	}
	db, err := connectAs(path, "ro", busy)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	version, err := readVersion(ctx, db)
	if err != nil || version < SchemaVersion {
		return err
	}
	damaged, err := isDamaged(ctx, db)
	if err == nil && damaged {
		return ErrCorrupt
	}
	return err
}

func checkWritable(path string) error {
	if err := access.Dir(filepath.Dir(path)); err != nil {
		return err
	}
	for _, file := range SideFiles(path) {
		if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := access.File(file); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
	}
	return access.File(path)
}

// SideFiles returns the paths of the files that SQLite keeps beside the index at
// path while it is in use.
func SideFiles(path string) []string { return []string{path + "-wal", path + "-shm"} }
