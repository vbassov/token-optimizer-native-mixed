//go:build windows

package hookmisc

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// stStateLock takes the keep-warm state lock <dir>/.keepwarm-pauses-v2.lock
// without waiting. held=false covers both "busy" and "storage unusable", which
// mark_ended treats alike. release must be called when held.
func stStateLock(dir string) (held bool, release func()) {
	path := filepath.Join(dir, ".keepwarm-pauses-v2.lock")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return false, nil
	}
	if _, err := os.Lstat(path); err == nil {
		if fst, err := os.Stat(path); err != nil || !fst.Mode().IsRegular() {
			return false, nil // lexists and not a regular file (or not stat-able): unusable
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return false, nil
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return false, nil
	}
	ol := new(windows.Overlapped) // offset 0
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if err != nil {
		_ = f.Close()
		return false, nil
	}
	return true, func() { _ = f.Close() }
}
