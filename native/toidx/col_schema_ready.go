package main

// col_schema_ready.go: _init_trends_db for the other hooks (ups_quality,
// pt_quality_messages, pc_post, ss_quality, ss_compact_restore, ups_resume_*,
// pt_quality_trends), which call ptQEnv.trendsReady() where Python calls it.

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// trendsReady leaves trends.db as _init_trends_db() would: nothing to do on a
// current database, a native create/migrate otherwise. False (the caller hands
// off) only when the native init cannot complete.
func (e *ptQEnv) trendsReady() bool {
	ready, _ := e.trendsInit()
	return ready
}

// trendsRaise is the exception _init_trends_db raises in Python too when the
// native init could not complete. trendsUnsure: the port cannot tell (a value
// pyJSONLoads is unsure of, a computeSession fall-back, a path it cannot
// resolve, a bug), so the caller hands off.
type trendsRaise uint8

const (
	trendsUnsure   trendsRaise = 0
	trendsSQLite   trendsRaise = 1 << iota // sqlite3.Error (a locked, corrupt or unwritable database)
	trendsOSError                          // OSError (SNAPSHOT_DIR.mkdir)
	trendsOtherErr                         // TypeError / AttributeError / ValueError, uncaught in _init_trends_db

	trendsAnyErr = trendsSQLite | trendsOSError | trendsOtherErr // a caller's `except Exception`
)

// trendsInit is trendsReady with the reason of a failure.
func (e *ptQEnv) trendsInit() (bool, trendsRaise) {
	ready, raised, _ := e.trendsInitClass()
	return ready, raised
}

// trendsInitClass also gives type(exc).__name__ of the exception ("" when
// the exact class is not known, e.g. which OSError subclass).
func (e *ptQEnv) trendsInitClass() (bool, trendsRaise, string) {
	if e.trendsCurrent() {
		return true, 0, ""
	}
	return colEnsureTrendsInit(e)
}

// trendsReadyClass is trendsReadyOr for a caller whose except branch uses
// type(exc).__name__: ready, or the class name of what Python raises. Hands
// off when the failure is unsure, not caught, or of an unknown class.
func (e *ptQEnv) trendsReadyClass(why string, catches trendsRaise) (bool, string) {
	ready, raised, class := e.trendsInitClass()
	if ready {
		return true, ""
	}
	if raised == trendsUnsure || raised&catches == 0 || class == "" {
		ptQFail(why)
	}
	return false, class
}

// trendsReadyOr is the call `conn = _init_trends_db()` inside a caller's
// try/except: true when the database is ready; false when Python's
// _init_trends_db raises an exception of a class in catches (the caller's
// except branch runs). Any other failure hands off with why.
func (e *ptQEnv) trendsReadyOr(why string, catches trendsRaise) bool {
	ready, raised := e.trendsInit()
	if ready {
		return true
	}
	if raised == trendsUnsure || raised&catches == 0 {
		ptQFail(why)
	}
	return false
}

// colEnsureTrendsReady runs trends._init_trends_db() natively for a hook's
// environment and closes the connection. True when it completed (the database
// is now in the state Python's _init_trends_db leaves); false, never a panic,
// on any hand-off, database error or other inability.
func colEnsureTrendsReady(q *ptQEnv) bool {
	ready, _, _ := colEnsureTrendsInit(q)
	return ready
}

// colSchUncaught: the colFail reasons of the init path that are an exception
// Python's _init_trends_db raises too (not "the port is unsure"), with its
// class name ("" = an OSError subclass the port does not name).
var colSchUncaught = map[string]struct {
	kind  trendsRaise
	class string
}{
	"schema_snapshot_dir_mkdir":         {trendsOSError, ""},
	"schema_session_uuid_path_not_text": {trendsOtherErr, "TypeError"},
	"schema_backfill_cursor_not_int":    {trendsOtherErr, "ValueError"},
	"schema_sidechain_record_not_dict":  {trendsOtherErr, "AttributeError"},
	"schema_osrc_text_not_str":          {trendsOtherErr, "TypeError"},
}

// colSchRaised classifies a database error: a sqlite3.Error subclass, or
// unsure (MemoryError, or an error the wrapper did not classify).
func colSchRaised(err error) (trendsRaise, string) {
	var pe *pyDBError
	if errors.As(err, &pe) && pe.class != "MemoryError" {
		return trendsSQLite, pe.class
	}
	return trendsUnsure, ""
}

// colEnsureTrendsInit is colEnsureTrendsReady with the kind and class name of
// the failure.
func colEnsureTrendsInit(q *ptQEnv) (ready bool, raised trendsRaise, class string) {
	if q == nil || q.trendsDB == nil {
		return false, trendsUnsure, ""
	}
	path, ok := q.trendsDB()
	if !ok || path == "" {
		return false, trendsUnsure, ""
	}
	home, ok := ptHome()
	if !ok {
		return false, trendsUnsure, ""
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
			ready, raised, class = false, trendsUnsure, ""
			switch x := r.(type) {
			case colDBError:
				raised, class = colSchRaised(x.err)
			case colHandoff:
				u := colSchUncaught[x.why]
				raised, class = u.kind, u.class
			case error:
				raised, class = colSchRaised(x)
			}
		}
		if e.DB != nil {
			e.DB.close()
			e.DB = nil
		}
	}()
	db := colInitTrendsDB(e)
	if err := db.commit(); err != nil {
		raised, class = colSchRaised(err)
		return false, raised, class
	}
	return true, 0, ""
}
