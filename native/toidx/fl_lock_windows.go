//go:build windows

package main

// fl_lock_windows.go: the flush singleton, _measure/session_flush_lock.py.
//
// acquire(facade, 120): the OS lock on byte 0 of
// <snapshot>/.session-end-flush.guard (hook_provenance._acquire(path, 0):
// msvcrt.locking(fd, LK_NBLCK, 1), held until release), then the marker
// directory <snapshot>/.session-end-flush.lock with an "owner" file
// "<pid> <uuid4 hex>". An existing marker is taken over when its owner pid is
// gone (lease_candidate_cleanup.owner_is_gone) or, without an owner file, when
// it is older than 120 s. Every OSError / UnicodeError means "not acquired".

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

type flLock struct {
	f      *os.File
	marker string
	owner  string
}

// flAcquireLock returns the held lock, nil when Python's acquire returns None,
// or unsure != "" when this port cannot tell what Python would do (nothing
// has been written then besides the guard file, which Python creates too).
func flAcquireLock(root string, maxAge float64) (l *flLock, unsure string) {
	if os.MkdirAll(root, 0o777) != nil {
		return nil, ""
	}
	f := flGuard(filepath.Join(root, ".session-end-flush.guard"))
	if f == nil {
		return nil, ""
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
			return nil, "" // an OSError other than FileExistsError
		}
		ownerPath := filepath.Join(marker, "owner")
		if _, serr := os.Stat(ownerPath); serr == nil {
			raw, rerr := os.ReadFile(ownerPath)
			if rerr != nil || !ptQASCII(string(raw)) {
				return nil, "" // OSError / UnicodeError
			}
			fields := flSplitASCII(string(raw))
			if len(fields) != 2 || !flDigits(fields[0]) || len(fields[1]) != 32 || !flLowerHex(fields[1]) {
				return nil, ""
			}
			pid, perr := strconv.ParseInt(fields[0], 10, 64)
			if perr != nil || pid > 0xFFFFFFFF {
				return nil, "owner pid beyond a DWORD" // ctypes' conversion of a huge pid is not pinned
			}
			if !prrOwnerIsGone(pid) {
				return nil, ""
			}
			if ssDmn2Unlink(ownerPath) != nil {
				return nil, ""
			}
		} else if os.IsNotExist(serr) {
			st, err := os.Stat(marker)
			if err != nil {
				return nil, ""
			}
			if ptNow()-float64(st.ModTime().UnixNano())/1e9 <= maxAge {
				return nil, ""
			}
		} else {
			return nil, "owner file that cannot be stat'ed" // Path.exists() may raise or say False
		}
		if ssDmn2Rmdir(marker) != nil {
			return nil, ""
		}
		if os.Mkdir(marker, 0o700) != nil {
			return nil, ""
		}
	}
	owner := strconv.Itoa(os.Getpid()) + " " + ptUUID4Hex()
	if os.WriteFile(filepath.Join(marker, "owner"), []byte(owner), 0o666) != nil {
		return nil, ""
	}
	held = true
	return &flLock{f: f, marker: marker, owner: owner}, ""
}

// release is _Handle.close(): the marker goes only while it is still ours.
func (l *flLock) release() {
	if l == nil || l.f == nil {
		return
	}
	ownerPath := filepath.Join(l.marker, "owner")
	if raw, err := os.ReadFile(ownerPath); err == nil && ptQASCII(string(raw)) && flUniversalNewlines(string(raw)) == l.owner {
		if ssDmn2Unlink(ownerPath) == nil {
			_ = ssDmn2Rmdir(l.marker)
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

// flSplitASCII is str.split() for ASCII text (whitespace: \t \n \v \f \r,
// space and \x1c-\x1f).
func flSplitASCII(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || (r >= '\t' && r <= '\r') || (r >= 0x1c && r <= 0x1f)
	})
}

func flDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func flLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// flUniversalNewlines is what text-mode reading does to line ends.
func flUniversalNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
