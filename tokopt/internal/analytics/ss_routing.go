package analytics

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const ssRoutingEnvFlag = "TOKEN_OPTIMIZER_ROUTING"

// SsRoutingEnvDisabled is _env_disabled(os.environ).
func SsRoutingEnvDisabled() bool {
	switch strings.ToLower(pyx.StripSpace(os.Getenv(ssRoutingEnvFlag))) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// SsPyText is bytes read by open(..., encoding="utf-8") in text mode:
// universal newlines ("\r\n" and "\r" become "\n").
func SsPyText(data []byte) string {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// SsReadMarker is routing_default._read_marker: the stripped text, or
// (_, false) for None (missing, unreadable, not UTF-8, blank).
func SsReadMarker(snap, name string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(snap, name))
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	s := pyx.StripSpace(SsPyText(data))
	return s, s != ""
}
