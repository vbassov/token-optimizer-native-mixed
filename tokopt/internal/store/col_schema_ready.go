package store

// col_schema_ready.go: _init_trends_db for the other hooks (ups_quality,
// pt_quality_messages, pc_post, ss_quality, ss_compact_restore, ups_resume_*,
// pt_quality_trends), which call platform.Env.trendsReady() where Python calls it.

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// TrendsReady leaves trends.db as _init_trends_db() would: nothing to do on a
// current database, a native create/migrate otherwise. False (the caller hands
// off) only when the native init cannot complete.
func TrendsReady(e *platform.Env) bool {
	ready, _ := trendsInit(e)
	return ready
}

// trendsRaise is the exception _init_trends_db raises in Python too when the
// native init could not complete. TrendsUnsure: the port cannot tell (a value
// pyx.JsonLoads is unsure of, a transcript.ComputeSession fall-back, a path it cannot
// resolve, a bug), so the caller hands off.
type trendsRaise uint8

const (
	TrendsUnsure   trendsRaise = 0
	TrendsSQLite   trendsRaise = 1 << iota // sqlite3.Error (a locked, corrupt or unwritable database)
	TrendsOSError                          // OSError (SNAPSHOT_DIR.mkdir)
	TrendsOtherErr                         // TypeError / AttributeError / ValueError, uncaught in _init_trends_db

	TrendsAnyErr = TrendsSQLite | TrendsOSError | TrendsOtherErr // a caller's `except Exception`
)

// trendsInit is TrendsReady with the reason of a failure.
func trendsInit(e *platform.Env) (bool, trendsRaise) {
	ready, raised, _ := TrendsInitClass(e)
	return ready, raised
}

// TrendsInitClass also gives type(exc).__name__ of the exception ("" when
// the exact class is not known, e.g. which OSError subclass).
func TrendsInitClass(e *platform.Env) (bool, trendsRaise, string) {
	if trendsCurrent(e) {
		return true, 0, ""
	}
	return colEnsureTrendsInit(e)
}

// TrendsReadyClass is TrendsReadyOr for a caller whose except branch uses
// type(exc).__name__: ready, or the class name of what Python raises. Hands
// off when the failure is unsure, not caught, or of an unknown class.
func TrendsReadyClass(e *platform.Env, why string, catches trendsRaise) (bool, string) {
	ready, raised, class := TrendsInitClass(e)
	if ready {
		return true, ""
	}
	if raised == TrendsUnsure || raised&catches == 0 || class == "" {
		pyx.PtQFail(why)
	}
	return false, class
}

// TrendsReadyOr is the call `conn = _init_trends_db()` inside a caller's
// try/except: true when the database is ready; false when Python's
// _init_trends_db raises an exception of a class in catches (the caller's
// except branch runs). Any other failure hands off with why.
func TrendsReadyOr(e *platform.Env, why string, catches trendsRaise) bool {
	ready, raised := trendsInit(e)
	if ready {
		return true
	}
	if raised == TrendsUnsure || raised&catches == 0 {
		pyx.PtQFail(why)
	}
	return false
}

// colSchUncaught: the ColFail reasons of the init path that are an exception
// Python's _init_trends_db raises too (not "the port is unsure"), with its
// class name ("" = an OSError subclass the port does not name).
var colSchUncaught = map[string]struct {
	kind  trendsRaise
	class string
}{
	"schema_snapshot_dir_mkdir":         {TrendsOSError, ""},
	"schema_session_uuid_path_not_text": {TrendsOtherErr, "TypeError"},
	"schema_backfill_cursor_not_int":    {TrendsOtherErr, "ValueError"},
	"schema_sidechain_record_not_dict":  {TrendsOtherErr, "AttributeError"},
	"schema_osrc_text_not_str":          {TrendsOtherErr, "TypeError"},
}

// colSchRaised classifies a database error: a sqlite3.Error subclass, or
// unsure (MemoryError, or an error the wrapper did not classify).
func colSchRaised(err error) (trendsRaise, string) {
	var pe *platform.SqlError
	if errors.As(err, &pe) && pe.Class != "MemoryError" {
		return TrendsSQLite, pe.Class
	}
	return TrendsUnsure, ""
}

// colEnsureTrendsInit runs trends._init_trends_db() natively for a hook and
// reports the kind and class name of the failure.
func colEnsureTrendsInit(q *platform.Env) (ready bool, raised trendsRaise, class string) {
	if q == nil || q.TrendsDB == nil {
		return false, TrendsUnsure, ""
	}
	path, ok := q.TrendsDB()
	if !ok || path == "" {
		return false, TrendsUnsure, ""
	}
	home, ok := platform.UserHome()
	if !ok {
		return false, TrendsUnsure, ""
	}
	e := &ColEnv{
		Env:        q,
		Home:       home,
		SnapDir:    filepath.Dir(path),
		TrendsPath: path,
		Days:       90,
		Warn:       func(s string) { os.Stderr.WriteString(s) },
		T0:         time.Now(),
	}
	e.CacheRoot = ColCacheRoot(e)
	defer func() {
		if r := recover(); r != nil {
			ready, raised, class = false, TrendsUnsure, ""
			switch x := r.(type) {
			case ColDBError:
				raised, class = colSchRaised(x.Err)
			case ColHandoff:
				u := colSchUncaught[x.Why]
				raised, class = u.kind, u.class
			case error:
				raised, class = colSchRaised(x)
			}
		}
		if e.DB != nil {
			e.DB.Close()
			e.DB = nil
		}
	}()
	db := ColInitTrendsDB(e)
	if err := db.Commit(); err != nil {
		raised, class = colSchRaised(err)
		return false, raised, class
	}
	return true, 0, ""
}
