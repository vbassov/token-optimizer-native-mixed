package hookmisc

// fl_tsindex_windows.go: the flush step that keeps transcript-index.db
// bounded (audit D9/E5). The index stores the records of every transcript
// over LARGE_BYTES and never dropped a row, so it held every large
// transcript Claude Code had since deleted (its cleanupPeriodDays): on the
// bench data 229 of 335 MB of records belonged to files that no longer exist.
//
// Once a day the step deletes the rows (files + records) of transcripts that
// are gone, and records no files row owns, then gives the space back: one
// VACUUM that also switches the file to incremental auto-vacuum, later prunes
// free their pages in short incremental steps.
//
// Rows of transcripts that still exist are never touched, however old: collect
// and the dashboard read a missing row as "not fully indexed" and would count
// such a transcript again from the start of a fresh index.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

const (
	flTSIndexMarker     = ".transcript-index-prune" // daily, like the leftovers sweep
	flTSIndexBudget     = 5 * time.Second           // the deletes
	flTSVacuumMargin    = 2 * time.Second           // the VACUUM may use the flush budget left, less this
	flTSVacuumMinFree   = 32 << 20                  // free bytes worth giving back
	flTSVacuumBytesPerS = 15 << 20                  // a conservative VACUUM rate (bench: 135 MB in 6.5 s)
	flTSIncrementalStep = (8 << 20) / 4096          // pages per incremental_vacuum step
)

// transcriptIndex is the flush step; errors are swallowed.
func (c *flCtx) transcriptIndex() {
	flSwallow(func() {
		now := time.Now()
		stop, vacuumStop := now.Add(flTSIndexBudget), now.Add(30*time.Second)
		if !c.end.IsZero() {
			vacuumStop = c.end.Add(-flTSVacuumMargin)
			if vacuumStop.Before(stop) {
				stop = vacuumStop
			}
		}
		if c.snap == "" || !platform.PgIsRealDir(c.snap) || !flLeftoversDue(filepath.Join(c.snap, flTSIndexMarker), now) {
			return
		}
		flPruneTranscriptIndex(filepath.Join(c.snap, "transcript-index.db"), stop, vacuumStop)
	})
}

// flTSGone: the transcript at path no longer exists, and the project folders
// around it still do (an unmounted or moved tree is not a deleted file).
func flTSGone(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	st, err := os.Stat(filepath.Dir(filepath.Dir(path)))
	return err == nil && st.IsDir()
}

// flPruneTranscriptIndex deletes the index rows of transcripts that are gone
// and orphan records until stop, then frees the space if that fits before
// vacuumStop. It returns the paths removed.
func flPruneTranscriptIndex(dbPath string, stop, vacuumStop time.Time) int {
	if !platform.IsFileFollow(dbPath) {
		return 0
	}
	db, err := platform.SQLConnect(dbPath, 100*time.Millisecond, false)
	if err != nil {
		return 0
	}
	defer db.Close()
	rows, err := db.Query("SELECT path FROM files UNION SELECT DISTINCT path FROM records WHERE path NOT IN (SELECT path FROM files)")
	if err != nil {
		return 0
	}
	removed := 0
	for _, r := range rows {
		if !time.Now().Before(stop) {
			break
		}
		path, ok := r[0].(string)
		if !ok {
			continue
		}
		owned, err := db.QueryRow("SELECT 1 FROM files WHERE path=?", path)
		if err != nil {
			continue
		}
		if owned != nil && !flTSGone(path) {
			continue
		}
		if flTSDeletePath(db, path, owned != nil) {
			removed++
			quality.ColTSMemoMu.Lock()
			delete(quality.ColTSMemo, path)
			quality.ColTSMemoMu.Unlock()
		}
	}
	flTSReclaim(db, vacuumStop)
	return removed
}

// flTSDeletePath deletes path's rows in one write transaction, checking again
// inside it that the transcript is still gone (owned) or the records still
// have no files row (orphan).
func flTSDeletePath(db *platform.SQLDB, path string, owned bool) bool {
	if err := db.Begin("BEGIN IMMEDIATE"); err != nil {
		return false
	}
	row, err := db.QueryRow("SELECT 1 FROM files WHERE path=?", path)
	if err != nil || (row != nil) != owned || (owned && !flTSGone(path)) {
		_ = db.Rollback()
		return false
	}
	if _, err := db.Exec("DELETE FROM records WHERE path=?", path); err != nil {
		_ = db.Rollback()
		return false
	}
	if _, err := db.Exec("DELETE FROM files WHERE path=?", path); err != nil {
		_ = db.Rollback()
		return false
	}
	return db.Commit() == nil
}

// flTSReclaim gives free pages back to the file system: incremental steps
// once the file uses incremental auto-vacuum, else one VACUUM that switches
// it, when there is enough to free and it fits before stop.
func flTSReclaim(db *platform.SQLDB, stop time.Time) {
	pragma := func(q string) int64 {
		row, err := db.QueryRow(q)
		if err != nil || row == nil {
			return -1
		}
		n, _ := platform.SQLColInt(row[0])
		return n
	}
	pageSize, pages, free := pragma("PRAGMA page_size"), pragma("PRAGMA page_count"), pragma("PRAGMA freelist_count")
	if pageSize <= 0 || pages <= 0 || free <= 0 || free*pageSize < flTSVacuumMinFree {
		return
	}
	if pragma("PRAGMA auto_vacuum") == 2 { // INCREMENTAL
		for free > 0 && time.Now().Before(stop) {
			if _, err := db.Exec("PRAGMA incremental_vacuum(" + strconv.Itoa(flTSIncrementalStep) + ")"); err != nil {
				return
			}
			if free = pragma("PRAGMA freelist_count"); free < 0 {
				return
			}
		}
		_, _ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		return
	}
	// VACUUM writes the used pages once (through the WAL). It holds the write
	// lock throughout; readers meanwhile serve what is already indexed
	// (quality.ColTSRecordsPass falls back to a read when the lock is taken).
	need := time.Duration(float64((pages-free)*pageSize) / flTSVacuumBytesPerS * float64(time.Second))
	if time.Now().Add(need).After(stop) {
		return // another day, with a fuller budget
	}
	if db.Script("PRAGMA auto_vacuum=INCREMENTAL") != nil || db.Script("VACUUM") != nil {
		return
	}
	_, _ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
}
