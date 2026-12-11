package store

import (
	"encoding/json"
	"errors"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ColTruthy is bool(v).
func ColTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		return pyx.TruthyAny(x)
	case pyx.Num:
		return x.Truthy()
	case pyx.JsonObj:
		return len(x) > 0
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	ColFail("truthiness_of_unexpected_type")
	return false
}

// ColDBErr is err as a *platform.SqlError (Python's sqlite3.Error), nil otherwise.
func ColDBErr(err error) *platform.SqlError {
	var pe *platform.SqlError
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}
