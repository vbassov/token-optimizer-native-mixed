package main

// col_schema_ready.go: _init_trends_db for the other hooks (ups_quality,
// pt_quality_messages, pc_post, ss_quality, ss_compact_restore, ups_resume_*,
// pt_quality_trends), which call ptQEnv.trendsReady() where Python calls it.

import (
	"os"
	"path/filepath"
	"time"
)

// trendsReady leaves trends.db as _init_trends_db() would: nothing to do on a
// current database, a native create/migrate otherwise. False (the caller hands
// off) only when the native init cannot complete.
func (e *ptQEnv) trendsReady() bool {
	return e.trendsCurrent() || colEnsureTrendsReady(e)
}

// colEnsureTrendsReady runs trends._init_trends_db() natively for a hook's
// environment and closes the connection. True when it completed (the database
// is now in the state Python's _init_trends_db leaves); false, never a panic,
// on any hand-off, database error or other inability.
func colEnsureTrendsReady(q *ptQEnv) (ready bool) {
	if q == nil || q.trendsDB == nil {
		return false
	}
	path, ok := q.trendsDB()
	if !ok || path == "" {
		return false
	}
	home, ok := ptHome()
	if !ok {
		return false
	}
	e := &colEnv{
		ptQEnv:     q,
		Home:       home,
		SnapDir:    filepath.Dir(path),
		TrendsPath: path,
		Days:       90,
		Warn:       func(s string) { os.Stderr.WriteString(s) },
		t0:         time.Now(),
	}
	e.CacheRoot = colCacheRoot(e)
	defer func() {
		if r := recover(); r != nil {
			ready = false
		}
		if e.DB != nil {
			e.DB.close()
			e.DB = nil
		}
	}()
	db := colInitTrendsDB(e)
	if err := db.commit(); err != nil {
		return false
	}
	return true
}
