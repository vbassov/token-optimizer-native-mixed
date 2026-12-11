package pyx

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
