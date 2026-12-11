//go:build windows

package hookmisc

// fl_lock_windows.go: the flush singleton, _measure/session_flush_lock.py.
//
// The OS lock on byte 0 of <snapshot>/.session-end-flush.guard (LockFileEx,
// fail immediately, held until release) is the exclusion. The marker
// directory <snapshot>/.session-end-flush.lock with an "owner" file
// "<pid> <uuid4 hex>" is still written for readers of the old layout, but it
// no longer decides anything: every flusher since the port takes the guard
// before the marker (Python's did too), so a marker found while the guard is
// held is debris of a run that died. It used to be taken over only when its
// owner pid was gone, and Windows reuses pids: one long-lived process that got
// the dead flusher's pid blocked every flush until it exited.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

type flLock struct {
	f      *os.File
	marker string
	owner  string
}

// flAcquireLock returns the held lock, or nil when another flush holds the
// guard or the marker cannot be (re)made.
func flAcquireLock(root string) *flLock {
	if os.MkdirAll(root, 0o777) != nil {
		return nil
	}
	f := flGuard(filepath.Join(root, ".session-end-flush.guard"))
	if f == nil {
		return nil
	}
	held := false
	defer func() {
		if !held {
			flUnlock(f)
		}
	}()
	marker := filepath.Join(root, ".session-end-flush.lock")
	err := os.Mkdir(marker, 0o700)
	if err != nil {
		if !os.IsExist(err) {
			return nil // an OSError other than FileExistsError
		}
		// The guard is ours: whoever wrote this marker is no longer flushing.
		if err := SsDmn2Unlink(filepath.Join(marker, "owner")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if SsDmn2Rmdir(marker) != nil {
			return nil
		}
		if os.Mkdir(marker, 0o700) != nil {
			return nil
		}
	}
	owner := strconv.Itoa(os.Getpid()) + " " + store.PtUUID4Hex()
	if os.WriteFile(filepath.Join(marker, "owner"), []byte(owner), 0o666) != nil {
		return nil
	}
	held = true
	return &flLock{f: f, marker: marker, owner: owner}
}

// release is _Handle.close(): the marker goes only while it is still ours.
func (l *flLock) release() {
	if l == nil || l.f == nil {
		return
	}
	ownerPath := filepath.Join(l.marker, "owner")
	if raw, err := os.ReadFile(ownerPath); err == nil && pyx.PtQASCII(string(raw)) && flUniversalNewlines(string(raw)) == l.owner {
		if SsDmn2Unlink(ownerPath) == nil {
			_ = SsDmn2Rmdir(l.marker)
		}
	}
	flUnlock(l.f)
	l.f = nil
}

// flGuard is hook_provenance._acquire(path, 0): the open, locked guard file,
// or nil (busy and unusable alike).
func flGuard(path string) *os.File {
	if _, err := os.Lstat(path); err == nil {
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			return nil
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil
	}
	ol := new(windows.Overlapped) // byte 0
	if windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol) != nil {
		_ = f.Close()
		return nil
	}
	return f
}

// flUnlock is _unlock(fd) + os.close(fd).
func flUnlock(f *os.File) {
	ol := new(windows.Overlapped)
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
	_ = f.Close()
}

// flUniversalNewlines is what text-mode reading does to line ends.
func flUniversalNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
