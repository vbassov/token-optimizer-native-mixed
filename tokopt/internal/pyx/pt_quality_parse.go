package pyx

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
