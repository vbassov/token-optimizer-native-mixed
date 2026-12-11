package main

// col_claims_py.go: Python value helpers shared by col_claims/col_loop/col_agg
// (parsed transcripts are pyx.JsonObj trees whose numbers may be json.Number, int64
// or float64).

import (
	"encoding/json"
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colGet is d.get(k) (nil for a missing key or None).
func colGet(o pyx.JsonObj, k string) any {
	v, _ := pyx.JsonObjGet(o, k)
	return v
}

// colGetDef is d.get(k, def).
func colGetDef(o pyx.JsonObj, k string, def any) any {
	if v, ok := pyx.JsonObjGet(o, k); ok {
		return v
	}
	return def
}

// colObjOrEmpty is `v or {}` for a value that must then be a dict (anything
// else would raise AttributeError in Python: hand off).
func colObjOrEmpty(v any) pyx.JsonObj {
	if !store.ColTruthy(v) {
		return pyx.JsonObj{}
	}
	o, ok := v.(pyx.JsonObj)
	if !ok {
		store.ColFail("dict_expected")
	}
	return o
}

// colNum is v as a Python number (bool counts); ok=false otherwise.
func colNum(v any) (pyx.Num, bool) { return pyx.PtQNumOf(v) }

// colAddNum is a + b for two Python numbers.
func colAddNum(a, b any) any {
	x, ok1 := colNum(a)
	y, ok2 := colNum(b)
	if !ok1 || !ok2 {
		store.ColFail("add_of_non_numbers")
	}
	return pyx.AddN(x, y).Value()
}

// colOr is `v or def`.
func colOr(v, def any) any {
	if store.ColTruthy(v) {
		return v
	}
	return def
}

// colBind converts a value for a sqlite3 parameter the way Python binds it
// (bool is an int; json.Number is its int or float). A dict/list would raise
// in Python: hand off.
func colBind(v any) any {
	switch x := v.(type) {
	case nil, string, int, int64, float64, []byte:
		return x
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				store.ColFail("bind_int_beyond_int64")
			}
			return n
		}
		return pyx.FloatOf(x)
	case pyx.Num:
		return x.Value()
	}
	store.ColFail("bind_unsupported_type")
	return nil
}

func colBindAll(args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = colBind(a)
	}
	return out
}

// colCopyObj is dict(o) (a shallow copy).
func colCopyObj(o pyx.JsonObj) pyx.JsonObj { return append(pyx.JsonObj(nil), o...) }

// colDumps is json.dumps(v).
func colDumps(v any) string {
	if o, ok := v.(map[string]any); ok && len(o) > 1 {
		store.ColFail("dumps_of_unordered_map")
	}
	return pyx.JsonDumps(v, true, false)
}

// colMust is `conn.execute(...)` whose sqlite3.Error Python lets propagate.
func colMust(err error) {
	if err != nil {
		store.ColDBFail(err)
	}
}

// colSW is upgrade_drain_control.session_write(conn, sql, params[, many]):
// ok=false is None; err is a sqlite3.Error it raised.
func colSW(db *platform.SqlDB, sql string, args []any, many [][]any) (rows int64, ok bool, err error) {
	if err, caught := store.CatchSQL(func() {
		if args != nil {
			args = colBindAll(args)
		}
		for i := range many {
			many[i] = colBindAll(many[i])
		}
		rows, ok = colDepSessionWrite(db, sql, args, many)
	}); caught {
		return 0, false, err
	}
	return rows, ok, nil
}

// colSessionLogDeferred is the OperationalError SessionLogConnection raises
// when session_write returns None for a direct session_log write.
func colSessionLogDeferred() error {
	return &platform.SqlError{Class: "OperationalError", Msg: "session_log write deferred: database is locked"}
}

// colSLExec is SessionLogConnection.execute/executemany for a statement that
// writes session_log: session_write, None raising OperationalError.
func colSLExec(db *platform.SqlDB, sql string, args []any, many [][]any) (int64, error) {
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
func colClaimExecMany(db *platform.SqlDB, sql string, rows [][]any) error {
	for _, r := range rows {
		if _, err := db.Exec(sql, colBindAll(r)...); err != nil {
			return err
		}
	}
	return nil
}
