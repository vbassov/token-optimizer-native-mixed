package pyx

import (
	"strings"
)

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
