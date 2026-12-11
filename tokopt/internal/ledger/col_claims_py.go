package ledger

import (
	"encoding/json"
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// ColOr is `v or def`.
func ColOr(v, def any) any {
	if store.ColTruthy(v) {
		return v
	}
	return def
}

// ColBind converts a value for a sqlite3 parameter the way Python binds it
// (bool is an int; json.Number is its int or float). A dict/list would raise
// in Python: hand off.
func ColBind(v any) any {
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

// ColCopyObj is dict(o) (a shallow copy).
func ColCopyObj(o pyx.JsonObj) pyx.JsonObj { return append(pyx.JsonObj(nil), o...) }

// ColDumps is json.dumps(v).
func ColDumps(v any) string {
	if o, ok := v.(map[string]any); ok && len(o) > 1 {
		store.ColFail("dumps_of_unordered_map")
	}
	return pyx.JsonDumps(v, true, false)
}
