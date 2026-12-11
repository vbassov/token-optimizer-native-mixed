package pyx

// json_get.go: reading decoded JSON the way Python code reads a dict: get
// with a default, truthiness, and the safe int conversions.

import (
	"encoding/json"
	"strconv"
)

// TruthyAny is bool(v) for a parsed JSON value.
func TruthyAny(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		return err != nil || f != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case JsonObj:
		return len(x) > 0
	}
	return true
}

func JsonObjGet(o JsonObj, k string) (any, bool) {
	for _, kv := range o {
		if kv.K == k {
			return kv.V, true
		}
	}
	return nil, false
}

// PtQSafeInt is runtime._safe_int: int(float(value or 0)), 0 on
// TypeError/ValueError/OverflowError.
func PtQSafeInt(v any) int64 {
	if !PtQTruthy(v) {
		return 0
	}
	if s, ok := v.(string); ok {
		f, valid, sure := ParseFloatStr(s)
		if !sure {
			PtQFail("float() of an unusual str")
		}
		if !valid {
			return 0
		}
		return ptQTruncFloat(f)
	}
	f, st := FloatAny(v)
	if st != FloatOK {
		return 0
	}
	return ptQTruncFloat(f)
}

// ptQTruncFloat is int(f) for _safe_int: inf/nan raise (0 there); values
// beyond int64 are refused (Python keeps the big int).
func ptQTruncFloat(f float64) int64 {
	if f != f || f-f != 0 {
		return 0 // nan: ValueError, inf: OverflowError
	}
	if f >= 9.2e18 || f <= -9.2e18 {
		PtQFail("int() beyond int64")
	}
	return TruncInt(f)
}

// PtQGet is d.get(key, def) on a boundary dict.
func PtQGet(o JsonObj, key string, def any) any {
	if v, ok := JsonObjGet(o, key); ok {
		return v
	}
	return def
}
