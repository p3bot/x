package docindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// Reset deletes a damaged index file with its -wal and -shm files, so that the
// next Open creates an empty one. It first runs SQLite's full integrity check,
// and does nothing when the file passes, since another process has then already
// replaced it, or when there is no file. A check that fails for any reason
// other than damage is returned and nothing is deleted.
//
// An index open elsewhere keeps the deleted file until it is closed, and what
// it writes there is lost. Where the platform refuses to delete an open file,
// as Windows does, Reset returns that error.
//
// The caller holds one lock covering the whole index file while it calls Reset
// and the Open that follows it, as for Open. A per-store lock does not qualify.
func Reset(ctx context.Context, path string) (err error) {
	defer annotate(&err, "reset "+path)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	damaged, err := checkIntegrity(ctx, path)
	if err != nil || !damaged {
		return err
	}
	// The database goes last, so an interrupted Reset still finds it damaged.
	for _, file := range append(SideFiles(path), path) {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func checkIntegrity(ctx context.Context, path string) (damaged bool, err error) {
	db, err := connect(path, busyTimeout)
	if err != nil {
		return false, err
	}
	// Closed before any delete, which Windows refuses on an open file.
	defer func() { err = errors.Join(err, db.Close()) }()
	return isDamaged(ctx, db)
}

func isDamaged(ctx context.Context, db *sql.DB) (bool, error) {
	report, err := collect(ctx, db, scanOne[string], `PRAGMA integrity_check`)
	switch {
	case isCorrupt(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("integrity check: %w", err)
	}
	return len(report) != 1 || report[0] != "ok", nil
}
