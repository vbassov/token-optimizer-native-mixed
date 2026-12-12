package platform

// pt_atomic.go: the one atomic file write. Data goes to a temp sibling of the
// target, named .<base>.<pid>.<8 hex>.tmp (the leftover sweep knows the
// pattern, fl_leftovers_windows.go), and is renamed over the target.
//
// On Windows a rename over a file fails while another process has the target
// open without FILE_SHARE_DELETE (Go's os.Open and os.ReadFile, most other
// programs, scanners). The rename is retried on sharing and access errors for
// at most AtomicReplaceWait, so a reader that holds the file for a moment no
// longer drops the write. Readers of files written here should open them with
// OpenFileShared / ReadFileShared (pt_atomic_windows.go), which never blocks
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	AtomicReplaceWait   = 150 * time.Millisecond // total wait for a busy target
	ptAtomicReplaceStep = 5 * time.Millisecond
)

// AtomicTempName is the temp sibling of path for this process.
func AtomicTempName(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+strconv.Itoa(os.Getpid())+"."+TokenHex(4)+".tmp")
}

// WriteFileAtomic writes data to path through a temp sibling (created with
// perm) and a retried rename. No fsync: the caller's crash window is the same
// as a plain write's, and a hook does not pay for a flush.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	return ptAtomicWrite(path, data, perm, SyncNone)
}

// WriteFileAtomicSync is WriteFileAtomic with an fsync of the temp file before
// the rename, for the sites that synced before; a failed fsync fails the write.
func WriteFileAtomicSync(path string, data []byte, perm os.FileMode) error {
	return ptAtomicWrite(path, data, perm, PtSyncStrict)
}

// WriteFileAtomicSyncLoose is WriteFileAtomicSync for the sites that ignored a
// failed fsync (`_ = tmp.Sync()`): some virtual and network file systems
// refuse FlushFileBuffers, and the write must still land there.
func WriteFileAtomicSyncLoose(path string, data []byte, perm os.FileMode) error {
	return ptAtomicWrite(path, data, perm, PtSyncLoose)
}

// WriteStringAtomic is WriteFileAtomic for text (no newline conversion).
func WriteStringAtomic(path, text string, perm os.FileMode) error {
	return ptAtomicWrite(path, []byte(text), perm, SyncNone)
}

// ptSyncMode is whether ptAtomicWrite fsyncs the temp file, and whether a
// failed fsync fails the write.
type ptSyncMode int

const (
	SyncNone ptSyncMode = iota
	PtSyncStrict
	PtSyncLoose
)

func ptAtomicWrite(path string, data []byte, perm os.FileMode, sync ptSyncMode) error {
	return WriteFileAtomicVia(path, func() string { return AtomicTempName(path) }, data, perm, sync)
}

// WriteFileAtomicVia is the atomic write with the temp file named by tmpName
// (called again on a name clash), for the sites whose temp name a sweeper
// knows (.checkpoint-*.md, .context-reset-*.tmp, ...) or whose temp must stay
// outside the target's folder (a queue folder its reader lists). The temp is
// created exclusively with perm, written, synced per sync, closed and
// replaced over path with ReplaceFile's retry; it is removed on every failure.
func WriteFileAtomicVia(path string, tmpName func() string, data []byte, perm os.FileMode, sync ptSyncMode) error {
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
	if werr == nil && sync != SyncNone {
		if serr := f.Sync(); sync == PtSyncStrict {
			werr = serr
		}
	}
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = ReplaceFile(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

// TempNameLike is os.CreateTemp's naming for dir and pattern: the last "*"
// (or the end) replaced by a random decimal number.
func TempNameLike(dir, pattern string) func() string {
	prefix, suffix := pattern, ""
	if i := strings.LastIndexByte(pattern, '*'); i >= 0 {
		prefix, suffix = pattern[:i], pattern[i+1:]
	}
	return func() string {
		return filepath.Join(dir, prefix+strconv.FormatUint(uint64(mrand.Uint32()), 10)+suffix)
	}
}

// ReplaceFile renames src over dst (ptRenameReplace: POSIX semantics on
// Windows), retried while dst (or src) is held by another process: sharing,
// lock and access-denied errors, for at most AtomicReplaceWait. Any other
// error returns at once.
func ReplaceFile(src, dst string) error {
	return ReplaceFileIf(src, dst, nil)
}

// ErrReplaceTargetChanged: ReplaceFileIf's check failed, dst was left alone.
var ErrReplaceTargetChanged = errors.New("replace target changed")

// ReplaceFileIf is ReplaceFile for a target another program may write (the
// user's settings.json): check runs before every attempt, the first one
// included, and when it reports false the replace stops with
// ErrReplaceTargetChanged, so a retry never lands stale content on top of a
// concurrent write. A nil check always passes.
func ReplaceFileIf(src, dst string, check func() bool) error {
	defer jsonMemoForget(dst) // ReadJSONFile's memo of the target is stale
	stop := time.Now().Add(AtomicReplaceWait)
	for {
		if check != nil && !check() {
			return ErrReplaceTargetChanged
		}
		err := ptRenameReplace(src, dst)
		if err == nil || !ptPermissionError(err) || !time.Now().Before(stop) {
			return err
		}
		time.Sleep(min(ptAtomicReplaceStep, time.Until(stop)))
	}
}

// ptAtomicTempRe matches the temp names AtomicTempName makes.
var ptAtomicTempRe = pyx.LazyRe(`^\..+\.[0-9]+\.[0-9a-f]{8}\.tmp$`)

// IsAtomicTempName reports whether name is a WriteFileAtomic temp file.
func IsAtomicTempName(name string) bool {
	return strings.HasSuffix(name, ".tmp") && ptAtomicTempRe().MatchString(name)
}
