package filelock

import (
	"errors"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

const (
	lockfileFailImmediately = 0x1
	lockfileExclusiveLock   = 0x2

	errorLockViolation syscall.Errno = 33
)

// The locked range is the whole 64-bit offset space from 0, so it covers the
// file whatever its length.
const rangeAll = ^uint32(0)

func tryLockFD(fd uintptr) (bool, error) {
	var ol syscall.Overlapped
	r, _, err := procLockFileEx.Call(fd,
		lockfileExclusiveLock|lockfileFailImmediately, 0,
		uintptr(rangeAll), uintptr(rangeAll), uintptr(unsafe.Pointer(&ol)))
	if r != 0 {
		return true, nil
	}
	if errors.Is(err, errorLockViolation) {
		return false, nil
	}
	return false, failure(err)
}

func unlockFD(fd uintptr) error {
	var ol syscall.Overlapped
	r, _, err := procUnlockFileEx.Call(fd, 0,
		uintptr(rangeAll), uintptr(rangeAll), uintptr(unsafe.Pointer(&ol)))
	if r != 0 {
		return nil
	}
	return failure(err)
}

// failure returns the error of a failed kernel32 call. A failure that left
// the last error at 0 would otherwise read as "completed successfully".
func failure(err error) error {
	if errno, ok := errors.AsType[syscall.Errno](err); !ok || errno == 0 {
		return syscall.EINVAL
	}
	return err
}
