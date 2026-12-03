package filelock

import (
	"errors"

	"golang.org/x/sys/windows"
)

// The locked range is the whole 64-bit offset space from 0, so it covers the
// file whatever its length.
const rangeAll = ^uint32(0)

func tryLockFD(fd uintptr) (bool, error) {
	var ol windows.Overlapped
	err := windows.LockFileEx(windows.Handle(fd),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, rangeAll, rangeAll, &ol)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return false, nil
	default:
		return false, err
	}
}

func unlockFD(fd uintptr) error {
	var ol windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(fd), 0, rangeAll, rangeAll, &ol)
}
