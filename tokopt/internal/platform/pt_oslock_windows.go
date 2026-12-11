//go:build windows

package platform

// pt_oslock_windows.go: the OS lock for a critical section. An exclusive
// LockFileEx lock on byte 0 of a separate lock file: Windows drops it when the
// holder's handle closes, so a killed holder frees it at once and leaves no
// debris (the 0-byte lock file stays, by design).
//
// The lock file is opened without FILE_SHARE_DELETE, so nobody can delete or
// rename it while any process has it open: every holder and waiter always
// locks the same file. Code must never delete a lock file on purpose.

import (
	"errors"
	mrand "math/rand/v2"
	"time"

	"golang.org/x/sys/windows"
)

// ptOSLock is a held lock; release frees it (a nil lock is a no-op).
type ptOSLock struct{ h windows.Handle }

var errPtOSLockNotRegular = errors.New("lock file is not a regular file")

// PtOSLockTake locks path (created when missing), polling every 4-12 ms until
// wait has passed; wait <= 0 tries once. busy reports another holder still
// there at the end; a nil lock with busy false means the lock file cannot be
// used (not a regular file, cannot be opened or locked).
func PtOSLockTake(path string, wait time.Duration) (l *ptOSLock, busy bool) {
	stop := time.Now().Add(wait)
	var h windows.Handle
	for {
		var err error
		if h, err = ptOSLockOpen(path); err == nil {
			break
		}
		// A sharing violation is another opener that denies write access
		// (a scanner) for a moment: retried like a busy lock.
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, false
		}
		if !time.Now().Before(stop) {
			return nil, true
		}
		ptOSLockPause(stop)
	}
	for {
		err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
		if err == nil {
			return &ptOSLock{h: h}, false
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			_ = windows.CloseHandle(h)
			return nil, false
		}
		if !time.Now().Before(stop) {
			_ = windows.CloseHandle(h)
			return nil, true
		}
		ptOSLockPause(stop)
	}
}

// ptOSLockOpen opens (or creates) the lock file for read and write, sharing
// read and write but not delete. A directory or reparse point is refused.
func ptOSLockOpen(path string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, err
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		_ = windows.CloseHandle(h)
		return 0, err
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		_ = windows.CloseHandle(h)
		return 0, errPtOSLockNotRegular
	}
	return h, nil
}

// ptOSLockPause sleeps 4-12 ms (the lease's poll), never past stop.
func ptOSLockPause(stop time.Time) {
	time.Sleep(min(time.Until(stop), time.Duration((0.004+mrand.Float64()*0.008)*float64(time.Second))))
}

// release unlocks and closes the handle. The lock file stays.
func (l *ptOSLock) Release() {
	if l == nil || l.h == 0 {
		return
	}
	_ = windows.UnlockFileEx(l.h, 0, 1, 0, new(windows.Overlapped))
	_ = windows.CloseHandle(l.h)
	l.h = 0
}
