package analytics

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
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/ncruces/go-sqlite3"
)

const (
	DbFileCacheName = "dashboard-cache.db"
	dbFileCacheTTL  = 30 * 24 * time.Hour
)

// DbOpenFileCache opens (creating it when needed) the cache under root; nil when
// root is "" or the database cannot be used.
func DbOpenFileCache(root string) *ledger.DbFileCache {
	if root == "" || os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_CACHE") == "0" {
		return nil
	}
	c := platform.CacheDBOpen(filepath.Join(root, DbFileCacheName), 2*time.Second)
	if c == nil {
		return nil
	}
	fc := &ledger.DbFileCache{C: c, Now: time.Now().Unix()}
	var err error
	ok := c.Exec(`CREATE TABLE IF NOT EXISTS entries (
			scan TEXT NOT NULL, path TEXT NOT NULL, version INTEGER NOT NULL,
			size INTEGER NOT NULL, mtime INTEGER NOT NULL, used INTEGER NOT NULL, data BLOB NOT NULL,
			PRIMARY KEY (scan, path)) WITHOUT ROWID`) == nil
	if ok {
		fc.Get, _, err = c.Prepare("SELECT version, size, mtime, used, data FROM entries WHERE scan=? AND path=?")
		ok = err == nil
	}
	if ok {
		fc.Put, _, err = c.Prepare("INSERT OR REPLACE INTO entries VALUES (?,?,?,?,?,?,?)")
		ok = err == nil
	}
	if ok {
		fc.Touch, _, err = c.Prepare("UPDATE entries SET used=? WHERE scan=? AND path=?")
		ok = err == nil
	}
	if !ok {
		DbFileCacheClose(fc)
		return nil
	}
	return fc
}

// close commits what the build stored, drops entries unused for 30 days and
// closes the database.
func DbFileCacheClose(fc *ledger.DbFileCache) {
	if fc == nil {
		return
	}
	fc.Mu.Lock()
	defer fc.Mu.Unlock()
	if fc.C == nil {
		return
	}
	if fc.Writing || fc.Begin() {
		_ = fc.C.Exec("DELETE FROM entries WHERE used < " + pyx.Itoa64(fc.Now-int64(dbFileCacheTTL/time.Second)))
		if fc.C.Exec("COMMIT") != nil {
			_ = fc.C.Exec("ROLLBACK")
		}
		fc.Writing = false
	}
	for _, st := range []*sqlite3.Stmt{fc.Get, fc.Put, fc.Touch} {
		if st != nil {
			_ = st.Close()
		}
	}
	_ = fc.C.Close()
	fc.C = nil
}
