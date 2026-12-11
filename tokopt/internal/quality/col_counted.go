package quality

import (
	"math"
)

// ColCtdIntEqFloat is n == f across int and float (exact).
func ColCtdIntEqFloat(n int64, f float64) bool {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f >= 9.2e18 || f <= -9.2e18 {
		return false
	}
	return int64(f) == n
}

// ColCtdEqDB is a == b for two sqlite values (None, int, float, str, bytes).
func ColCtdEqDB(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case []byte:
		y, ok := b.([]byte)
		return ok && string(x) == string(y)
	case int64:
		switch y := b.(type) {
		case int64:
			return x == y
		case float64:
			return ColCtdIntEqFloat(x, y)
		}
	case float64:
		switch y := b.(type) {
		case float64:
			return x == y
		case int64:
			return ColCtdIntEqFloat(y, x)
		}
	}
	return false
}
