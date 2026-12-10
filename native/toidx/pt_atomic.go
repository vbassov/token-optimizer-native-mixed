package main

// pt_atomic.go: the one atomic file write. Data goes to a temp sibling of the
// target, named .<base>.<pid>.<8 hex>.tmp (the leftover sweep knows the
// pattern, fl_leftovers_windows.go), and is renamed over the target.
//
// On Windows a rename over a file fails while another process has the target
// open without FILE_SHARE_DELETE (Go's os.Open and os.ReadFile, most other
// programs, scanners). The rename is retried on sharing and access errors for
// at most ptAtomicReplaceWait, so a reader that holds the file for a moment no
// longer drops the write. Readers of files written here should open them with
// openFileShared / readFileShared (pt_atomic_windows.go), which never blocks
// the rename. The temp file is removed on every failure path.

import (
	"errors"
	"io/fs"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	ptAtomicReplaceWait = 150 * time.Millisecond // total wait for a busy target
	ptAtomicReplaceStep = 5 * time.Millisecond
)

// ptAtomicTempName is the temp sibling of path for this process.
func ptAtomicTempName(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+strconv.Itoa(os.Getpid())+"."+ptTokenHex(4)+".tmp")
}

// writeFileAtomic writes data to path through a temp sibling (created with
// perm) and a retried rename. No fsync: the caller's crash window is the same
// as a plain write's, and a hook does not pay for a flush.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	return ptAtomicWrite(path, data, perm, ptSyncNone)
}

// writeFileAtomicSync is writeFileAtomic with an fsync of the temp file before
// the rename, for the sites that synced before; a failed fsync fails the write.
func writeFileAtomicSync(path string, data []byte, perm os.FileMode) error {
	return ptAtomicWrite(path, data, perm, ptSyncStrict)
}

// writeFileAtomicSyncLoose is writeFileAtomicSync for the sites that ignored a
// failed fsync (`_ = tmp.Sync()`): some virtual and network file systems
// refuse FlushFileBuffers, and the write must still land there.
func writeFileAtomicSyncLoose(path string, data []byte, perm os.FileMode) error {
	return ptAtomicWrite(path, data, perm, ptSyncLoose)
}

// writeStringAtomic is writeFileAtomic for text (no newline conversion).
func writeStringAtomic(path, text string, perm os.FileMode) error {
	return ptAtomicWrite(path, []byte(text), perm, ptSyncNone)
}

// ptSyncMode is whether ptAtomicWrite fsyncs the temp file, and whether a
// failed fsync fails the write.
type ptSyncMode int

const (
	ptSyncNone ptSyncMode = iota
	ptSyncStrict
	ptSyncLoose
)

func ptAtomicWrite(path string, data []byte, perm os.FileMode, sync ptSyncMode) error {
	return writeFileAtomicVia(path, func() string { return ptAtomicTempName(path) }, data, perm, sync)
}

// writeFileAtomicVia is the atomic write with the temp file named by tmpName
// (called again on a name clash), for the sites whose temp name a sweeper
// knows (.checkpoint-*.md, .context-reset-*.tmp, ...) or whose temp must stay
// outside the target's folder (a queue folder its reader lists). The temp is
// created exclusively with perm, written, synced per sync, closed and
// replaced over path with replaceFile's retry; it is removed on every failure.
func writeFileAtomicVia(path string, tmpName func() string, data []byte, perm os.FileMode, sync ptSyncMode) error {
	var (
		f   *os.File
		tmp string
		err error
	)
	for range 3 { // a name clash needs the same pid and 32 random bits
		tmp = tmpName()
		if f, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm); !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil && sync != ptSyncNone {
		if serr := f.Sync(); sync == ptSyncStrict {
			werr = serr
		}
	}
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = replaceFile(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

// tempNameLike is os.CreateTemp's naming for dir and pattern: the last "*"
// (or the end) replaced by a random decimal number.
func tempNameLike(dir, pattern string) func() string {
	prefix, suffix := pattern, ""
	if i := strings.LastIndexByte(pattern, '*'); i >= 0 {
		prefix, suffix = pattern[:i], pattern[i+1:]
	}
	return func() string {
		return filepath.Join(dir, prefix+strconv.FormatUint(uint64(mrand.Uint32()), 10)+suffix)
	}
}

// replaceFile renames src over dst (ptRenameReplace: POSIX semantics on
// Windows), retried while dst (or src) is held by another process: sharing,
// lock and access-denied errors, for at most ptAtomicReplaceWait. Any other
// error returns at once.
func replaceFile(src, dst string) error {
	return replaceFileIf(src, dst, nil)
}

// errReplaceTargetChanged: replaceFileIf's check failed, dst was left alone.
var errReplaceTargetChanged = errors.New("replace target changed")

// replaceFileIf is replaceFile for a target another program may write (the
// user's settings.json): check runs before every attempt, the first one
// included, and when it reports false the replace stops with
// errReplaceTargetChanged, so a retry never lands stale content on top of a
// concurrent write. A nil check always passes.
func replaceFileIf(src, dst string, check func() bool) error {
	stop := time.Now().Add(ptAtomicReplaceWait)
	for {
		if check != nil && !check() {
			return errReplaceTargetChanged
		}
		err := ptRenameReplace(src, dst)
		if err == nil || !ptPermissionError(err) || !time.Now().Before(stop) {
			return err
		}
		time.Sleep(min(ptAtomicReplaceStep, time.Until(stop)))
	}
}

// ptAtomicTempRe matches the temp names ptAtomicTempName makes.
var ptAtomicTempRe = lazyRe(`^\..+\.[0-9]+\.[0-9a-f]{8}\.tmp$`)

// isAtomicTempName reports whether name is a writeFileAtomic temp file.
func isAtomicTempName(name string) bool {
	return strings.HasSuffix(name, ".tmp") && ptAtomicTempRe().MatchString(name)
}
