package pyx

import (
	"encoding/json"
	"math"
	"strconv"
	"unicode/utf8"
)

func StripSpace(s string) string {
	s = StripSpaceLeft(s)
	for len(s) > 0 {
		r, n := utf8.DecodeLastRuneInString(s)
		if !IsPySpace(r) {
			break
		}
		s = s[:len(s)-n]
	}
	return s
}

// PyTruthy is bool() of a json.loads value (decoded with UseNumber).
func PyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case json.Number:
		// int(...) / float(...) of the literal: overflow is inf (truthy),
		// underflow is 0.0 (falsy), exactly what ParseFloat reports.
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
				return f != 0 || math.IsInf(f, 0)
			}
			return true
		}
		return f != 0
	}
	return true
}
