package pyx

// sessionid.go: session ids taken from transcript paths and sanitised for
// file names.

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

// PtSanitizeSessionID is sanitize_session_id for a str.
func PtSanitizeSessionID(sid string) string {
	if sid == "" {
		return "unknown"
	}
	var b strings.Builder
	n := 0
	for _, r := range sid {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
			n++
		}
	}
	if n >= 6 {
		return b.String()
	}
	return "unknown"
}
