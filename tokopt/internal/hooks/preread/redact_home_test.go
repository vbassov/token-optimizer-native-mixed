package preread

// Helpers of the pre-read tests that redact: a hermetic home, custom patterns,
// and the credentials of upstream's path-privacy cases (the redaction unit
// tests themselves are in internal/redact).

import (
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// rdHome isolates the home and the redaction pattern override.
func rdHome(t *testing.T) string {
	t.Helper()
	return testkit.IsolateHome(t, redact.RdCustomEnv)
}

// rdSeed writes custom patterns (and their probe verdicts) and resets
// redact's pattern cache.
func rdSeed(t *testing.T, claude, patterns, verdicts string) string {
	t.Helper()
	hash := testkit.SeedPatterns(t, claude, patterns, verdicts)
	redact.RdCustomReset()
	return hash
}

// Secrets are assembled at runtime, as upstream does (push protection scans
// test files).
var (
	cutAWS     = "AKIA" + "Q7ZK3M9XW2PL5RTV"
	cutGH      = "ghp_" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"
	cutURLPW   = "hunter2" + "pwQ9"
	cutSecrets = []string{cutAWS, cutGH, cutURLPW}
	cutPaths   = []string{"/Users/a/" + cutAWS + "/x.py", "/Users/a/" + cutGH + "/x.py", "/srv/https://bob:" + cutURLPW + "@host.io/x.py"}
	cutNormal  = "/Users/alex/proj/skills/password_reset/app.py"
)

func cutClean(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range cutSecrets {
		if strings.Contains(text, s) {
			t.Errorf("%s: credential leaked: %q", what, text)
		}
	}
}
