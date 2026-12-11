//go:build windows

package analytics

import (
	"strings"
)

// SsDmnUniversalNewlines is text-mode reading's newline translation.
func SsDmnUniversalNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
