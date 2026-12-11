package ledger

// col_tail_index_windows.go: transcript_stream.needs_resume(path) / status(path)
// (transcript_stream.py:25-65, 157-163): whether a transcript over LARGE_BYTES
// is still only partly in transcript-index.db. It is a read of the index row
// (plus _connect's idempotent CREATE TABLE IF NOT EXISTS), so a large
// transcript that is fully indexed and unchanged no longer hands off; reading
// its records (parse, walk, scan) still does.

import (
	"os"
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// ColTSNeedsResume is transcript_stream.needs_resume(path).
func ColTSNeedsResume(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= transcript.LargeBytes {
		return false
	}
	return ColTSIncomplete(path)
}

// ColTSIncomplete is status(path)["incomplete"]: OSError and sqlite3.Error count as incomplete.
func ColTSIncomplete(path string) bool {
	real, ok := platform.ResolveExisting(path)
	if !ok {
		abs, err := filepath.Abs(path)
		if err != nil {
			return true
		}
		if real, ok = platform.ResolveExisting(abs); !ok {
			return true // stat() of a path that does not resolve raises OSError
		}
	}
	st, err := os.Stat(real)
	if err != nil {
		return true
	}
	idents, ok := quality.ColTSIdentities(real)
	if !ok {
		return true
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		store.ColFail("transcript_index_snapshot_dir")
	}
	if os.MkdirAll(snap, 0o777) != nil {
		return true
	}
	db, err := platform.SqlConnect(filepath.Join(snap, "transcript-index.db"), 100*time.Millisecond, false)
	if err != nil {
		return true
	}
	defer db.Close()
	if db.Script(`
        CREATE TABLE IF NOT EXISTS files(path TEXT PRIMARY KEY, identity TEXT,
          offset INTEGER, size INTEGER, mtime INTEGER, anchor TEXT, skipped INTEGER);
        CREATE TABLE IF NOT EXISTS records(path TEXT, offset INTEGER, data TEXT,
          PRIMARY KEY(path, offset));
    `) != nil {
		return true
	}
	row, err := db.QueryRow("SELECT offset,size,mtime,skipped,identity FROM files WHERE path=?", real)
	if err != nil || row == nil {
		return true
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()
	if !quality.ColCtdEqDB(row[0], size) || !quality.ColCtdEqDB(row[1], size) || !quality.ColCtdEqDB(row[2], mtime) {
		return true
	}
	switch x := row[3].(type) {
	case int64:
		if x > 0 {
			return true
		}
	case float64:
		if x > 0 {
			return true
		}
	default:
		store.ColFail("transcript_index_skipped_type") // None > 0 raises TypeError
	}
	id, isStr := row[4].(string)
	if !isStr {
		return true
	}
	for _, want := range idents {
		if id == want {
			return false
		}
	}
	return true
}
