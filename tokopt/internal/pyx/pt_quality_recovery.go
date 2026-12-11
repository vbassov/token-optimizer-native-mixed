package pyx

import (
	"strings"
)

var (
	ptQUUIDRe    = LazyPy(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, ReI)
	ptQRolloutRe = LazyPy(`([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$`, ReI)
)

// PtExtractSessionUUID is trends._extract_session_uuid(sid)[0] ("" for None).
func PtExtractSessionUUID(sid string) string {
	switch sid {
	case "", "unknown", "test-123", "perf_test", "regtest", "demo":
		return ""
	}
	if strings.HasPrefix(sid, "rollout-") {
		if m := ReSearch(ptQRolloutRe(), sid); m != nil {
			g, _ := PtQGroup(m, 1)
			return g
		}
	}
	if ReMatch(ptQUUIDRe(), sid) != nil {
		return sid
	}
	return ""
}

// PtQGet is d.get(key, def) on a boundary dict.
func PtQGet(o JsonObj, key string, def any) any {
	if v, ok := JsonObjGet(o, key); ok {
		return v
	}
	return def
}
