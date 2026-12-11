package settings

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// A broken custom pattern file must never let a secret through: the heal log
// shows no command, and the settings backup still flags built-in shapes.
func TestSsRedactionBrokenPatternsHide(t *testing.T) {
	home := testkit.IsolateHome(t, redact.RdCustomEnv)
	testkit.SeedPatterns(t, filepath.Join(home, ".claude"), `{"patterns": `, "")
	redact.RdCustomReset()
	t.Cleanup(redact.RdCustomReset)
	secret := "AKIA" + strings.Repeat("A", 16)

	c := &SsCtx{Env: &platform.Env{}}
	if got := SsHHealEchoCommand(c, "run --key "+secret, 200); got != "(command not shown)" {
		t.Errorf("echo = %q", got)
	}
	s := &SsScrubber{C: &SsCtx{Env: &platform.Env{}}}
	if !s.Flagged("run --key " + secret) {
		t.Error("a built-in secret was not flagged")
	}
	if s.Flagged("run the tests") {
		t.Error("plain text was flagged")
	}
}
