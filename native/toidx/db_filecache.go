package main

// db_filecache.go: what a dashboard scan extracted from one transcript, kept in
// its own SQLite file (<cache root>/dashboard-cache.db) and served again while
// the transcript keeps the same size and mtime. Each scan stores only what it
// read from the file; anything that depends on the clock or on other files is
// applied when the scan merges the entries, so an entry stays valid until the
// transcript changes. An entry carries its scan's version: changing what a scan
// extracts means bumping it. Entries unused for 30 days are dropped.
//
// The cache is best effort: any SQLite error turns it off for the rest of the
// build, and the scan reads the transcript as if there were no cache.

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"
)

// dbBuildFileCache is the cache of the dashboard build in progress (nil outside
// one): dbBuild opens it once, and scans that have no dbCtx at hand (the
// counted walk) use it through here. One SQLite file instead of a file per
// entry: on Windows each file open costs about 2 ms.
var dbBuildFileCache *dbFileCache

// dbBinaryVersion is the entry version of scans that are not versioned by hand:
// any other build of tokopt reads the file again. ok=false: the binary hash is
// unknown (the compute cache is off), do not cache.
func dbBinaryVersion() (int64, bool) {
	if len(computeBinHash) < 8 {
		return 0, false
	}
	return int64(binary.LittleEndian.Uint64(computeBinHash)), true
}

const (
	dbFileCacheName = "dashboard-cache.db"
	dbFileCacheTTL  = 30 * 24 * time.Hour
)

type dbFileCache struct {
	mu      sync.Mutex // one connection: calls from several goroutines take turns
	c       *sqlite3.Conn
	get     *sqlite3.Stmt
	put     *sqlite3.Stmt
	touch   *sqlite3.Stmt
	now     int64
	writing bool
	noWrite bool // a write transaction could not start: stop trying for this build
}

// dbOpenFileCache opens (creating it when needed) the cache under root; nil when
// root is "" or the database cannot be used.
func dbOpenFileCache(root string) *dbFileCache {
	if root == "" || os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_CACHE") == "0" {
		return nil
	}
	if os.MkdirAll(root, 0o700) != nil {
		return nil
	}
	c, err := sqlite3.OpenFlags(filepath.Join(root, dbFileCacheName), sqlite3.OPEN_READWRITE|sqlite3.OPEN_CREATE)
	if err != nil {
		return nil
	}
	fc := &dbFileCache{c: c, now: time.Now().Unix()}
	ok := c.BusyTimeout(2*time.Second) == nil &&
		c.Exec("PRAGMA journal_mode=WAL") == nil &&
		c.Exec("PRAGMA synchronous=NORMAL") == nil &&
		c.Exec(`CREATE TABLE IF NOT EXISTS entries (
			scan TEXT NOT NULL, path TEXT NOT NULL, version INTEGER NOT NULL,
			size INTEGER NOT NULL, mtime INTEGER NOT NULL, used INTEGER NOT NULL, data BLOB NOT NULL,
			PRIMARY KEY (scan, path)) WITHOUT ROWID`) == nil
	if ok {
		fc.get, _, err = c.Prepare("SELECT version, size, mtime, used, data FROM entries WHERE scan=? AND path=?")
		ok = err == nil
	}
	if ok {
		fc.put, _, err = c.Prepare("INSERT OR REPLACE INTO entries VALUES (?,?,?,?,?,?,?)")
		ok = err == nil
	}
	if ok {
		fc.touch, _, err = c.Prepare("UPDATE entries SET used=? WHERE scan=? AND path=?")
		ok = err == nil
	}
	if !ok {
		fc.close()
		return nil
	}
	return fc
}

// lookup returns the stored entry of path for scan when it was made by this
// version from a file of this size and mtime.
func (fc *dbFileCache) lookup(scan string, version int64, path string, size, mtime int64) ([]byte, bool) {
	if fc == nil {
		return nil, false
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.c == nil {
		return nil, false
	}
	st := fc.get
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
	if fc.now-used > 86400 && fc.begin() {
		// Keep entries in use from being pruned (once a day is enough).
		t := fc.touch
		if t.BindInt64(1, fc.now) == nil && t.BindText(2, scan) == nil && t.BindText(3, path) == nil {
			_ = t.Exec()
		}
		_ = t.Reset()
	}
	return data, true
}

// store keeps data as the entry of path for scan.
func (fc *dbFileCache) store(scan string, version int64, path string, size, mtime int64, data []byte) {
	if fc == nil {
		return
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.c == nil || !fc.begin() {
		return
	}
	st := fc.put
	if st.BindText(1, scan) == nil && st.BindText(2, path) == nil && st.BindInt64(3, version) == nil &&
		st.BindInt64(4, size) == nil && st.BindInt64(5, mtime) == nil && st.BindInt64(6, fc.now) == nil &&
		st.BindBlob(7, data) == nil {
		_ = st.Exec()
	}
	_ = st.Reset()
}

// begin opens the build's one write transaction; false turns writing off.
func (fc *dbFileCache) begin() bool {
	if fc.writing {
		return true
	}
	if fc.noWrite || fc.c.Exec("BEGIN IMMEDIATE") != nil {
		fc.noWrite = true
		return false
	}
	fc.writing = true
	return true
}

// close commits what the build stored, drops entries unused for 30 days and
// closes the database.
func (fc *dbFileCache) close() {
	if fc == nil {
		return
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.c == nil {
		return
	}
	if fc.writing || fc.begin() {
		_ = fc.c.Exec("DELETE FROM entries WHERE used < " + itoa64(fc.now-int64(dbFileCacheTTL/time.Second)))
		if fc.c.Exec("COMMIT") != nil {
			_ = fc.c.Exec("ROLLBACK")
		}
		fc.writing = false
	}
	for _, st := range []*sqlite3.Stmt{fc.get, fc.put, fc.touch} {
		if st != nil {
			_ = st.Close()
		}
	}
	_ = fc.c.Close()
	fc.c = nil
}

// dbFileStat is the size and mtime (ns) a cache entry is keyed on; ok=false for
// a missing file or a directory.
func dbFileStat(path string) (size, mtime int64, ok bool) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return 0, 0, false
	}
	return st.Size(), st.ModTime().UnixNano(), true
}
