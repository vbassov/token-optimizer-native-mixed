package transcript

// cache_root_windows.go: <snapshot>/tokopt, the folder of the rebuildable
// caches (compute-cache.db, dashboard-cache.db, the detect findings, the
// collect hand-off logs). Older binaries used <snapshot>/<platform.LegacyCacheDirName>.
//
// Moving it keeps the compute cache's projections, which save a cold build;
// nothing in it is needed for correctness, so every failure starts fresh:
//   - CacheRoot moves the old folder into place, once per process, when the
//     new one is absent and the old one is a real directory (a link or a
//     junction is left alone). On Windows a directory rename fails while any
//     file inside is open, so a failed rename means "another process still
//     uses it": the caches start empty in the new folder and rebuild. Two
//     processes racing: one rename wins, the other finds the target there.
//   - CacheRemoveLegacy, called by the dashboard build only, deletes an old
//     folder that is left (the rename failed, or an older binary still running
//     made it again) once nothing under it changed for computeStaleGrace, by
//     renaming it aside first (the same probe) and deleting the renamed copy.
//     Leftover copies of an interrupted delete are swept. Links are never
//     followed.
//
// An older binary that runs meanwhile loses no open database (the rename
// fails) and at worst starts cold in a folder it makes again.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

const (
	cacheDirName = "tokopt"
	// CacheTrashInfix names an old folder renamed aside to be deleted.
	CacheTrashInfix = ".trash-"
)

// cacheMoveTried: snapshot dirs whose old cache folder this process already
// tried to move.
var cacheMoveTried sync.Map

// CacheRoot is <snap>/tokopt (native_index._cache_root()). The first call for
// a snapshot dir moves the old cache folder into place (CacheMoveLegacy).
func CacheRoot(snap string) string {
	if snap != "" {
		if _, tried := cacheMoveTried.LoadOrStore(snap, true); !tried {
			CacheMoveLegacy(snap)
		}
	}
	return filepath.Join(snap, cacheDirName)
}

// CacheMoveLegacy renames <snap>/<platform.LegacyCacheDirName> to <snap>/tokopt when
// tokopt is absent and the old folder is a real directory. True when it moved.
func CacheMoveLegacy(snap string) bool {
	dst := filepath.Join(snap, cacheDirName)
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		return false // there already (or not knowable): nothing to move
	}
	src := filepath.Join(snap, platform.LegacyCacheDirName)
	if !platform.PgIsRealDir(src) {
		return false
	}
	return os.Rename(src, dst) == nil
}

// CacheRemoveLegacy deletes what is left of the old cache folder of snap once
// the new one exists and nothing under the old one changed since
// now-computeStaleGrace. The dashboard build calls it (never a hook).
func CacheRemoveLegacy(snap string, now time.Time) {
	if snap == "" || !platform.PgIsRealDir(snap) {
		return
	}
	cacheSweepTrash(snap)
	old := filepath.Join(snap, platform.LegacyCacheDirName)
	if !platform.PgIsRealDir(filepath.Join(snap, cacheDirName)) || !platform.PgIsRealDir(old) {
		return
	}
	if cacheChangedSince(old, now.Add(-computeStaleGrace)) {
		return // an older binary may still be using it
	}
	trash := old + CacheTrashInfix + strconv.Itoa(os.Getpid())
	if os.Rename(old, trash) != nil {
		return // a file inside is open
	}
	_ = os.RemoveAll(trash)
}

// cacheSweepTrash deletes old folders renamed aside by a delete that did not
// finish (the process ended first).
func cacheSweepTrash(snap string) {
	entries, err := os.ReadDir(snap)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), platform.LegacyCacheDirName+CacheTrashInfix) {
			continue
		}
		if p := filepath.Join(snap, e.Name()); platform.PgIsRealDir(p) {
			_ = os.RemoveAll(p)
		}
	}
}

// cacheChangedSince: dir, or anything under it, was modified after cutoff (or
// could not be read: assume it is in use). The walk does not enter links or
// junctions.
func cacheChangedSince(dir string, cutoff time.Time) bool {
	changed := false
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(cutoff) {
			changed = true
			return filepath.SkipAll
		}
		if d.IsDir() && p != dir && !platform.PgIsRealDir(p) {
			return filepath.SkipDir
		}
		return nil
	})
	return changed || err != nil
}
