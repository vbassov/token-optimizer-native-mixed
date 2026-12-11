//go:build windows

package maint

import (
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// dmSafeSessionID is sanitize_session_id ("" for "unknown").
func dmSafeSessionID(sid string) string {
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return -1
	}, sid)
	if len(safe) < 6 || safe == "unknown" {
		return ""
	}
	return safe
}

func DmFindSession(claudeDir, sid string) string {
	safe := dmSafeSessionID(sid)
	if safe == "" {
		return ""
	}
	projects := filepath.Join(claudeDir, "projects")
	for _, name := range analytics.DmSortedNames(projects) {
		dir := filepath.Join(projects, name)
		if !platform.DmIsDir(dir) {
			continue
		}
		if p := filepath.Join(dir, safe+".jsonl"); settings.SsStructExists(p) {
			return p
		}
	}
	return ""
}
