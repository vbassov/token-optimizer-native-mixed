package collect

// col_claims_py.go: Python value helpers shared by col_claims/col_loop/col_agg
// (parsed transcripts are pyx.Dict trees whose numbers may be json.Number, int64
// or float64).

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ColGet is d.get(k) (nil for a missing key or None).
func ColGet(o pyx.Dict, k string) any {
	v, _ := pyx.DictGet(o, k)
	return v
}

// GetDef is d.get(k, def).
func GetDef(o pyx.Dict, k string, def any) any {
	if v, ok := pyx.DictGet(o, k); ok {
		return v
	}
	return def
}

// colObjOrEmpty is `v or {}` for a value that must then be a dict (anything
// else would raise AttributeError in Python: hand off).
func colObjOrEmpty(v any) pyx.Dict {
	if !store.ColTruthy(v) {
		return pyx.Dict{}
	}
	o, ok := v.(pyx.Dict)
	if !ok {
		store.ColFail("dict_expected")
	}
	return o
}

// colNum is v as a Python number (bool counts); ok=false otherwise.
func colNum(v any) (pyx.Num, bool) { return pyx.NumOf(v) }

// colAddNum is a + b for two Python numbers.
func colAddNum(a, b any) any {
	x, ok1 := colNum(a)
	y, ok2 := colNum(b)
	if !ok1 || !ok2 {
		store.ColFail("add_of_non_numbers")
	}
	return pyx.AddN(x, y).Value()
}

func BindAll(args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = ledger.ColBind(a)
	}
	return out
}

// colMust is `conn.execute(...)` whose sqlite3.Error Python lets propagate.
func colMust(err error) {
	if err != nil {
		store.ColDBFail(err)
	}
}

// colSW is upgrade_drain_control.session_write(conn, sql, params[, many]):
// ok=false is None; err is a sqlite3.Error it raised.
func colSW(db *platform.SQLDB, sql string, args []any, many [][]any) (rows int64, ok bool, err error) {
	return colSWVia(db, sql, args, many, false)
}

// colSWCached is colSW for one statement whose prepared statement stays
// cached on db (store.ColSessionWriteCached).
func colSWCached(db *platform.SQLDB, sql string, args []any) (rows int64, ok bool, err error) {
	return colSWVia(db, sql, args, nil, true)
}

func colSWVia(db *platform.SQLDB, sql string, args []any, many [][]any, cached bool) (rows int64, ok bool, err error) {
	if err, caught := store.CatchSQL(func() {
		if args != nil {
			args = BindAll(args)
		}
		for i := range many {
			many[i] = BindAll(many[i])
		}
		if cached {
			rows, ok = store.ColSessionWriteCached(db, sql, args)
		} else {
			rows, ok = colDepSessionWrite(db, sql, args, many)
		}
	}); caught {
		return 0, false, err
	}
	return rows, ok, nil
}

// colSessionLogDeferred is the OperationalError SessionLogConnection raises
// when session_write returns None for a direct session_log write.
func colSessionLogDeferred() error {
	return &platform.SQLError{Class: "OperationalError", Msg: "session_log write deferred: database is locked"}
}

// colSLExec is SessionLogConnection.execute/executemany for a statement that
// writes session_log: session_write, None raising OperationalError.
func colSLExec(db *platform.SQLDB, sql string, args []any, many [][]any) (int64, error) {
	n, ok, err := colSW(db, sql, args, many)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, colSessionLogDeferred()
	}
	return n, nil
}

// colClaimExecMany is Connection.executemany for a statement that does not
// touch session_log: rows run in order, the first error stops it.
func colClaimExecMany(db *platform.SQLDB, sql string, rows [][]any) error {
	for _, r := range rows {
		if _, err := db.Exec(sql, BindAll(r)...); err != nil {
			return err
		}
	}
	return nil
}
