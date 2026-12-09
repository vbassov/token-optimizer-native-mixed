package main

// cache_db.go: the SQLite setup shared by the cache databases under the cache
// root (dashboard-cache.db, compute-cache.db). Many short tokopt processes
// (hooks, the dashboard build, the daemon) open the same file at once, so each
// database runs in WAL mode (readers never wait for a writer) with
// synchronous=NORMAL (a commit does not wait for the disk) and a busy timeout
// that bounds how long a writer waits for another one. A cache is best effort:
// a caller that gets an error treats it as a miss and skips the store.

import (
	"os"
	"path/filepath"
	"time"

	"github.com/ncruces/go-sqlite3"
)

// cacheDBOpen opens (creating it and its folder when needed) the cache database
// at path; nil when it cannot be used.
func cacheDBOpen(path string, busy time.Duration) *sqlite3.Conn {
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return nil
	}
	c, err := sqlite3.OpenFlags(path, sqlite3.OPEN_READWRITE|sqlite3.OPEN_CREATE)
	if err != nil {
		return nil
	}
	// journal_size_limit: large blobs grow the WAL; a checkpoint cuts it back.
	if c.BusyTimeout(busy) != nil || c.Exec("PRAGMA journal_mode=WAL") != nil ||
		c.Exec("PRAGMA synchronous=NORMAL;PRAGMA journal_size_limit=67108864") != nil {
		_ = c.Close()
		return nil
	}
	return c
}

// cacheDBInt runs a query that returns one integer (0 when it returns no row).
func cacheDBInt(c *sqlite3.Conn, query string) (int64, bool) {
	st, _, err := c.Prepare(query)
	if err != nil {
		return 0, false
	}
	defer func() { _ = st.Close() }()
	if !st.Step() {
		return 0, st.Err() == nil
	}
	return st.ColumnInt64(0), true
}
