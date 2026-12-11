package settings

import (
	"strings"
)

// PtShellPath is refetch_fingerprint.shell_path.
func PtShellPath(p string) string {
	safe := func(s string) bool {
		if s == "" {
			return false
		}
		for _, r := range s {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_./:@%+=,-", r)) {
				return false
			}
		}
		return true
	}
	text := strings.ReplaceAll(p, `\`, "/")
	if safe(text) && !strings.Contains(text, "%") {
		return text
	}
	if !strings.ContainsAny(text, "$`%") {
		return `"` + text + `"`
	}
	if !strings.Contains(text, "'") {
		return "'" + text + "'"
	}
	if safe(text) {
		return text
	}
	if !strings.Contains(text, "'") {
		return "'" + text + "'"
	}
	for _, ch := range []string{`\`, `"`, "$", "`"} {
		text = strings.ReplaceAll(text, ch, `\`+ch)
	}
	return `"` + text + `"`
}
