package ledger

// db_filecache.go: what a dashboard scan extracted from one transcript, kept in
// its own SQLite file (<cache root>/dashboard-cache.db) and served again while
// the transcript keeps the same size and mtime. Each scan stores only what it
// read from the file; anything that depends on the clock or on other files is
// applied when the scan merges the entries, so an entry stays valid until the
// transcript changes. An entry carries its scan's version (scan_versions.go):
// changing what a scan extracts means bumping it. Entries unused for 30 days
// are dropped.
//
// The cache is best effort: any SQLite error turns it off for the rest of the
// build, and the scan reads the transcript as if there were no cache.

import (
	"os"
	"sync"

	"github.com/ncruces/go-sqlite3"
)

// DbBuildFileCache is the cache of the dashboard build in progress (nil outside
// one): dbBuild opens it once, and scans that have no dbcore.DbCtx at hand (the
// counted walk) use it through here. One SQLite file instead of a file per
// entry: on Windows each file open costs about 2 ms.
var DbBuildFileCache *DbFileCache

type DbFileCache struct {
	Mu      sync.Mutex // one connection: calls from several goroutines take turns
	C       *sqlite3.Conn
	Get     *sqlite3.Stmt
	Put     *sqlite3.Stmt
	Touch   *sqlite3.Stmt
	Now     int64
	Writing bool
	noWrite bool // a write transaction could not start: stop trying for this build
}

// lookup returns the stored entry of path for scan when it was made by this
// version from a file of this size and mtime.
func (fc *DbFileCache) Lookup(scan string, version int64, path string, size, mtime int64) ([]byte, bool) {
	if fc == nil {
		return nil, false
	}
	fc.Mu.Lock()
	defer fc.Mu.Unlock()
	if fc.C == nil {
		return nil, false
	}
	st := fc.Get
	defer func() { _ = st.Reset() }()
	if st.BindText(1, scan) != nil || st.BindText(2, path) != nil || !st.Step() {
		return nil, false
	}
	if st.ColumnInt64(0) != version || st.ColumnInt64(1) != size || st.ColumnInt64(2) != mtime {
		return nil, false
	}
	used := st.ColumnInt64(3)
	data := st.ColumnBlob(4, nil)
	_ = st.Reset()
	if fc.Now-used > 86400 && fc.Begin() {
		// Keep entries in use from being pruned (once a day is enough).
		t := fc.Touch
		if t.BindInt64(1, fc.Now) == nil && t.BindText(2, scan) == nil && t.BindText(3, path) == nil {
			_ = t.Exec()
		}
		_ = t.Reset()
	}
	return data, true
}

// store keeps data as the entry of path for scan.
func (fc *DbFileCache) Store(scan string, version int64, path string, size, mtime int64, data []byte) {
	if fc == nil {
		return
	}
	fc.Mu.Lock()
	defer fc.Mu.Unlock()
	if fc.C == nil || !fc.Begin() {
		return
	}
	st := fc.Put
	if st.BindText(1, scan) == nil && st.BindText(2, path) == nil && st.BindInt64(3, version) == nil &&
		st.BindInt64(4, size) == nil && st.BindInt64(5, mtime) == nil && st.BindInt64(6, fc.Now) == nil &&
		st.BindBlob(7, data) == nil {
		_ = st.Exec()
	}
	_ = st.Reset()
}

// begin opens the build's one write transaction; false turns writing off.
func (fc *DbFileCache) Begin() bool {
	if fc.Writing {
		return true
	}
	if fc.noWrite || fc.C.Exec("BEGIN IMMEDIATE") != nil {
		fc.noWrite = true
		return false
	}
	fc.Writing = true
	return true
}

// DbFileStat is the size and mtime (ns) a cache entry is keyed on; ok=false for
// a missing file or a directory.
func DbFileStat(path string) (size, mtime int64, ok bool) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return 0, 0, false
	}
	return st.Size(), st.ModTime().UnixNano(), true
}
